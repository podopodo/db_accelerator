package wire

import (
	"encoding/binary"
	"fmt"
	"io"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// ResponseShape tells Forward which packets a command is answered with.
type ResponseShape uint8

const (
	// ShapeQuery is COM_QUERY and COM_STMT_EXECUTE: OK, ERR, LOCAL INFILE or
	// result sets, repeated while the server reports more results.
	ShapeQuery ResponseShape = iota
	// ShapePrepare is COM_STMT_PREPARE.
	ShapePrepare
	// ShapeFieldList is COM_FIELD_LIST.
	ShapeFieldList
	// ShapeSimple is one OK, ERR or EOF packet.
	ShapeSimple
)

const (
	infileErrorCode    = 1148
	infileErrorState   = "42000"
	infileErrorMessage = "The used command is not allowed with this MySQL version"
)

// Summary describes one forwarded response.
type Summary struct {
	Err          *ServerError // the statement's error packet, also forwarded
	OK           bool         // at least one OK (or prepare-OK) packet seen
	AffectedRows uint64       // from the last OK packet
	LastInsertID uint64       // from the last OK packet
	Status       uint16       // from the last OK/EOF; valid when StatusKnown
	Warnings     uint16       // from the last OK/EOF; valid when StatusKnown
	// StatusKnown is false when the response ended with ERR or failed, and for
	// a prepared statement without parameters and columns.
	StatusKnown   bool
	ResultSets    int
	Rows          uint64 // rows in the last result set
	Bytes         uint64 // bytes written to the sink, headers included
	ResultColumns uint64 // of the first result set
	StatementID   uint32 // ShapePrepare only; the server's own id
	Parameters    uint16 // ShapePrepare only
	Columns       uint16 // ShapePrepare only
	NextSequence  uint8  // sequence number after the last forwarded packet
	// PartialPacket is set when Forward failed after writing part of a packet:
	// nothing valid can follow on the sink. When false after a server failure,
	// the sink is at a packet boundary and an ERR packet numbered NextSequence
	// may still be sent.
	PartialPacket bool
}

// transfer moves one response from the connection's buffer to a sink. Whole
// packets are renumbered in place and written in the largest contiguous runs
// the buffer holds, so nothing is copied or allocated per packet.
type transfer struct {
	conn      *Conn
	sink      io.Writer // nil discards
	progress  time.Duration
	rewriteID *uint32
	rowLimit  int // rows allowed per result set; negative means no limit

	start    int  // buffer[start:conn.read] is accepted but not yet written
	length   int  // payload length of the current frame
	open     bool // a packet is partly accepted
	sequence uint8
	summary  Summary

	sinkFailed bool

	refused       bool // LOCAL INFILE was refused; the rest is discarded
	refusedSink   io.Writer
	refusedBefore Summary
}

// tags: upstream_wire
// Forward streams one full response to sink, renumbering packet sequence ids
// from firstSequence. A nil sink discards the response.
//
// progress is the longest silence allowed from the server; time spent writing
// to the sink does not count. rewriteStatementID, when non-nil, replaces the
// statement id inside a successful prepare-OK packet.
//
// An ERR packet is part of a complete response: it is reported in Summary.Err,
// not as an error. A failed sink is reported as *SinkError and breaks the
// connection only if part of the response was still unread. Broken may also be
// true after a nil error, when the server sent bytes beyond the response or
// announced that it is closing the connection.
func (c *Conn) Forward(sink io.Writer, shape ResponseShape, firstSequence uint8, progress time.Duration, rewriteStatementID *uint32) (Summary, error) {
	t := transfer{conn: c, sink: sink, progress: progress, rewriteID: rewriteStatementID, rowLimit: -1, sequence: firstSequence}
	return t.run(shape)
}

// tags: upstream_wire
func (t *transfer) run(shape ResponseShape) (Summary, error) {
	c := t.conn
	if c.broken.Load() {
		return Summary{NextSequence: t.sequence}, ErrBroken
	}
	t.start = c.read
	err := t.response(shape)
	if t.refused {
		t.restoreRefused()
	}
	if err != nil {
		c.broken.Store(true)
		t.summary.StatusKnown = false
	} else {
		c.pending = false
		if c.read != c.write {
			c.broken.Store(true)
		}
	}
	if !t.sinkFailed {
		// Packets accepted before a server failure are still valid.
		flushError := t.flush()
		if err == nil && flushError == nil && t.refused {
			flushError = t.emitRefusal()
		}
		if err == nil {
			err = flushError
		}
	}
	t.summary.NextSequence = t.sequence
	t.summary.PartialPacket = t.open
	return t.summary, err
}

// tags: upstream_wire
func (t *transfer) response(shape ResponseShape) error {
	switch shape {
	case ShapeQuery:
		return t.results()
	case ShapePrepare:
		return t.prepare()
	case ShapeFieldList:
		_, err := t.untilEOF(nil)
		return err
	case ShapeSimple:
		return t.simple()
	default:
		return fmt.Errorf("wire: unknown response shape %d", shape)
	}
}

// tags: upstream_wire
// results forwards OK packets and result sets until one of them does not
// announce another.
func (t *transfer) results() error {
	for {
		head, err := t.peek()
		if err != nil {
			return err
		}
		var more bool
		switch head[0] {
		case markerOK:
			more, err = t.ok(head)
		case markerERR:
			return t.serverError(head)
		case markerInfile:
			more, err = true, t.refuseInfile()
		default:
			more, err = t.resultSet(head)
		}
		if err != nil || !more {
			return err
		}
	}
}

// tags: upstream_wire
func (t *transfer) resultSet(head []byte) (more bool, err error) {
	columns, size, ok := lengthEncoded(head)
	if !ok || size != t.length || columns == 0 {
		return false, violation("malformed column count")
	}
	if err := t.accept(); err != nil {
		return false, err
	}
	if t.summary.ResultSets++; t.summary.ResultSets == 1 {
		t.summary.ResultColumns = columns
	}
	t.summary.Rows = 0
	if failed, err := t.definitions(columns); err != nil || failed {
		return false, err
	}
	if t.conn.cursor && t.summary.Status&statusCursorExists != 0 {
		// Rows stay on the server until COM_STMT_FETCH asks for them.
		return false, nil
	}
	failed, err := t.untilEOF(&t.summary.Rows)
	return !failed && t.summary.Status&statusMoreResults != 0, err
}

// tags: upstream_wire
// definitions forwards count column definitions and the EOF behind them.
// failed reports that an ERR packet ended the response instead.
func (t *transfer) definitions(count uint64) (failed bool, err error) {
	for ; count > 0; count-- {
		head, err := t.peek()
		if err != nil {
			return false, err
		}
		if head[0] == markerERR {
			return true, t.serverError(head)
		}
		if t.isEOF(head) {
			return false, violation("missing %d column definitions", count)
		}
		if err := t.accept(); err != nil {
			return false, err
		}
	}
	head, err := t.peek()
	if err != nil {
		return false, err
	}
	if head[0] == markerERR {
		return true, t.serverError(head)
	}
	if !t.isEOF(head) {
		return false, violation("missing EOF after column definitions")
	}
	return false, t.eof(head)
}

// tags: upstream_wire
// untilEOF forwards packets up to and including an EOF or ERR, counting them
// in rows when it is not nil.
func (t *transfer) untilEOF(rows *uint64) (failed bool, err error) {
	for {
		head, err := t.peek()
		if err != nil {
			return false, err
		}
		if head[0] == markerERR {
			return true, t.serverError(head)
		}
		if t.isEOF(head) {
			return false, t.eof(head)
		}
		if rows != nil {
			*rows++
			if t.rowLimit >= 0 && *rows > uint64(t.rowLimit) {
				return false, fmt.Errorf("%w: more than %d rows", ErrResultTooLarge, t.rowLimit)
			}
		}
		if err := t.accept(); err != nil {
			return false, err
		}
	}
}

// tags: upstream_wire
func (t *transfer) prepare() error {
	head, err := t.peek()
	if err != nil {
		return err
	}
	if head[0] == markerERR {
		return t.serverError(head)
	}
	if head[0] != markerOK || len(head) < 12 {
		return violation("malformed prepare response")
	}
	t.summary.OK = true
	t.summary.StatementID = binary.LittleEndian.Uint32(head[1:])
	t.summary.Columns = binary.LittleEndian.Uint16(head[5:])
	t.summary.Parameters = binary.LittleEndian.Uint16(head[7:])
	t.summary.Warnings = binary.LittleEndian.Uint16(head[10:])
	if t.rewriteID != nil {
		binary.LittleEndian.PutUint32(head[1:], *t.rewriteID)
	}
	if err := t.accept(); err != nil {
		return err
	}
	for _, count := range [...]uint16{t.summary.Parameters, t.summary.Columns} {
		if count == 0 {
			continue
		}
		if failed, err := t.definitions(uint64(count)); err != nil || failed {
			return err
		}
	}
	return nil
}

// tags: upstream_wire
func (t *transfer) simple() error {
	head, err := t.peek()
	if err != nil {
		return err
	}
	switch {
	case head[0] == markerOK:
		_, err = t.ok(head)
		return err
	case head[0] == markerERR:
		return t.serverError(head)
	case t.isEOF(head):
		return t.eof(head)
	default:
		return violation("unexpected packet 0x%02x", head[0])
	}
}

// tags: upstream_wire
// refuseInfile ends the server's request for a client file with an empty
// packet. CLIENT_LOCAL_FILES is never negotiated, so an honest server does not
// ask. The rest of the response is discarded and emitRefusal replaces it.
func (t *transfer) refuseInfile() error {
	if err := t.flush(); err != nil {
		return err
	}
	if !t.refused {
		t.refused = true
		t.refusedSink = t.sink
		t.refusedBefore = t.summary
		t.refusedBefore.NextSequence = t.sequence
		t.sink = nil
	}
	if err := t.accept(); err != nil {
		return err
	}
	_ = t.flush() // nothing is written once the sink is discarded
	if err := t.conn.writeMessage(nil, t.progress); err != nil {
		return err
	}
	t.start = t.conn.read
	return nil
}

// tags: upstream_wire
// restoreRefused goes back to the state before the refused packet, dropping
// what was discarded since.
func (t *transfer) restoreRefused() {
	t.start = t.conn.read
	t.open = false
	t.sink = t.refusedSink
	t.summary = t.refusedBefore
	t.sequence = t.refusedBefore.NextSequence
}

// tags: upstream_wire
func (t *transfer) emitRefusal() error {
	t.summary.StatusKnown = false
	t.summary.Err = &ServerError{Code: infileErrorCode, State: infileErrorState, Message: infileErrorMessage}
	payload := protocol.ErrorPayload(infileErrorCode, infileErrorState, infileErrorMessage)
	frame := append([]byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), t.sequence}, payload...)
	t.sequence++
	return t.emit(frame)
}

// tags: upstream_wire
func (t *transfer) ok(head []byte) (more bool, err error) {
	packet, err := parseOK(head)
	if err != nil {
		return false, err
	}
	t.summary.OK = true
	t.summary.AffectedRows = packet.affectedRows
	t.summary.LastInsertID = packet.lastInsertID
	t.setStatus(packet.status, packet.warnings)
	return packet.status&statusMoreResults != 0, t.accept()
}

// tags: upstream_wire
func (t *transfer) eof(head []byte) error {
	if len(head) < 5 {
		return violation("malformed EOF packet")
	}
	t.setStatus(binary.LittleEndian.Uint16(head[3:]), binary.LittleEndian.Uint16(head[1:]))
	return t.accept()
}

// tags: upstream_wire
func (t *transfer) setStatus(status, warnings uint16) {
	t.conn.status = status
	t.summary.Status = status
	t.summary.Warnings = warnings
	t.summary.StatusKnown = true
}

// tags: upstream_wire
func (t *transfer) serverError(head []byte) error {
	parsed, err := parseServerError(head)
	if err != nil {
		return err
	}
	t.summary.Err = parsed
	t.summary.StatusKnown = false
	if closesConnection(parsed.Code) {
		t.conn.broken.Store(true)
	}
	return t.accept()
}

// tags: upstream_wire
func (t *transfer) isEOF(head []byte) bool {
	return head[0] == markerEOF && t.length < eofPayloadLimit
}

// tags: upstream_wire
// peek loads the next packet without accepting it. The returned payload is
// complete unless the packet is larger than the buffer.
func (t *transfer) peek() ([]byte, error) {
	if err := t.header(); err != nil {
		return nil, err
	}
	if t.length == 0 {
		return nil, violation("empty packet")
	}
	c := t.conn
	size := min(headerBytes+t.length, len(c.buffer))
	if err := t.need(size); err != nil {
		return nil, err
	}
	return c.buffer[c.read+headerBytes : c.read+size], nil
}

// tags: upstream_wire
// header loads and checks the next frame header.
func (t *transfer) header() error {
	if err := t.need(headerBytes); err != nil {
		return err
	}
	c := t.conn
	header := c.buffer[c.read : c.read+headerBytes]
	t.length = int(header[0]) | int(header[1])<<8 | int(header[2])<<16
	if header[3] != c.sequence {
		return t.outOfSequence(header[3])
	}
	if t.length > c.frameLimit {
		return violation("frame of %d bytes", t.length)
	}
	c.sequence++
	return nil
}

// tags: upstream_wire
// outOfSequence explains a wrong sequence number. A server that drops an idle
// connection leaves an ERR packet in the stream that answers no command.
func (t *transfer) outOfSequence(got uint8) error {
	c := t.conn
	mismatch := fmt.Errorf("%w: %w: got %d want %d", ErrProtocol, protocol.ErrSequence, got, c.sequence)
	size := headerBytes + t.length
	if c.write-c.read < size {
		return mismatch // not worth waiting for on a stream that is out of step
	}
	notice, err := parseServerError(c.buffer[c.read+headerBytes : c.read+size])
	if err != nil {
		return mismatch
	}
	return fmt.Errorf("wire: server closed the connection: %w", notice)
}

// tags: upstream_wire
// accept renumbers the packet whose first header was just read, together with
// its continuation frames, and marks it for writing.
func (t *transfer) accept() error {
	c := t.conn
	t.open = true
	for {
		c.buffer[c.read+3] = t.sequence
		t.sequence++
		remaining := headerBytes + t.length
		for {
			available := min(remaining, c.write-c.read)
			c.read += available
			remaining -= available
			if remaining == 0 {
				break
			}
			if err := t.need(1); err != nil {
				return err
			}
		}
		if t.length < c.frameLimit {
			t.open = false
			return nil
		}
		if err := t.header(); err != nil {
			return err
		}
	}
}

// tags: upstream_wire
// need makes size unread bytes available, writing accepted bytes to the sink
// first when that requires waiting for the server.
func (t *transfer) need(size int) error {
	c := t.conn
	if c.write-c.read >= size {
		return nil
	}
	if err := t.flush(); err != nil {
		return err
	}
	err := c.fill(size, t.progress)
	t.start = c.read
	return err
}

// tags: upstream_wire
func (t *transfer) flush() error {
	accepted := t.conn.buffer[t.start:t.conn.read]
	t.start = t.conn.read
	return t.emit(accepted)
}

// tags: upstream_wire
func (t *transfer) emit(data []byte) error {
	if t.sink == nil || len(data) == 0 {
		return nil
	}
	written, err := t.sink.Write(data)
	t.summary.Bytes += uint64(written)
	if err == nil && written < len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		t.sinkFailed = true
		return &SinkError{Err: err}
	}
	return nil
}

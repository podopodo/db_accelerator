package wire

import (
	"context"
	"errors"
	"fmt"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// maxRowsBytes bounds the memory QueryRows uses for one result.
const maxRowsBytes = 16 << 20

// tags: upstream_wire
// Exec runs sql and discards any rows. Like all helpers below, it returns a
// server ERR as *ServerError and keeps the connection usable, while a context
// that ends mid-command closes the connection.
func (c *Conn) Exec(ctx context.Context, sql string) (Summary, error) {
	return c.roundTrip(ctx, queryCommand(sql), ShapeQuery, transfer{rowLimit: -1, sequence: 1})
}

// tags: upstream_wire
// Ping checks the connection with COM_PING and refreshes Status.
func (c *Conn) Ping(ctx context.Context) error {
	_, err := c.roundTrip(ctx, []byte{protocol.CommandPing}, ShapeSimple, transfer{rowLimit: -1, sequence: 1})
	return err
}

// tags: upstream_wire
// ResetSession clears session state with COM_RESET_CONNECTION. The connection
// keeps its login, current database and capabilities.
func (c *Conn) ResetSession(ctx context.Context) error {
	_, err := c.roundTrip(ctx, []byte{commandResetConnection}, ShapeSimple, transfer{rowLimit: -1, sequence: 1})
	return err
}

// tags: upstream_wire
// Capture runs sql and returns the raw response frames numbered from 1, for
// later replay. A server ERR is returned both as frames and as *ServerError.
// A response over maxBytes returns ErrResultTooLarge and usually breaks the
// connection, because the rest of it is left unread.
func (c *Conn) Capture(ctx context.Context, sql string, maxBytes int) ([]byte, Summary, error) {
	return c.capture(ctx, sql, maxBytes, -1)
}

// tags: upstream_wire
func (c *Conn) capture(ctx context.Context, sql string, maxBytes, maxRows int) ([]byte, Summary, error) {
	sink := boundedBuffer{limit: maxBytes}
	summary, err := c.roundTrip(ctx, queryCommand(sql), ShapeQuery, transfer{sink: &sink, rowLimit: maxRows, sequence: 1})
	if errors.Is(err, ErrResultTooLarge) {
		return nil, summary, fmt.Errorf("%w: %d bytes, %d rows allowed", ErrResultTooLarge, maxBytes, maxRows)
	}
	return sink.data, summary, err
}

// tags: upstream_wire
// QueryRows returns the rows of the first result set of sql, with nil for
// NULL. More than maxRows rows is ErrResultTooLarge and breaks the connection;
// more than 16 MiB is treated as in Capture.
func (c *Conn) QueryRows(ctx context.Context, sql string, maxRows int) ([][]*string, error) {
	frames, _, err := c.capture(ctx, sql, maxRowsBytes, max(maxRows, 0))
	if err != nil {
		return nil, err
	}
	rows, err := decodeRows(frames, c.frameLimit)
	if err != nil {
		return nil, c.fail(err)
	}
	return rows, nil
}

// tags: upstream_wire
// roundTrip runs one command to completion under ctx.
func (c *Conn) roundTrip(ctx context.Context, command []byte, shape ResponseShape, t transfer) (Summary, error) {
	if err := ctx.Err(); err != nil {
		return Summary{}, fmt.Errorf("wire: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	t.conn = c
	summary, err := Summary{}, c.WriteCommand(command, 0)
	if err == nil {
		summary, err = t.run(shape)
	}
	if !stop() {
		// The context ended while the command ran. Close waits for the one
		// already in progress, so Broken is settled when this returns.
		_ = c.Close()
		if err != nil {
			return summary, fmt.Errorf("wire: %w", ctx.Err())
		}
	}
	if err == nil && summary.Err != nil {
		err = summary.Err
	}
	return summary, err
}

// tags: upstream_wire
func queryCommand(sql string) []byte {
	command := make([]byte, 0, 1+len(sql))
	command = append(command, protocol.CommandQuery)
	return append(command, sql...)
}

// boundedBuffer is a sink that refuses to grow past its limit.
type boundedBuffer struct {
	data  []byte
	limit int
}

// tags: upstream_wire
func (b *boundedBuffer) Write(data []byte) (int, error) {
	if len(data) > b.limit-len(b.data) {
		return 0, ErrResultTooLarge
	}
	b.data = append(b.data, data...)
	return len(data), nil
}

// tags: upstream_wire
// decodeRows reads the text rows of the first result set in frames, which
// Forward has already checked for structure.
func decodeRows(frames []byte, frameLimit int) ([][]*string, error) {
	head, frames, ok := nextMessage(frames, frameLimit)
	if !ok {
		return nil, violation("truncated result")
	}
	if head[0] == markerOK {
		return nil, nil
	}
	count, _, ok := lengthEncoded(head)
	if !ok {
		return nil, violation("malformed column count")
	}
	for skipped := uint64(0); skipped <= count; skipped++ { // definitions and their EOF
		if _, frames, ok = nextMessage(frames, frameLimit); !ok {
			return nil, violation("truncated result")
		}
	}
	rows := [][]*string{}
	for {
		var payload []byte
		if payload, frames, ok = nextMessage(frames, frameLimit); !ok {
			return nil, violation("truncated result")
		}
		if payload[0] == markerEOF && len(payload) < eofPayloadLimit {
			return rows, nil
		}
		row, err := decodeRow(payload, count)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
}

// tags: upstream_wire
func decodeRow(payload []byte, columns uint64) ([]*string, error) {
	if columns > uint64(len(payload)) { // every column takes at least one byte
		return nil, violation("row shorter than its %d columns", columns)
	}
	row := make([]*string, columns)
	for index := range row {
		if len(payload) > 0 && payload[0] == markerInfile { // 0xfb is NULL inside a row
			payload = payload[1:]
			continue
		}
		length, size, ok := lengthEncoded(payload)
		if !ok || length > uint64(len(payload)-size) {
			return nil, violation("malformed row")
		}
		value := string(payload[size : size+int(length)])
		row[index] = &value
		payload = payload[size+int(length):]
	}
	if len(payload) != 0 {
		return nil, violation("row longer than its %d columns", columns)
	}
	return row, nil
}

// tags: upstream_wire
// nextMessage splits one message off frames, joining continuation frames.
func nextMessage(frames []byte, frameLimit int) (payload, rest []byte, ok bool) {
	for {
		if len(frames) < headerBytes {
			return nil, nil, false
		}
		length := int(frames[0]) | int(frames[1])<<8 | int(frames[2])<<16
		frames = frames[headerBytes:]
		if length > len(frames) {
			return nil, nil, false
		}
		if payload == nil && length < frameLimit {
			return frames[:length:length], frames[length:], length > 0
		}
		payload = append(payload, frames[:length]...)
		frames = frames[length:]
		if length < frameLimit {
			return payload, frames, true
		}
	}
}

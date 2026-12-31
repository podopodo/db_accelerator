package wire

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

const inTransaction = protocol.ServerStatusInTransaction

// tags: upstream_wire
func TestForwardResponses(t *testing.T) {
	hugeColumn := append([]byte{0xfe, 9, 0, 0, 0, 0, 0, 0, 0}, "ninebytes"...)
	failure := protocol.ErrorPayload(1317, "70100", "Query execution was interrupted")
	tests := []struct {
		name    string
		shape   ResponseShape
		packets [][]byte
		want    Summary // Bytes and NextSequence are checked separately
	}{
		{
			name: "ok", packets: [][]byte{okPayload(300, 1<<40, 3, 2)},
			want: Summary{OK: true, AffectedRows: 300, LastInsertID: 1 << 40, Status: 3, Warnings: 2, StatusKnown: true},
		},
		{
			name: "ok with info text", packets: [][]byte{append(okPayload(1, 0, 2, 0), "Rows matched: 1"...)},
			want: Summary{OK: true, AffectedRows: 1, Status: 2, StatusKnown: true},
		},
		{
			name: "error", packets: [][]byte{failure},
			want: Summary{Err: &ServerError{1317, "70100", "Query execution was interrupted"}},
		},
		{
			name: "rows", packets: [][]byte{{2}, columnPayload("a"), columnPayload("b"), eofPayload(2, 0), rowPayload("1", "x"), {0xfb, 0xfb}, eofPayload(inTransaction, 4)},
			want: Summary{ResultSets: 1, ResultColumns: 2, Rows: 2, Status: inTransaction, Warnings: 4, StatusKnown: true},
		},
		{
			name: "no rows", packets: [][]byte{{1}, columnPayload("a"), eofPayload(2, 0), eofPayload(2, 0)},
			want: Summary{ResultSets: 1, ResultColumns: 1, Status: 2, StatusKnown: true},
		},
		{
			name: "rows that look like markers", packets: [][]byte{{1}, columnPayload("a"), eofPayload(2, 0), hugeColumn, {0x00, 0x00, 1, 0, 0, 0}, {0xfb}, {0x00}, eofPayload(2, 0)},
			want: Summary{ResultSets: 1, ResultColumns: 1, Rows: 4, Status: 2, StatusKnown: true},
		},
		{
			name: "error replaces a row", packets: [][]byte{{1}, columnPayload("a"), eofPayload(2, 0), rowPayload("1"), failure},
			want: Summary{ResultSets: 1, ResultColumns: 1, Rows: 1, Status: 2, Err: &ServerError{1317, "70100", "Query execution was interrupted"}},
		},
		{
			name: "error replaces a definition", packets: [][]byte{{2}, columnPayload("a"), failure},
			want: Summary{ResultSets: 1, ResultColumns: 2, Err: &ServerError{1317, "70100", "Query execution was interrupted"}},
		},
		{
			name: "error replaces the first EOF", packets: [][]byte{{1}, columnPayload("a"), failure},
			want: Summary{ResultSets: 1, ResultColumns: 1, Err: &ServerError{1317, "70100", "Query execution was interrupted"}},
		},
		{
			name: "two result sets and a final OK", packets: [][]byte{
				{1}, columnPayload("a"), eofPayload(2|statusMoreResults, 0), rowPayload("1"), rowPayload("2"), eofPayload(2|statusMoreResults, 0),
				{1}, columnPayload("b"), eofPayload(2|statusMoreResults, 0), rowPayload("3"), eofPayload(2|statusMoreResults, 0),
				okPayload(7, 0, 2, 1),
			},
			want: Summary{OK: true, AffectedRows: 7, ResultSets: 2, ResultColumns: 1, Rows: 1, Status: 2, Warnings: 1, StatusKnown: true},
		},
		{
			name: "error after a result set", packets: [][]byte{
				{1}, columnPayload("a"), eofPayload(2|statusMoreResults, 0), rowPayload("1"), eofPayload(2|statusMoreResults, 0), failure,
			},
			want: Summary{ResultSets: 1, ResultColumns: 1, Rows: 1, Status: 2 | statusMoreResults, Err: &ServerError{1317, "70100", "Query execution was interrupted"}},
		},
		{
			name: "prepare without parameters or columns", shape: ShapePrepare, packets: [][]byte{prepareOK(7, 0, 0, 1)},
			want: Summary{OK: true, StatementID: 7, Warnings: 1},
		},
		{
			name: "prepare with parameters only", shape: ShapePrepare, packets: [][]byte{prepareOK(7, 0, 2, 0), columnPayload("?"), columnPayload("?"), eofPayload(2, 0)},
			want: Summary{OK: true, StatementID: 7, Parameters: 2, Status: 2, StatusKnown: true},
		},
		{
			name: "prepare with columns only", shape: ShapePrepare, packets: [][]byte{prepareOK(7, 1, 0, 0), columnPayload("a"), eofPayload(2, 0)},
			want: Summary{OK: true, StatementID: 7, Columns: 1, Status: 2, StatusKnown: true},
		},
		{
			name: "prepare with both", shape: ShapePrepare, packets: [][]byte{prepareOK(1<<31, 1, 1, 0), columnPayload("?"), eofPayload(2, 0), columnPayload("a"), eofPayload(3, 0)},
			want: Summary{OK: true, StatementID: 1 << 31, Columns: 1, Parameters: 1, Status: 3, StatusKnown: true},
		},
		{
			name: "prepare error", shape: ShapePrepare, packets: [][]byte{failure},
			want: Summary{Err: &ServerError{1317, "70100", "Query execution was interrupted"}},
		},
		{
			name: "field list", shape: ShapeFieldList, packets: [][]byte{columnPayload("a"), columnPayload("b"), eofPayload(2, 0)},
			want: Summary{Status: 2, StatusKnown: true},
		},
		{
			name: "field list error", shape: ShapeFieldList, packets: [][]byte{failure},
			want: Summary{Err: &ServerError{1317, "70100", "Query execution was interrupted"}},
		},
		{
			name: "simple EOF", shape: ShapeSimple, packets: [][]byte{eofPayload(2, 3)},
			want: Summary{Status: 2, Warnings: 3, StatusKnown: true},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := newFrames(1).add(test.packets...)
			expected := newFrames(9).add(test.packets...)
			test.want.Bytes = uint64(len(expected.data))
			test.want.NextSequence = expected.sequence
			for _, chunk := range []int{0, 1, 3, 7} {
				c, _ := answering(response.data, chunk)
				var sink bytes.Buffer
				summary, err := c.Forward(&sink, test.shape, 9, 0, nil)
				if err != nil {
					t.Fatalf("chunk %d: %v", chunk, err)
				}
				if !bytes.Equal(sink.Bytes(), expected.data) {
					t.Fatalf("chunk %d: forwarded bytes differ\n got %x\nwant %x", chunk, sink.Bytes(), expected.data)
				}
				if (summary.Err == nil) != (test.want.Err == nil) || (summary.Err != nil && *summary.Err != *test.want.Err) {
					t.Fatalf("Err = %v, want %v", summary.Err, test.want.Err)
				}
				got, want := summary, test.want
				got.Err, want.Err = nil, nil
				if !want.StatusKnown {
					got.Status, want.Status = 0, 0
				}
				if got != want {
					t.Fatalf("chunk %d:\n got %+v\nwant %+v", chunk, got, want)
				}
				if c.Broken() || c.pending {
					t.Fatalf("broken=%t pending=%t after a complete response", c.Broken(), c.pending)
				}
				if want.StatusKnown && c.Status() != want.Status {
					t.Fatalf("Status() = %d, want %d", c.Status(), want.Status)
				}
			}
		})
	}
}

// tags: upstream_wire
func TestForwardRewritesStatementID(t *testing.T) {
	response := newFrames(1).add(prepareOK(7, 0, 1, 0), columnPayload("?"), eofPayload(2, 0))
	expected := newFrames(1).add(prepareOK(0xaabbccdd, 0, 1, 0), columnPayload("?"), eofPayload(2, 0))
	replacement := uint32(0xaabbccdd)
	c, _ := answering(response.data, 0)
	var sink bytes.Buffer
	summary, err := c.Forward(&sink, ShapePrepare, 1, 0, &replacement)
	if err != nil || summary.StatementID != 7 || !bytes.Equal(sink.Bytes(), expected.data) {
		t.Fatalf("summary=%+v err=%v\n got %x\nwant %x", summary, err, sink.Bytes(), expected.data)
	}
}

// tags: upstream_wire
func TestForwardSequenceWrapsAround(t *testing.T) {
	packets := [][]byte{{1}, columnPayload("a"), eofPayload(2, 0)}
	for index := 0; index < 700; index++ {
		packets = append(packets, rowPayload("value"))
	}
	packets = append(packets, eofPayload(2, 0))
	expected := newFrames(250).add(packets...)
	c, _ := answering(newFrames(1).add(packets...).data, 0)
	var sink bytes.Buffer
	summary, err := c.Forward(&sink, ShapeQuery, 250, 0, nil)
	if err != nil || summary.Rows != 700 || summary.NextSequence != expected.sequence || !bytes.Equal(sink.Bytes(), expected.data) {
		t.Fatalf("summary=%+v err=%v next=%d", summary, err, expected.sequence)
	}
}

// tags: upstream_wire
func TestForwardContinuationFrames(t *testing.T) {
	const limit = 10
	markers := strings.Repeat("\xff\xfe\x00\xfb", 20) // continuation frames start with marker bytes
	for size := 1; size < 60; size++ {
		row := rowPayload(markers[:size])
		packets := [][]byte{rowPayload("a longer definition than one frame"), eofPayload(2, 0), row, row, eofPayload(2, 0)}
		response, expected := newFrames(1), newFrames(200)
		response.limit, expected.limit = limit, limit
		response.add([]byte{1}).add(packets...)
		expected.add([]byte{1}).add(packets...)
		for _, chunk := range []int{0, 1, 5} {
			c, _ := answering(response.data, chunk)
			c.frameLimit = limit
			var sink bytes.Buffer
			summary, err := c.Forward(&sink, ShapeQuery, 200, 0, nil)
			if err != nil || summary.Rows != 2 || c.Broken() || !bytes.Equal(sink.Bytes(), expected.data) {
				t.Fatalf("size %d chunk %d: summary=%+v err=%v", size, chunk, summary, err)
			}
		}
	}
}

// tags: upstream_wire
func TestForwardRowLargerThanBuffer(t *testing.T) {
	for _, size := range []int{bufferBytes - 8, bufferBytes - 4, bufferBytes - 3, bufferBytes, bufferBytes + 1, 5*bufferBytes + 17} {
		row := rowPayload(strings.Repeat("z", size))
		packets := [][]byte{{1}, columnPayload("a"), eofPayload(2, 0), rowPayload("s"), row, rowPayload("s"), eofPayload(2, 0)}
		expected := newFrames(1).add(packets...)
		c, _ := answering(slices.Clone(expected.data), 1000)
		var sink bytes.Buffer
		summary, err := c.Forward(&sink, ShapeQuery, 1, 0, nil)
		if err != nil || summary.Rows != 3 || len(c.buffer) != bufferBytes || !bytes.Equal(sink.Bytes(), expected.data) {
			t.Fatalf("size %d: summary=%+v err=%v", size, summary, err)
		}
	}
}

// tags: upstream_wire
func TestForwardRefusesLocalInfile(t *testing.T) {
	first := [][]byte{{1}, columnPayload("a"), eofPayload(2|statusMoreResults, 0), rowPayload("1"), eofPayload(2|statusMoreResults, 0)}
	refusal := protocol.ErrorPayload(1148, "42000", infileErrorMessage)
	tests := []struct {
		name   string
		before [][]byte
		after  [][]byte
	}{
		{name: "server accepts the empty file", after: [][]byte{okPayload(0, 0, 2, 0)}},
		{name: "server reports an error", after: [][]byte{protocol.ErrorPayload(2, "HY000", "no")}},
		{name: "more results follow", after: append([][]byte{okPayload(0, 0, 2|statusMoreResults, 0)}, append(first, okPayload(0, 0, 2, 0))...)},
		{name: "after a result set", before: first, after: [][]byte{okPayload(0, 0, 2, 0)}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, server := socketPair(t)
			c := newConn(client)
			failed := make(chan error, 1)
			go func() {
				codec, _ := protocol.NewCodec(1 << 20)
				failed <- func() error {
					if _, err := codec.ReadMessage(server); err != nil {
						return err
					}
					request := newFrames(1).add(test.before...).add([]byte("\xfb/etc/passwd"))
					if _, err := server.Write(request.data); err != nil {
						return err
					}
					reply, err := codec.ReadMessage(server)
					if err != nil || len(reply.Payload) != 0 || reply.Sequence != request.sequence {
						return errors.New("client did not send an empty packet in sequence")
					}
					if _, err := server.Write(newFrames(request.sequence + 1).add(test.after...).data); err != nil {
						return err
					}
					if _, err := codec.ReadMessage(server); err != nil {
						return err
					}
					_, err = server.Write(newFrames(1).add(okPayload(0, 0, 2, 0)).data)
					return err
				}()
			}()
			if err := c.WriteCommand([]byte("\x03LOAD DATA"), 0); err != nil {
				t.Fatal(err)
			}
			var sink bytes.Buffer
			summary, err := c.Forward(&sink, ShapeQuery, 5, 0, nil)
			expected := newFrames(5).add(test.before...).add(refusal)
			if err != nil || !bytes.Equal(sink.Bytes(), expected.data) {
				t.Fatalf("err=%v\n got %x\nwant %x", err, sink.Bytes(), expected.data)
			}
			if summary.Err == nil || summary.Err.Code != 1148 || summary.Err.State != "42000" || summary.StatusKnown || summary.OK ||
				summary.NextSequence != expected.sequence || summary.Bytes != uint64(len(expected.data)) {
				t.Fatalf("summary = %+v", summary)
			}
			if err := c.Ping(context.Background()); err != nil || c.Broken() {
				t.Fatalf("connection unusable after refusal: %v", err)
			}
			if err := <-failed; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// failingSink accepts a number of bytes, then fails.
type failingSink struct {
	accept int
	err    error
}

// tags: upstream_wire
func (f *failingSink) Write(data []byte) (int, error) {
	count := min(f.accept, len(data))
	f.accept -= count
	if count < len(data) {
		return count, f.err
	}
	return count, nil
}

// tags: upstream_wire
func TestForwardSinkFailure(t *testing.T) {
	packets := [][]byte{{1}, columnPayload("a"), eofPayload(2, 0)}
	for index := 0; index < 5000; index++ {
		packets = append(packets, rowPayload("some row value"))
	}
	response := newFrames(1).add(append(packets, eofPayload(2, 0))...)
	gone := errors.New("client is gone")

	c, _ := answering(response.data, 0)
	summary, err := c.Forward(&failingSink{accept: 100, err: gone}, ShapeQuery, 1, 0, nil)
	var sinkError *SinkError
	if !errors.As(err, &sinkError) || !errors.Is(err, gone) || !c.Broken() || summary.Bytes != 100 {
		t.Fatalf("mid-response: summary=%+v err=%v broken=%t", summary, err, c.Broken())
	}

	// A response that was read to its end leaves the database side clean.
	c, _ = answering(newFrames(1).add(okPayload(1, 0, 2, 0)).data, 0)
	_, err = c.Forward(&failingSink{err: gone}, ShapeQuery, 1, 0, nil)
	if !errors.As(err, &sinkError) || c.Broken() || c.pending {
		t.Fatalf("after response: err=%v broken=%t", err, c.Broken())
	}

	c, _ = answering(newFrames(1).add(okPayload(1, 0, 2, 0)).data, 0)
	if _, err = c.Forward(&failingSink{accept: 3}, ShapeQuery, 1, 0, nil); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write: err=%v", err)
	}
}

// tags: upstream_wire
func TestForwardServerDisconnect(t *testing.T) {
	big := rowPayload(strings.Repeat("b", 3*bufferBytes))
	response := newFrames(1).add(
		[]byte{1}, columnPayload("a"), eofPayload(2|statusMoreResults, 0), rowPayload("1"), eofPayload(2|statusMoreResults, 0),
		[]byte{1}, columnPayload("b"), eofPayload(2, 0), big, rowPayload("2"), eofPayload(2, 0),
	)
	cuts := []int{0}
	for _, end := range response.ends[:len(response.ends)-1] {
		cuts = append(cuts, end-1, end, end+1, end+3, end+4, end+5)
	}
	cuts = append(cuts, response.ends[7]+bufferBytes+100, len(response.data)-1)
	for _, cut := range cuts {
		c, _ := answering(slices.Clone(response.data[:cut]), 0)
		var sink bytes.Buffer
		summary, err := c.Forward(&sink, ShapeQuery, 1, 0, nil)
		if err == nil || !c.Broken() || summary.StatusKnown {
			t.Fatalf("cut %d: err=%v broken=%t summary=%+v", cut, err, c.Broken(), summary)
		}
		wantNetError(t, err, false)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("cut %d: err=%v", cut, err)
		}
		if !bytes.HasPrefix(response.data, sink.Bytes()) || summary.Bytes != uint64(sink.Len()) {
			t.Fatalf("cut %d: forwarded %d bytes that are not a prefix", cut, sink.Len())
		}
		boundary := sink.Len() == 0 || slices.Contains(response.ends, sink.Len())
		if boundary == summary.PartialPacket {
			t.Fatalf("cut %d: PartialPacket=%t after %d bytes", cut, summary.PartialPacket, sink.Len())
		}
		complete := 0
		for _, end := range response.ends {
			if end <= cut {
				complete = end
			}
		}
		if !summary.PartialPacket && sink.Len() != complete {
			t.Fatalf("cut %d: forwarded %d bytes, %d were complete", cut, sink.Len(), complete)
		}
	}
}

// tags: upstream_wire
func TestForwardProtocolViolations(t *testing.T) {
	definition := len(columnPayload("a"))
	tests := []struct {
		name      string
		shape     ResponseShape
		data      []byte
		packets   int // valid packets before the violation
		forwarded int // and their size
	}{
		{name: "wrong first sequence", data: newFrames(2).add(okPayload(0, 0, 2, 0)).data},
		{name: "sequence gap", data: append(newFrames(1).add([]byte{1}).data, newFrames(3).add(columnPayload("a")).data...), packets: 1, forwarded: 5},
		{name: "empty packet", data: newFrames(1).add(nil).data},
		{name: "short OK", data: newFrames(1).add([]byte{0, 0, 0, 2}).data},
		{name: "short ERR", data: newFrames(1).add([]byte{0xff, 1}).data},
		{name: "EOF as first packet", data: newFrames(1).add(eofPayload(2, 0)).data},
		{name: "column count with trailing bytes", data: newFrames(1).add([]byte{1, 0}).data},
		{name: "missing definition", data: newFrames(1).add([]byte{2}, columnPayload("a"), eofPayload(2, 0), eofPayload(2, 0)).data, packets: 2, forwarded: 9 + definition},
		{name: "extra definition", data: newFrames(1).add([]byte{1}, columnPayload("a"), columnPayload("b"), eofPayload(2, 0)).data, packets: 2, forwarded: 9 + definition},
		{name: "short EOF", data: newFrames(1).add([]byte{1}, columnPayload("a"), []byte{0xfe}).data, packets: 2, forwarded: 9 + definition},
		{name: "short prepare", shape: ShapePrepare, data: newFrames(1).add(okPayload(0, 0, 2, 0)).data},
		{name: "simple with a result set", shape: ShapeSimple, data: newFrames(1).add([]byte{1}).data},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c, _ := answering(test.data, 0)
			var sink bytes.Buffer
			summary, err := c.Forward(&sink, test.shape, 1, 0, nil)
			if !errors.Is(err, ErrProtocol) || !c.Broken() {
				t.Fatalf("err=%v broken=%t", err, c.Broken())
			}
			// Packets before the violation are delivered, so an ERR can follow.
			if sink.Len() != test.forwarded || summary.NextSequence != uint8(1+test.packets) || summary.PartialPacket {
				t.Fatalf("forwarded %d bytes, summary=%+v", sink.Len(), summary)
			}
			if _, err := c.Forward(io.Discard, test.shape, 1, 0, nil); !errors.Is(err, ErrBroken) {
				t.Fatalf("second Forward err=%v", err)
			}
			if err := c.WriteCommand([]byte{3}, 0); !errors.Is(err, ErrBroken) {
				t.Fatalf("WriteCommand err=%v", err)
			}
		})
	}
}

// tags: upstream_wire
func TestForwardLeftoverBytesBreakTheConnection(t *testing.T) {
	complete := newFrames(1).add(okPayload(0, 0, 2, 0))
	c, _ := answering(append(slices.Clone(complete.data), 0x07), 0)
	var sink bytes.Buffer
	summary, err := c.Forward(&sink, ShapeQuery, 1, 0, nil)
	if err != nil || !summary.OK || !bytes.Equal(sink.Bytes(), complete.data) {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
	if !c.Broken() {
		t.Fatal("leftover byte went unnoticed")
	}
}

// tags: upstream_wire
// A server that drops an idle connection leaves an ERR behind that does not
// answer the next command.
func TestForwardReportsUnsolicitedError(t *testing.T) {
	c, _ := answering(newFrames(0).add(protocol.ErrorPayload(4031, "HY000", "disconnected because of inactivity")).data, 0)
	var sink bytes.Buffer
	summary, err := c.Forward(&sink, ShapeQuery, 1, 0, nil)
	var notice *ServerError
	if !errors.As(err, &notice) || notice.Code != 4031 || !c.Broken() || sink.Len() != 0 || summary.Err != nil || summary.NextSequence != 1 {
		t.Fatalf("summary=%+v err=%v sink=%x", summary, err, sink.Bytes())
	}
}

// tags: upstream_wire
func TestForwardFatalServerErrorBreaksTheConnection(t *testing.T) {
	for _, code := range []uint16{1053, 1927, 4031} {
		c, _ := answering(newFrames(1).add(protocol.ErrorPayload(code, "70100", "going away")).data, 0)
		summary, err := c.Forward(io.Discard, ShapeQuery, 1, 0, nil)
		if err != nil || summary.Err == nil || summary.Err.Code != code || !c.Broken() {
			t.Fatalf("code %d: summary=%+v err=%v broken=%t", code, summary, err, c.Broken())
		}
	}
}

// tags: upstream_wire
func TestForwardServerSideCursor(t *testing.T) {
	const cursorOpen = 2 | statusCursorExists
	response := newFrames(1).add([]byte{1}, columnPayload("a"), eofPayload(cursorOpen, 0))
	c, socket := answering(nil, 0)
	c.pending = false
	if err := c.WriteCommand([]byte{protocol.CommandStmtExecute, 1, 0, 0, 0, 1, 1, 0, 0, 0}, 0); err != nil {
		t.Fatal(err)
	}
	socket.input = slices.Clone(response.data)
	if summary, err := c.Forward(io.Discard, ShapeQuery, 1, 0, nil); err != nil || summary.ResultSets != 1 || c.Broken() {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}

	// Without a cursor request the flag means nothing and rows follow.
	response = newFrames(1).add([]byte{1}, columnPayload("a"), eofPayload(cursorOpen, 0), rowPayload("1"), eofPayload(2, 0))
	c, _ = answering(response.data, 0)
	if summary, err := c.Forward(io.Discard, ShapeQuery, 1, 0, nil); err != nil || summary.Rows != 1 || c.Broken() {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
}

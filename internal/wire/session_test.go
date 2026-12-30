package wire

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// tags: upstream_wire
// scriptedSession answers each command with the next response and records the
// commands.
func scriptedSession(t *testing.T, responses ...[][]byte) (*Conn, chan []byte) {
	t.Helper()
	client, server := socketPair(t)
	commands := make(chan []byte, len(responses))
	go func() {
		codec, _ := protocol.NewCodec(1 << 20)
		for _, response := range responses {
			command, err := codec.ReadMessage(server)
			if err != nil {
				return
			}
			commands <- command.Payload
			if _, err := server.Write(newFrames(1).add(response...).data); err != nil {
				return
			}
		}
	}()
	return newConn(client), commands
}

// tags: upstream_wire
func TestSessionHelpers(t *testing.T) {
	ctx := context.Background()
	rows := [][]byte{{2}, columnPayload("a"), columnPayload("b"), eofPayload(2, 0), append(rowPayload("1"), 0xfb), rowPayload("", strings.Repeat("v", 300)), eofPayload(3, 0)}
	c, commands := scriptedSession(t,
		[][]byte{okPayload(5, 9, 2, 0)},
		[][]byte{protocol.ErrorPayload(1064, "42000", "syntax")},
		rows, rows, rows,
		[][]byte{okPayload(0, 0, 3, 0)},
		[][]byte{okPayload(0, 0, 2, 0)},
		[][]byte{okPayload(0, 0, 2, 0)},
		[][]byte{protocol.ErrorPayload(1064, "42000", "syntax")},
	)

	summary, err := c.Exec(ctx, "UPDATE t")
	if err != nil || summary.AffectedRows != 5 || summary.LastInsertID != 9 || string(<-commands) != "\x03UPDATE t" {
		t.Fatalf("Exec: %+v %v", summary, err)
	}
	var rejection *ServerError
	if _, err = c.Exec(ctx, "BAD"); !errors.As(err, &rejection) || rejection.Code != 1064 || c.Broken() {
		t.Fatalf("Exec error: %v broken=%t", err, c.Broken())
	}
	if summary, err = c.Exec(ctx, "SELECT"); err != nil || summary.Rows != 2 || summary.Bytes != 0 {
		t.Fatalf("Exec rows: %+v %v", summary, err)
	}
	values, err := c.QueryRows(ctx, "SELECT", 2)
	if err != nil || len(values) != 2 || *values[0][0] != "1" || values[0][1] != nil || *values[1][0] != "" || len(*values[1][1]) != 300 {
		t.Fatalf("QueryRows: %v %v", values, err)
	}
	captured, summary, err := c.Capture(ctx, "SELECT", 1<<20)
	if err != nil || !bytes.Equal(captured, newFrames(1).add(rows...).data) || summary.Rows != 2 {
		t.Fatalf("Capture: %+v %v", summary, err)
	}
	if err = c.Ping(ctx); err != nil || c.Status() != 3 {
		t.Fatalf("Ping: %v status=%d", err, c.Status())
	}
	if err = c.ResetSession(ctx); err != nil || c.Status() != 2 {
		t.Fatalf("ResetSession: %v status=%d", err, c.Status())
	}
	if values, err = c.QueryRows(ctx, "SET x", 0); err != nil || values != nil {
		t.Fatalf("QueryRows without a result set: %v %v", values, err)
	}
	if captured, _, err = c.Capture(ctx, "BAD", 1<<10); !errors.As(err, &rejection) || len(captured) == 0 || c.Broken() {
		t.Fatalf("Capture error: %x %v", captured, err)
	}
	for _, want := range []string{"\x03BAD", "\x03SELECT", "\x03SELECT", "\x03SELECT", "\x0e", "\x1f"} {
		if got := string(<-commands); got != want {
			t.Fatalf("command %q, want %q", got, want)
		}
	}
}

// tags: upstream_wire
func TestSessionLimits(t *testing.T) {
	ctx := context.Background()
	response := [][]byte{{1}, columnPayload("a"), eofPayload(2, 0)}
	for index := 0; index < 5000; index++ {
		response = append(response, rowPayload("0123456789"))
	}
	response = append(response, eofPayload(2, 0))

	c, _ := scriptedSession(t, response)
	if _, err := c.QueryRows(ctx, "SELECT", 4999); !errors.Is(err, ErrResultTooLarge) || !c.Broken() {
		t.Fatalf("QueryRows: %v broken=%t", err, c.Broken())
	}
	c, _ = scriptedSession(t, response)
	if rows, err := c.QueryRows(ctx, "SELECT", 5000); err != nil || len(rows) != 5000 {
		t.Fatalf("QueryRows at the limit: %d rows, %v", len(rows), err)
	}
	c, _ = scriptedSession(t, response)
	frames, _, err := c.Capture(ctx, "SELECT", 1000)
	var sinkError *SinkError
	if !errors.Is(err, ErrResultTooLarge) || errors.As(err, &sinkError) || frames != nil || !c.Broken() {
		t.Fatalf("Capture: %v broken=%t", err, c.Broken())
	}
}

// tags: upstream_wire
func TestSessionContext(t *testing.T) {
	client, server := socketPair(t)
	c := newConn(client)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Ping(ended); !errors.Is(err, context.Canceled) || c.Broken() {
		t.Fatalf("ended context: %v broken=%t", err, c.Broken())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := c.Exec(ctx, "SELECT SLEEP(60)"); !errors.Is(err, context.DeadlineExceeded) || !c.Broken() || time.Since(started) > 5*time.Second {
		t.Fatalf("%v broken=%t after %s", err, c.Broken(), time.Since(started))
	}
	_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := server.Read(make([]byte, 64)); err != nil {
		t.Fatal(err)
	}
	var timeout net.Error
	if _, err := server.Read(make([]byte, 1)); err == nil || (errors.As(err, &timeout) && timeout.Timeout()) {
		t.Fatalf("socket still open after the context ended: %v", err)
	}
}

// tags: upstream_wire
func TestDecodeRowsRejectsMalformedInput(t *testing.T) {
	definitions := [][]byte{{2}, columnPayload("a"), columnPayload("b"), eofPayload(2, 0)}
	for name, row := range map[string][]byte{
		"too few columns": rowPayload("only"), "too many columns": rowPayload("a", "b", "c"), "length past the end": {0xfb, 9, 'x'}, "marker as length": {0xff, 0xff},
	} {
		if rows, err := decodeRows(newFrames(1).add(definitions...).add(row, eofPayload(2, 0)).data, protocol.MaxFramePayload); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: rows=%v err=%v", name, rows, err)
		}
	}
	complete := newFrames(1).add(definitions...).add(rowPayload("a", "b"), eofPayload(2, 0)).data
	for cut := range complete {
		if _, err := decodeRows(complete[:cut], protocol.MaxFramePayload); !errors.Is(err, ErrProtocol) {
			t.Fatalf("cut %d: %v", cut, err)
		}
	}
}

// tags: upstream_wire
func TestDecodeRowsJoinsContinuationFrames(t *testing.T) {
	long := strings.Repeat("\xfe\xff", 40)
	response := newFrames(1)
	response.limit = 9
	response.add([]byte{1}, columnPayload("a"), eofPayload(2, 0), rowPayload(long), rowPayload("12345678"), eofPayload(2, 0))
	rows, err := decodeRows(response.data, 9)
	if err != nil || len(rows) != 2 || *rows[0][0] != long || *rows[1][0] != "12345678" {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
}

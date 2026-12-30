package wire

import (
	"bytes"
	"context"
	"strings"
	"testing"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// fuzzFrameLimit is small so generated input reaches continuation frames.
const fuzzFrameLimit = 64

// tags: upstream_wire
func fuzzConn(data []byte, chunk uint8) (*Conn, *memoryConn) {
	c, socket := answering(bytes.Clone(data), int(chunk))
	c.frameLimit = fuzzFrameLimit
	return c, socket
}

// tags: upstream_wire
// FuzzForward feeds arbitrary server bytes to Forward. Whatever is accepted
// must be a well-formed response: forwarding the output again has to give the
// same bytes and the same summary.
func FuzzForward(f *testing.F) {
	add := func(shape ResponseShape, packets ...[]byte) {
		response := newFrames(1)
		response.limit = fuzzFrameLimit
		f.Add(response.add(packets...).data, uint8(shape), uint8(0))
	}
	add(ShapeQuery, okPayload(1, 2, 3, 4))
	add(ShapeQuery, []byte{1}, columnPayload("a"), eofPayload(10, 0), rowPayload(strings.Repeat("x", 200)), eofPayload(10, 0), okPayload(0, 0, 2, 0))
	add(ShapeQuery, []byte{1}, columnPayload("a"), eofPayload(2, 0), protocol.ErrorPayload(1317, "70100", "interrupted"))
	add(ShapeQuery, []byte("\xfb/etc/passwd"))
	add(ShapePrepare, prepareOK(7, 1, 1, 0), columnPayload("?"), eofPayload(2, 0), columnPayload("a"), eofPayload(2, 0))
	add(ShapeFieldList, columnPayload("a"), eofPayload(2, 0))
	add(ShapeSimple, eofPayload(2, 0))
	f.Fuzz(func(t *testing.T, data []byte, shape, chunk uint8) {
		c, socket := fuzzConn(data, chunk)
		var sink bytes.Buffer
		summary, err := c.Forward(&sink, ResponseShape(shape%5), 1, 0, nil)
		if len(c.buffer) != bufferBytes || sink.Len() > len(data)+128 || summary.Bytes != uint64(sink.Len()) {
			t.Fatalf("%d input bytes became %d, summary=%+v", len(data), sink.Len(), summary)
		}
		if err != nil {
			if !c.Broken() {
				t.Fatalf("connection usable after %v", err)
			}
			return
		}
		if socket.written.Len() != 0 {
			return // a refused LOCAL INFILE is not forwarded as received
		}
		again, _ := fuzzConn(sink.Bytes(), 0)
		var second bytes.Buffer
		repeated, err := again.Forward(&second, ResponseShape(shape%5), 1, 0, nil)
		if err != nil || !bytes.Equal(second.Bytes(), sink.Bytes()) {
			t.Fatalf("output is not a valid response: %v", err)
		}
		repeated.Err, summary.Err = nil, nil
		if repeated != summary {
			t.Fatalf("summary changed\n was %+v\n now %+v", summary, repeated)
		}
	})
}

// tags: upstream_wire
// FuzzQueryRows feeds arbitrary server bytes to the row decoder.
func FuzzQueryRows(f *testing.F) {
	response := newFrames(1)
	response.limit = fuzzFrameLimit
	f.Add(response.add([]byte{2}, columnPayload("a"), columnPayload("b"), eofPayload(2, 0), append(rowPayload("1"), 0xfb), rowPayload(strings.Repeat("x", 90), "y"), eofPayload(2, 0)).data)
	f.Add(newFrames(1).add(okPayload(0, 0, 2, 0)).data)
	f.Fuzz(func(t *testing.T, data []byte) {
		c, _ := fuzzConn(data, 0)
		c.pending = false
		c.sequence = 0
		// Exercise the decoder directly as well: Forward filters most input.
		_, _ = decodeRows(data, fuzzFrameLimit)
		rows, err := c.QueryRows(context.Background(), "SELECT", 10)
		if len(rows) > 10 || (err != nil && rows != nil) {
			t.Fatalf("%d rows, err=%v", len(rows), err)
		}
	})
}

// tags: upstream_wire
// FuzzHandshake feeds arbitrary server bytes to the connection phase. The
// password must never leave in the clear or show up in an error.
func FuzzHandshake(f *testing.F) {
	key := publicKeyPEM(f, &testRSAKey().PublicKey)
	greet := func(plugin string) *frames {
		script := newFrames(0).add(greetingPayload(testServerVersion, plugin, testChallenge, offeredByServer))
		script.sequence = 2
		return script
	}
	f.Add(greet(pluginNative).add(okPayload(0, 0, 2, 0)).data)
	f.Add(greet(pluginCachingSHA2).add([]byte{1, 3}, okPayload(0, 0, 2, 0)).data)
	f.Add(greet(pluginSHA256).add(append([]byte{1}, key...)).data)
	f.Add(greet("dialog").add([]byte("\xfeclient_ed25519\x00" + testNonce)).data)
	f.Add(greet(pluginNative).add([]byte("\xfemysql_clear_password\x00")).data)
	f.Add(newFrames(0).add(protocol.ErrorPayload(1040, "08004", "Too many connections")).data)
	f.Fuzz(func(t *testing.T, data []byte) {
		c, socket := answering(bytes.Clone(data), 1)
		c.sequence = 0
		c.pending = false
		err := c.handshake(context.Background(), Config{User: "app", Password: testPassword})
		if bytes.Contains(socket.written.Bytes(), []byte(testPassword)) {
			t.Fatal("password written in cleartext")
		}
		if err != nil && (!c.Broken() || strings.Contains(err.Error(), testPassword)) {
			t.Fatalf("err=%v broken=%t", err, c.Broken())
		}
	})
}

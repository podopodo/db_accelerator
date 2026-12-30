package wire

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// tags: upstream_wire
func TestWriteCommandSplitsFrames(t *testing.T) {
	previous := maxFramePayload
	maxFramePayload = 8
	t.Cleanup(func() { maxFramePayload = previous })
	for size := 1; size <= 25; size++ {
		payload := bytes.Repeat([]byte{'q'}, size)
		c, socket := answering(nil, 0)
		c.pending = false
		if err := c.WriteCommand(payload, time.Second); err != nil {
			t.Fatal(err)
		}
		expected := newFrames(0)
		expected.limit = 8
		expected.add(payload)
		if !bytes.Equal(socket.written.Bytes(), expected.data) {
			t.Fatalf("size %d:\n got %x\nwant %x", size, socket.written.Bytes(), expected.data)
		}
		if c.sequence != expected.sequence {
			t.Fatalf("size %d: response expected at %d, want %d", size, c.sequence, expected.sequence)
		}
	}
}

// tags: upstream_wire
func TestWriteCommandLargerThanBuffer(t *testing.T) {
	for _, size := range []int{bufferBytes - headerBytes, bufferBytes, 3*bufferBytes + 5} {
		payload := bytes.Repeat([]byte{'q'}, size)
		c, socket := answering(nil, 0)
		c.pending = false
		if err := c.WriteCommandNoReply(payload, 0); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(socket.written.Bytes(), newFrames(0).add(payload).data) {
			t.Fatalf("size %d: wrong bytes", size)
		}
		if c.pending {
			t.Fatal("a command without a response left the connection waiting")
		}
	}
}

// tags: upstream_wire
func TestWriteCommandRefusesToDesynchronize(t *testing.T) {
	c, socket := answering(nil, 0)
	if err := c.WriteCommand([]byte{3}, 0); !errors.Is(err, ErrProtocol) || !c.Broken() || socket.written.Len() != 0 {
		t.Fatalf("command while a response is pending: err=%v broken=%t", err, c.Broken())
	}
	c, socket = answering(nil, 0)
	c.pending = false
	c.write = 1
	if err := c.WriteCommand([]byte{3}, 0); !errors.Is(err, ErrProtocol) || !c.Broken() || socket.written.Len() != 0 {
		t.Fatalf("command with unread bytes: err=%v broken=%t", err, c.Broken())
	}
	c, _ = answering(nil, 0)
	c.pending = false
	if err := c.WriteCommand(nil, 0); err == nil || c.Broken() {
		t.Fatalf("empty command: err=%v broken=%t", err, c.Broken())
	}
}

// tags: upstream_wire
func TestWriteCommandTimeout(t *testing.T) {
	client, _ := net.Pipe() // nobody reads the other end
	defer client.Close()
	c := newConn(client)
	err := c.WriteCommand([]byte{3}, 20*time.Millisecond)
	wantNetError(t, err, true)
	if !c.Broken() {
		t.Fatal("connection still usable after a failed write")
	}
}

// tags: upstream_wire
func TestCloseInterruptsForward(t *testing.T) {
	client, _ := socketPair(t)
	c := newConn(client)
	if err := c.WriteCommand([]byte{3}, 0); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(20*time.Millisecond, func() { _ = c.Close() })
	_, err := c.Forward(nil, ShapeQuery, 1, 0, nil)
	if !errors.Is(err, net.ErrClosed) || !c.Broken() {
		t.Fatalf("err=%v broken=%t", err, c.Broken())
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// tags: upstream_wire
func TestQuitSendsQuitOnlyWhenIdle(t *testing.T) {
	c, socket := answering(nil, 0)
	c.pending = false
	c.Quit()
	if !bytes.Equal(socket.written.Bytes(), []byte{1, 0, 0, 0, protocol.CommandQuit}) || !c.Broken() {
		t.Fatalf("written %x broken=%t", socket.written.Bytes(), c.Broken())
	}
	c, socket = answering(nil, 0)
	c.Quit()
	if socket.written.Len() != 0 || !c.Broken() {
		t.Fatalf("busy connection wrote %x", socket.written.Bytes())
	}
}

// tags: upstream_wire
func TestConfigHidesPassword(t *testing.T) {
	config := Config{Address: "db:3306", User: "app", Password: "s3cret-canary", Database: "shop", TLS: &tls.Config{}}
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		for _, value := range []any{config, &config, []Config{config}, struct{ Config Config }{config}} {
			if text := fmt.Sprintf(format, value); strings.Contains(text, "s3cret") {
				t.Fatalf("%s reveals the password: %s", format, text)
			}
		}
	}
	if text := config.String(); !strings.Contains(text, "db:3306") || !strings.Contains(text, "app") {
		t.Fatalf("String() = %s", text)
	}
}

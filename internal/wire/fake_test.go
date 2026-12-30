package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// memoryConn is a net.Conn that serves scripted bytes in chunks, then EOF.
type memoryConn struct {
	input   []byte
	chunk   int // bytes per read; 0 means as many as fit
	written bytes.Buffer
}

// tags: upstream_wire
func (m *memoryConn) Read(target []byte) (int, error) {
	if len(m.input) == 0 {
		return 0, io.EOF
	}
	if m.chunk > 0 && len(target) > m.chunk {
		target = target[:m.chunk]
	}
	count := copy(target, m.input)
	m.input = m.input[count:]
	return count, nil
}

// tags: upstream_wire
func (m *memoryConn) Write(data []byte) (int, error) { return m.written.Write(data) }

// tags: upstream_wire
func (m *memoryConn) Close() error { return nil }

// tags: upstream_wire
func (m *memoryConn) LocalAddr() net.Addr { return &net.TCPAddr{} }

// tags: upstream_wire
func (m *memoryConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

// tags: upstream_wire
func (m *memoryConn) SetDeadline(time.Time) error { return nil }

// tags: upstream_wire
func (m *memoryConn) SetReadDeadline(time.Time) error { return nil }

// tags: upstream_wire
func (m *memoryConn) SetWriteDeadline(time.Time) error { return nil }

// frames builds a packet stream with consecutive sequence numbers.
type frames struct {
	data     []byte
	sequence uint8
	limit    int
	ends     []int // offsets at which a complete packet ends
}

// tags: upstream_wire
func newFrames(sequence uint8) *frames {
	return &frames{sequence: sequence, limit: protocol.MaxFramePayload}
}

// tags: upstream_wire
func (f *frames) add(payloads ...[]byte) *frames {
	for _, payload := range payloads {
		for {
			size := min(len(payload), f.limit)
			f.data = append(f.data, byte(size), byte(size>>8), byte(size>>16), f.sequence)
			f.data = append(f.data, payload[:size]...)
			f.sequence++
			payload = payload[size:]
			if size < f.limit {
				break
			}
		}
		f.ends = append(f.ends, len(f.data))
	}
	return f
}

// tags: upstream_wire
// answering returns a connection whose server has already answered the pending
// command with input.
func answering(input []byte, chunk int) (*Conn, *memoryConn) {
	socket := &memoryConn{input: input, chunk: chunk}
	c := newConn(socket)
	c.sequence = 1
	c.pending = true
	return c, socket
}

// tags: upstream_wire
// socketPair returns two ends of a loopback TCP connection.
func socketPair(t testing.TB) (client, server net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err = net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server, err = listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return client, server
}

// tags: upstream_wire
func okPayload(affected, inserted uint64, status, warnings uint16) []byte {
	return protocol.OKPayload(affected, inserted, status, warnings)
}

// tags: upstream_wire
func eofPayload(status, warnings uint16) []byte { return protocol.EOFPayload(status, warnings) }

// tags: upstream_wire
func columnPayload(name string) []byte {
	return protocol.ColumnDefinitionPayload(protocol.ColumnDefinition{Name: name, Type: protocol.ColumnTypeVarString})
}

// tags: upstream_wire
func rowPayload(values ...string) []byte {
	var payload []byte
	for _, value := range values {
		payload = protocol.AppendLengthEncodedBytes(payload, []byte(value))
	}
	return payload
}

// tags: upstream_wire
func prepareOK(id uint32, columns, parameters, warnings uint16) []byte {
	payload := binary.LittleEndian.AppendUint32([]byte{0}, id)
	payload = binary.LittleEndian.AppendUint16(payload, columns)
	payload = binary.LittleEndian.AppendUint16(payload, parameters)
	return binary.LittleEndian.AppendUint16(append(payload, 0), warnings)
}

// tags: upstream_wire
func wantNetError(t testing.TB, err error, timeout bool) {
	t.Helper()
	var network net.Error
	if !errors.As(err, &network) || network.Timeout() != timeout {
		t.Fatalf("error = %v (%T), want net.Error with Timeout()=%t", err, err, timeout)
	}
}

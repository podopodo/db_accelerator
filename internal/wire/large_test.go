package wire

import (
	"bytes"
	"io"
	"runtime"
	"testing"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// generatedConn serves bytes from a reader, so a test can receive more than it
// could hold.
type generatedConn struct {
	memoryConn
	source io.Reader
}

// tags: upstream_wire
func (g *generatedConn) Read(target []byte) (int, error) { return g.source.Read(target) }

// repeated yields the same bytes over and over.
type repeated struct {
	data   []byte
	offset int
}

// tags: upstream_wire
func (r *repeated) Read(target []byte) (int, error) {
	count := copy(target, r.data[r.offset:])
	r.offset = (r.offset + count) % len(r.data)
	return count, nil
}

// frameChecker follows frame headers in a forwarded stream without keeping it.
type frameChecker struct {
	t         *testing.T
	header    []byte
	remaining int
	sequence  uint8
	frames    int
	bytes     int64
}

// tags: upstream_wire
func (f *frameChecker) Write(data []byte) (int, error) {
	total := len(data)
	f.bytes += int64(total)
	for len(data) > 0 {
		if f.remaining > 0 {
			skip := min(f.remaining, len(data))
			f.remaining -= skip
			data = data[skip:]
			continue
		}
		f.header = append(f.header, data[0])
		data = data[1:]
		if len(f.header) == headerBytes {
			if f.header[3] != f.sequence {
				f.t.Fatalf("frame %d has sequence %d, want %d", f.frames, f.header[3], f.sequence)
			}
			f.remaining = int(f.header[0]) | int(f.header[1])<<8 | int(f.header[2])<<16
			f.header = f.header[:0]
			f.sequence++
			f.frames++
		}
	}
	return total, nil
}

// tags: upstream_wire
// allocated runs action and returns the bytes it allocated.
func allocated(action func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	action()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// tags: upstream_wire
func TestForwardFortyEightMiBRowInConstantMemory(t *testing.T) {
	const size = 48 << 20
	head := newFrames(1).add([]byte{1}, columnPayload("a"), eofPayload(2, 0))
	parts := []io.Reader{bytes.NewReader(head.data)}
	prefix := protocol.AppendLengthEncodedInteger(nil, size)
	sequence, remaining := head.sequence, size+len(prefix)
	for frame := 0; remaining >= 0; frame++ {
		length := min(remaining, protocol.MaxFramePayload)
		header := []byte{byte(length), byte(length >> 8), byte(length >> 16), sequence}
		sequence++
		if frame == 0 {
			header = append(header, prefix...)
			length -= len(prefix)
			remaining -= len(prefix)
		}
		// Every continuation frame starts with 0xff, the ERR marker.
		parts = append(parts, bytes.NewReader(header), io.LimitReader(&repeated{data: bytes.Repeat([]byte{0xff}, 4096)}, int64(length)))
		remaining -= length
		if length < protocol.MaxFramePayload-len(prefix) {
			break
		}
	}
	parts = append(parts, bytes.NewReader(newFrames(sequence).add(eofPayload(2, 0)).data))
	c := newConn(&generatedConn{source: io.MultiReader(parts...)})
	c.sequence = 1
	sink := &frameChecker{t: t, sequence: 254}
	var summary Summary
	var err error
	used := allocated(func() { summary, err = c.Forward(sink, ShapeQuery, 254, 0, nil) })
	if err != nil || summary.Rows != 1 || summary.Bytes != uint64(sink.bytes) || sink.bytes < size || summary.NextSequence != sink.sequence {
		t.Fatalf("summary=%+v err=%v forwarded=%d", summary, err, sink.bytes)
	}
	if used > 64<<10 {
		t.Fatalf("forwarding allocated %d bytes", used)
	}
}

// tags: upstream_wire
func TestForwardMillionRowsInConstantMemory(t *testing.T) {
	const rounds = 4000 // of 256 rows, after which sequence numbers repeat
	head := newFrames(1).add([]byte{1}, columnPayload("a"), eofPayload(2, 0))
	block := newFrames(head.sequence)
	for index := 0; index < 256; index++ {
		block.add(rowPayload("a short row value"))
	}
	c := newConn(&generatedConn{source: io.MultiReader(
		bytes.NewReader(head.data),
		io.LimitReader(&repeated{data: block.data}, int64(rounds*len(block.data))),
		bytes.NewReader(newFrames(head.sequence).add(eofPayload(2, 0)).data),
	)})
	c.sequence = 1
	sink := &frameChecker{t: t, sequence: 7}
	var summary Summary
	var err error
	used := allocated(func() { summary, err = c.Forward(sink, ShapeQuery, 7, 0, nil) })
	if err != nil || summary.Rows != rounds*256 || used > 64<<10 {
		t.Fatalf("summary=%+v err=%v allocated=%d", summary, err, used)
	}
}

// tags: upstream_wire
// Real 16 MiB frames, including the lengths that need an empty last frame.
func TestRealFrameLimit(t *testing.T) {
	for _, size := range []int{protocol.MaxFramePayload - 1, protocol.MaxFramePayload, protocol.MaxFramePayload + 1, 2 * protocol.MaxFramePayload} {
		payload := bytes.Repeat([]byte("\x03\xfe\xff\x00\xfb"), size/5+1)[:size]
		c, socket := answering(nil, 0)
		c.pending = false
		if err := c.WriteCommand(payload, 0); err != nil {
			t.Fatal(err)
		}
		expected := newFrames(0).add(payload)
		if !bytes.Equal(socket.written.Bytes(), expected.data) || c.sequence != expected.sequence {
			t.Fatalf("size %d: command framed wrongly", size)
		}

		row := append([]byte{0x00}, payload[1:]...)
		packets := [][]byte{{1}, columnPayload("a"), eofPayload(2, 0), row, rowPayload("next"), eofPayload(2, 0)}
		c, _ = answering(newFrames(1).add(packets...).data, 0)
		var sink bytes.Buffer
		summary, err := c.Forward(&sink, ShapeQuery, 3, 0, nil)
		if err != nil || summary.Rows != 2 || !bytes.Equal(sink.Bytes(), newFrames(3).add(packets...).data) {
			t.Fatalf("size %d: summary=%+v err=%v", size, summary, err)
		}
	}
}

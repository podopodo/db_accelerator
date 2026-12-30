package wire

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// tags: upstream_wire
// BenchmarkForward shows that allocations do not grow with the row count.
func BenchmarkForward(b *testing.B) {
	for _, rows := range []int{1, 1000, 100000} {
		packets := [][]byte{{2}, columnPayload("a"), columnPayload("b"), eofPayload(2, 0)}
		for index := 0; index < rows; index++ {
			packets = append(packets, rowPayload("12345678", "2024-01-02 03:04:05"))
		}
		response := newFrames(1).add(append(packets, eofPayload(2, 0))...).data
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			c, socket := answering(nil, 0)
			b.SetBytes(int64(len(response)))
			b.ReportAllocs()
			for iteration := 0; iteration < b.N; iteration++ {
				socket.input = response
				c.sequence = 1
				if _, err := c.Forward(io.Discard, ShapeQuery, 1, 0, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// tags: upstream_wire
// BenchmarkRoundTrip covers one small statement over loopback TCP: write,
// await and forward.
func BenchmarkRoundTrip(b *testing.B) {
	client, server := socketPair(b)
	response := newFrames(1).add([]byte{1}, columnPayload("a"), eofPayload(2, 0), rowPayload("1"), eofPayload(2, 0)).data
	go func() {
		request := make([]byte, 64)
		for {
			if _, err := server.Read(request); err != nil {
				return
			}
			if _, err := server.Write(response); err != nil {
				return
			}
		}
	}()
	c := newConn(client)
	command := append([]byte{protocol.CommandQuery}, "SELECT 1"...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	poll := func() error { return nil }
	b.ReportAllocs()
	for iteration := 0; iteration < b.N; iteration++ {
		if err := c.WriteCommand(command, time.Second); err != nil {
			b.Fatal(err)
		}
		if err := c.AwaitResponse(ctx, time.Second, 100*time.Millisecond, poll); err != nil {
			b.Fatal(err)
		}
		if _, err := c.Forward(io.Discard, ShapeQuery, 1, time.Second, nil); err != nil {
			b.Fatal(err)
		}
	}
}

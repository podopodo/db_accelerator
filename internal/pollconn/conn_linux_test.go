package pollconn

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// pair returns a wrapped connection and its unwrapped peer.
// tags: testkit, network_polling
func pair(t *testing.T) (*conn, *net.TCPConn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	near, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	far, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = near.Close(); _ = far.Close() })
	return Wrap(near).(*conn), far.(*net.TCPConn)
}

// bothWays runs a test with and without polling: results must not differ.
// tags: testkit, network_polling
func bothWays(t *testing.T, test func(t *testing.T)) {
	for name, polls := range map[string]bool{"polling": true, "parking": false} {
		t.Run(name, func(t *testing.T) {
			setGate(t, 8, polls, polls)
			defer Session()()
			test(t)
		})
	}
}

// tags: network_polling
func TestReadsDeliverEveryByteInOrder(t *testing.T) {
	bothWays(t, func(t *testing.T) {
		near, far := pair(t)
		sent := make([]byte, 1<<20)
		_, _ = rand.Read(sent)
		go func() {
			for rest := sent; len(rest) > 0; {
				size := min(len(rest), 1+int(rest[0])*97)
				if _, err := far.Write(rest[:size]); err != nil {
					return
				}
				time.Sleep(time.Duration(rest[0]) * time.Microsecond)
				rest = rest[size:]
			}
			_ = far.CloseWrite()
		}()
		received, err := io.ReadAll(near)
		if err != nil || !bytes.Equal(received, sent) {
			t.Fatalf("%d of %d bytes, equal %t, err %v", len(received), len(sent), bytes.Equal(received, sent), err)
		}
	})
}

// tags: network_polling
func TestReadErrorsAreThoseOfTheNetPackage(t *testing.T) {
	bothWays(t, func(t *testing.T) {
		var buffer [10]byte
		near, _ := pair(t)
		for _, wait := range []time.Duration{-time.Second, 20 * time.Microsecond, 5 * time.Millisecond} {
			_ = near.SetReadDeadline(time.Now().Add(wait))
			started := time.Now()
			count, err := near.Read(buffer[:])
			if count != 0 || !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(started) > time.Second {
				t.Fatalf("deadline in %s: %d bytes, %v after %s", wait, count, err, time.Since(started))
			}
		}
		_ = near.SetReadDeadline(time.Time{})
		time.AfterFunc(5*time.Millisecond, func() { _ = near.SetReadDeadline(time.Unix(1, 0)) })
		if _, err := near.Read(buffer[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("deadline moved during a read: %v", err)
		}
		_ = near.SetReadDeadline(time.Time{})
		time.AfterFunc(5*time.Millisecond, func() { _ = near.Close() })
		if _, err := near.Read(buffer[:]); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("closed during a read: %v", err)
		}
		if _, err := near.Read(buffer[:]); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("closed before a read: %v", err)
		}

		near, far := pair(t)
		_, _ = far.Write([]byte("last words"))
		_ = far.Close()
		if count, err := io.ReadFull(near, buffer[:]); count != 10 || err != nil {
			t.Fatalf("data before the end: %d, %v", count, err)
		}
		for range 2 {
			if _, err := near.Read(buffer[:]); err != io.EOF {
				t.Fatalf("after the end: %v", err)
			}
		}

		near, far = pair(t)
		_ = far.SetLinger(0) // makes Close send a reset
		_ = far.Close()
		time.Sleep(5 * time.Millisecond)
		_, err := near.Read(buffer[:])
		var failure *net.OpError
		if !errors.Is(err, syscall.ECONNRESET) || !errors.As(err, &failure) || failure.Op != "read" {
			t.Fatalf("reset by the peer: %v", err)
		}
		if count, err := near.Read(nil); count != 0 || err != nil {
			t.Fatalf("empty read: %d, %v", count, err)
		}
	})
}

// Many sessions at once take turns with polling and leave the counters even.
// tags: network_polling
func TestManyConnectionsShareTheProcessors(t *testing.T) {
	setGate(t, 4, true, true)
	const clients, rounds = 16, 300
	var wait sync.WaitGroup
	for client := range clients {
		near, far := pair(t)
		wait.Add(2)
		go func() {
			defer wait.Done()
			_, _ = io.CopyN(far, far, rounds*8)
		}()
		go func() {
			defer wait.Done()
			defer Session()()
			sent, got := bytes.Repeat([]byte{byte(client)}, 8), make([]byte, 8)
			for round := range rounds {
				sent[7] = byte(round)
				if _, err := near.Write(sent); err != nil {
					t.Error(err)
					return
				}
				if _, err := io.ReadFull(near, got); err != nil || !bytes.Equal(got, sent) {
					t.Errorf("client %d round %d: %v %v", client, round, got, err)
					return
				}
			}
		}()
	}
	wait.Wait()
	if polledTime.Load() == 0 {
		t.Error("nobody has polled")
	}
}

const clientVariable = "POLLCONN_TEST_CLIENT"

// TestClientProcess is no test. It is the client of the next one, which has to
// be another program: threads of the same one would take part in Go's
// scheduling.
// tags: testkit, network_polling
func TestClientProcess(t *testing.T) {
	address, pause, found := strings.Cut(os.Getenv(clientVariable), "/")
	if !found {
		t.Skip("used by TestQuietClientsAreServedBesideABusyOne")
	}
	wait, err := time.ParseDuration(pause)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	var took []time.Duration
	buffer := make([]byte, 8)
	for began := time.Now(); time.Since(began) < 700*time.Millisecond; {
		if wait > 0 {
			time.Sleep(wait)
		} else if len(took)%300 == 299 {
			// Now and then even a busy session has to wait for longer. The thread
			// that watched the network then goes on with this session.
			time.Sleep(400 * time.Microsecond)
		}
		started := time.Now()
		if _, err := connection.Write(buffer); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(connection, buffer); err != nil {
			t.Fatal(err)
		}
		took = append(took, time.Since(started))
	}
	slices.Sort(took)
	fmt.Printf("MEDIAN %s\n", took[len(took)/2])
}

// A client that never pauses must not keep the network from being watched for
// the others. Go itself would notice their data only after up to 10
// milliseconds.
// tags: network_polling
func TestQuietClientsAreServedBesideABusyOne(t *testing.T) {
	if cpuLimit() < 3 {
		t.Skip("needs processors for the clients as well")
	}
	setGate(t, 2, true, true)
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var sessions sync.WaitGroup
	defer sessions.Wait()
	defer listener.Close()
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			sessions.Add(1)
			go func() {
				defer sessions.Done()
				defer connection.Close()
				defer Session()()
				near, buffer := WrapClient(connection), make([]byte, 8)
				for {
					count, err := near.Read(buffer)
					if err != nil {
						return
					}
					_, _ = near.Write(buffer[:count])
				}
			}()
		}
	}()
	median := func(pause string) time.Duration {
		client := exec.Command(os.Args[0], "-test.run=^TestClientProcess$")
		client.Env = append(os.Environ(), clientVariable+"="+listener.Addr().String()+"/"+pause)
		out, err := client.Output()
		_, value, _ := strings.Cut(string(out), "MEDIAN ")
		value, _, _ = strings.Cut(value, "\n")
		result, parseError := time.ParseDuration(value)
		if err != nil || parseError != nil {
			t.Errorf("client: %v %v %s", err, parseError, out)
		}
		return result
	}
	// The machine that runs the test may be busy with other things.
	var quiet time.Duration
	for range 5 {
		busy := make(chan struct{})
		go func() { defer close(busy); median("0s") }()
		quiet = median("2ms")
		<-busy
		if quiet < 700*time.Microsecond {
			return
		}
	}
	t.Errorf("beside a busy client, half of the answers took longer than %s", quiet)
}

// tags: network_polling
func TestWrapLeavesOtherConnectionsAlone(t *testing.T) {
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	if Wrap(near) != near {
		t.Error("a pipe was wrapped")
	}
}

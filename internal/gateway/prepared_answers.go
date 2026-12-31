package gateway

import (
	"encoding/binary"
	"io"
	"sync"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

const (
	answerLifetime = time.Minute
	maxAnswers     = 4096
	maxAnswerBytes = 32 << 20 // of all together
	maxOneAnswer   = 64 << 10
)

// storedAnswer is what the database answered to a PREPARE or to a question for
// variables. The answer to a PREPARE describes parameters and columns, so it is
// the same for every client with the same settings until a table changes.
type storedAnswer struct {
	frames     []byte
	statuses   []int // where frames contains the status of the session
	parameters int
	columns    int
	storedAt   time.Time
}

// answerCache lets the gateway give a known answer itself. Web frameworks
// prepare the same statements again for every request.
//
// A client that gets an answer to PREPARE from it is in the same position as one that has
// prepared the statement a moment earlier: when a table has changed since, the
// database notices at EXECUTE and sends the current columns with the rows.
type answerCache struct {
	mu         sync.Mutex
	byKey      map[string]*storedAnswer
	bytes      int
	generation uint64 // rises when tables may have changed
}

// tags: prepared_statements
func (a *answerCache) find(key string, now time.Time) *storedAnswer {
	a.mu.Lock()
	defer a.mu.Unlock()
	found := a.byKey[key]
	if found != nil && now.Sub(found.storedAt) > answerLifetime {
		a.dropLocked(key)
		return nil
	}
	return found
}

// tags: prepared_statements
func (a *answerCache) currentGeneration() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.generation
}

// store keeps an answer unless tables may have changed since generation was
// read, which must happen before the PREPARE is sent.
// tags: prepared_statements
func (a *answerCache) store(key string, answer *storedAnswer, generation uint64) {
	size := len(key) + len(answer.frames)
	if size > maxOneAnswer {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if generation != a.generation {
		return
	}
	a.dropLocked(key)
	for other := range a.byKey {
		if len(a.byKey) < maxAnswers && a.bytes+size <= maxAnswerBytes {
			break
		}
		a.dropLocked(other)
	}
	if a.byKey == nil {
		a.byKey = make(map[string]*storedAnswer)
	}
	a.byKey[key] = answer
	a.bytes += size
}

// tags: prepared_statements
func (a *answerCache) drop(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.dropLocked(key)
}

// tags: prepared_statements
func (a *answerCache) dropLocked(key string) {
	if found, ok := a.byKey[key]; ok {
		delete(a.byKey, key)
		a.bytes -= len(key) + len(found.frames)
	}
}

// forgetAll is called when tables may have changed.
// tags: prepared_statements
func (a *answerCache) forgetAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.generation++
	a.byKey, a.bytes = nil, 0
}

// newPreparedAnswer reads the frames of a successful PREPARE. It returns nil
// when they contain a warning, which belongs to the one who caused it, or
// something it does not understand.
// tags: prepared_statements
func newPreparedAnswer(frames []byte, now time.Time) *storedAnswer {
	const (
		// First packet: 0x00, statement id, columns, parameters, filler, warnings.
		columnsAt, parametersAt, firstWarningsAt, firstBytes = 5, 7, 10, 12
		// EOF packet: 0xfe, warnings, status.
		endWarningsAt, statusAt, endBytes = 1, 3, 5
	)
	if len(frames) < protocol.HeaderBytes+firstBytes {
		return nil
	}
	first := frames[protocol.HeaderBytes:]
	if first[0] != 0 || binary.LittleEndian.Uint16(first[firstWarningsAt:]) != 0 {
		return nil
	}
	answer := &storedAnswer{
		frames:     frames,
		parameters: int(binary.LittleEndian.Uint16(first[parametersAt:])),
		columns:    int(binary.LittleEndian.Uint16(first[columnsAt:])),
		storedAt:   now,
	}
	for start := 0; start < len(frames); {
		payload := start + protocol.HeaderBytes
		if payload > len(frames) {
			return nil
		}
		length := int(frames[start]) | int(frames[start+1])<<8 | int(frames[start+2])<<16
		next := payload + length
		if length == 0 || length >= protocol.MaxFramePayload || next > len(frames) {
			return nil
		}
		if start > 0 && frames[payload] == 0xfe && length == endBytes {
			if binary.LittleEndian.Uint16(frames[payload+endWarningsAt:]) != 0 {
				return nil
			}
			answer.statuses = append(answer.statuses, payload+statusAt)
		}
		start = next
	}
	return answer
}

// forClient returns the frames with the client's statement id and status.
// tags: prepared_statements
func (a *storedAnswer) forClient(id uint32, status uint16) []byte {
	frames := append([]byte(nil), a.frames...)
	binary.LittleEndian.PutUint32(frames[protocol.HeaderBytes+1:], id)
	for _, position := range a.statuses {
		binary.LittleEndian.PutUint16(frames[position:], status)
	}
	return frames
}

// answerRecorder copies what goes to the client, up to a limit.
type answerRecorder struct {
	client io.Writer
	frames []byte
	full   bool
}

// tags: prepared_statements
func (r *answerRecorder) Write(data []byte) (int, error) {
	if r.full = r.full || len(r.frames)+len(data) > maxOneAnswer; !r.full {
		r.frames = append(r.frames, data...)
	}
	return r.client.Write(data)
}

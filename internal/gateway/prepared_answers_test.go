package gateway

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// tags: testkit, prepared_statements
func preparedFrames(columns, parameters, warnings uint16, payloads ...[]byte) []byte {
	first := make([]byte, 12)
	binary.LittleEndian.PutUint32(first[1:], 77)
	binary.LittleEndian.PutUint16(first[5:], columns)
	binary.LittleEndian.PutUint16(first[7:], parameters)
	binary.LittleEndian.PutUint16(first[10:], warnings)
	var frames []byte
	for index, payload := range append([][]byte{first}, payloads...) {
		frames = append(frames, byte(len(payload)), byte(len(payload)>>8), byte(len(payload)>>16), byte(index+1))
		frames = append(frames, payload...)
	}
	return frames
}

// tags: prepared_statements
func TestPreparedAnswerFitsItsClient(t *testing.T) {
	definition := bytes.Repeat([]byte{0xfe}, 30) // starts like an EOF packet, but is longer
	frames := preparedFrames(1, 1, 0, definition, protocol.EOFPayload(2, 0), definition, protocol.EOFPayload(2, 0))
	original := bytes.Clone(frames)
	answer := newPreparedAnswer(frames, time.Now())
	if answer == nil || answer.columns != 1 || answer.parameters != 1 || len(answer.statuses) != 2 {
		t.Fatalf("answer = %+v", answer)
	}
	want := preparedFrames(1, 1, 0, definition, protocol.EOFPayload(3, 0), definition, protocol.EOFPayload(3, 0))
	binary.LittleEndian.PutUint32(want[5:], 1234)
	if got := answer.forClient(1234, 3); !bytes.Equal(got, want) {
		t.Fatalf("got  %x\nwant %x", got, want)
	}
	if !bytes.Equal(answer.frames, original) {
		t.Fatal("an answer for one client changed what is remembered")
	}
	for length := range len(frames) {
		if cut := newPreparedAnswer(frames[:length], time.Now()); cut != nil && len(cut.statuses) == 2 {
			t.Fatalf("a part of %d bytes was taken for the whole", length)
		}
	}
	for name, unusable := range map[string][]byte{
		"warning":             preparedFrames(0, 0, 1),
		"warning in the end":  preparedFrames(1, 0, 0, definition, protocol.EOFPayload(2, 1)),
		"error":               protocolFrame(protocol.ErrorPayload(1146, "42S02", "Table does not exist")),
		"empty packet inside": preparedFrames(1, 0, 0, nil),
	} {
		if newPreparedAnswer(unusable, time.Now()) != nil {
			t.Errorf("%s: remembered", name)
		}
	}
}

// tags: testkit
func protocolFrame(payload []byte) []byte {
	return append([]byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), 1}, payload...)
}

// tags: prepared_statements
func TestPreparedAnswersStayWithinTheirLimits(t *testing.T) {
	var answers preparedAnswers
	now := time.Now()
	answer := func(size int) *preparedAnswer { return &preparedAnswer{frames: make([]byte, size), storedAt: now} }
	check := func() {
		t.Helper()
		total := 0
		for key, stored := range answers.byKey {
			total += len(key) + len(stored.frames)
		}
		if total != answers.bytes || total > maxPreparedAnswerBytes || len(answers.byKey) > maxPreparedAnswers {
			t.Fatalf("%d answers with %d bytes, counted %d", len(answers.byKey), total, answers.bytes)
		}
	}
	generation := answers.currentGeneration()
	answers.store("a", answer(10), generation)
	answers.store("a", answer(20), generation)
	check()
	if found := answers.find("a", now); found == nil || len(found.frames) != 20 {
		t.Fatalf("found %+v", found)
	}
	if answers.find("a", now.Add(preparedAnswerLifetime+1)) != nil || answers.find("a", now) != nil {
		t.Fatal("an old answer was used or kept")
	}
	answers.store("big", answer(maxOnePreparedAnswer), generation)
	if len(answers.byKey) != 0 {
		t.Fatal("an answer above the limit was kept")
	}
	for index := range maxPreparedAnswers + 10 {
		answers.store(fmt.Sprint(index), answer(100), generation)
	}
	check()
	for index := range 2 * maxPreparedAnswerBytes / maxOnePreparedAnswer {
		answers.store(fmt.Sprint("large ", index), answer(maxOnePreparedAnswer-20), generation)
	}
	check()
	answers.drop("not there")
	answers.forgetAll()
	check()
	answers.store("late", answer(10), generation) // prepared before a table changed
	if answers.find("late", now) != nil {
		t.Fatal("an answer from before a table change was kept")
	}
	answers.store("new", answer(10), answers.currentGeneration())
	if answers.find("new", now) == nil {
		t.Fatal("an answer from after a table change was not kept")
	}
}

// tags: gateway_query, transactions
func TestBeginsPlainly(t *testing.T) {
	for _, query := range []string{"BEGIN", "begin", " Begin Work ; ", "START TRANSACTION", "start transaction;"} {
		if !beginsPlainly(query) {
			t.Errorf("%q is a plain BEGIN", query)
		}
	}
	for _, query := range []string{"START TRANSACTION READ ONLY", "START TRANSACTION WITH CONSISTENT SNAPSHOT", "BEGIN /* c */", "BEGIN; BEGIN", "BEGIN NOT ATOMIC SELECT 1; END", "BEGINS", ""} {
		if beginsPlainly(query) {
			t.Errorf("%q is not a plain BEGIN", query)
		}
	}
}

package event

import (
	"encoding/binary"
	"testing"
	"time"
)

func TestWireAndValidation(t *testing.T) {
	e := Event{EventID: "550e8400-e29b-41d4-a716-446655440000", UserID: "u", MovieID: "m", EventType: "VIEW_STARTED", Timestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), DeviceType: "TV", SessionID: "s"}
	wire, err := e.Wire(42)
	if err != nil {
		t.Fatal(err)
	}
	if wire[0] != 0 || binary.BigEndian.Uint32(wire[1:5]) != 42 {
		t.Fatalf("invalid Confluent envelope: %v", wire[:5])
	}
	e.ProgressSeconds = -1
	if _, err := e.Wire(42); err == nil {
		t.Fatal("negative progress accepted")
	}
}

func TestDecodeRejectsUnknownAndNonUTC(t *testing.T) {
	base := `{"event_id":"550e8400-e29b-41d4-a716-446655440000","user_id":"u","movie_id":"m","event_type":"VIEW_STARTED","timestamp":"2026-01-01T00:00:00Z","device_type":"TV","session_id":"s","progress_seconds":0}`
	if _, err := Decode([]byte(base)); err != nil {
		t.Fatal(err)
	}
	if _, err := Decode([]byte(base[:len(base)-1] + `,"unexpected":1}`)); err == nil {
		t.Fatal("unknown field accepted")
	}
	if _, err := Decode([]byte(`{"event_id":"550e8400-e29b-41d4-a716-446655440000","user_id":"u","movie_id":"m","event_type":"VIEW_STARTED","timestamp":"2026-01-01T03:00:00+03:00","device_type":"TV","session_id":"s","progress_seconds":0}`)); err == nil {
		t.Fatal("non-UTC time accepted")
	}
}

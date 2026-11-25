package event

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-8][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)

var eventTypes = []string{"VIEW_STARTED", "VIEW_FINISHED", "VIEW_PAUSED", "VIEW_RESUMED", "LIKED", "SEARCHED"}
var deviceTypes = []string{"MOBILE", "DESKTOP", "TV", "TABLET"}

// Event uses the same field order and primitive types as schema/movie_event.avsc.
type Event struct {
	EventID         string    `json:"event_id"`
	UserID          string    `json:"user_id"`
	MovieID         string    `json:"movie_id"`
	EventType       string    `json:"event_type"`
	Timestamp       time.Time `json:"timestamp"`
	DeviceType      string    `json:"device_type"`
	SessionID       string    `json:"session_id"`
	ProgressSeconds int32     `json:"progress_seconds"`
}

func indexOf(values []string, value string) int {
	for i, v := range values {
		if v == value {
			return i
		}
	}
	return -1
}

func (e Event) Validate() error {
	if !uuidPattern.MatchString(e.EventID) {
		return errors.New("event_id must be a UUID")
	}
	if strings.TrimSpace(e.UserID) == "" || strings.TrimSpace(e.MovieID) == "" || strings.TrimSpace(e.SessionID) == "" {
		return errors.New("user_id, movie_id and session_id are required")
	}
	if indexOf(eventTypes, e.EventType) < 0 {
		return errors.New("invalid event_type")
	}
	if indexOf(deviceTypes, e.DeviceType) < 0 {
		return errors.New("invalid device_type")
	}
	if e.Timestamp.IsZero() || e.Timestamp.Location() != time.UTC {
		return errors.New("timestamp must be UTC")
	}
	if e.ProgressSeconds < 0 {
		return errors.New("progress_seconds must be nonnegative")
	}
	if (e.EventType == "LIKED" || e.EventType == "SEARCHED") && e.ProgressSeconds != 0 {
		return errors.New("non-view events must have zero progress")
	}
	return nil
}

// Decode rejects unknown fields, missing fields, fractional progress and non-UTC timestamps.
func Decode(raw []byte) (Event, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return Event{}, err
	}
	allowed := map[string]bool{"event_id": true, "user_id": true, "movie_id": true, "event_type": true, "timestamp": true, "device_type": true, "session_id": true, "progress_seconds": true}
	for key := range fields {
		if !allowed[key] {
			return Event{}, fmt.Errorf("unknown field %q", key)
		}
	}
	for key := range allowed {
		if _, ok := fields[key]; !ok {
			return Event{}, fmt.Errorf("missing field %q", key)
		}
	}
	var e Event
	if err := json.Unmarshal(raw, &e); err != nil {
		return Event{}, err
	}
	var timestamp string
	if err := json.Unmarshal(fields["timestamp"], &timestamp); err != nil {
		return Event{}, errors.New("timestamp must be RFC3339 UTC text")
	}
	if !strings.HasSuffix(timestamp, "Z") {
		return Event{}, errors.New("timestamp must end in Z (UTC)")
	}
	if err := e.Validate(); err != nil {
		return Event{}, err
	}
	return e, nil
}

func Schema() ([]byte, error) { return os.ReadFile("/schema/movie_event.avsc") }

func putLong(b *bytes.Buffer, value int64) {
	u := uint64(value<<1) ^ uint64(value>>63)
	for u >= 0x80 {
		b.WriteByte(byte(u) | 0x80)
		u >>= 7
	}
	b.WriteByte(byte(u))
}

func putString(b *bytes.Buffer, value string) { putLong(b, int64(len(value))); b.WriteString(value) }

// Wire encodes Avro in Confluent's magic-byte + schema-ID envelope.
func (e Event) Wire(schemaID uint32) ([]byte, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteByte(0)
	var id [4]byte
	binary.BigEndian.PutUint32(id[:], schemaID)
	b.Write(id[:])
	putString(&b, e.EventID)
	putString(&b, e.UserID)
	putString(&b, e.MovieID)
	putLong(&b, int64(indexOf(eventTypes, e.EventType)))
	putLong(&b, e.Timestamp.UnixMilli())
	putLong(&b, int64(indexOf(deviceTypes, e.DeviceType)))
	putString(&b, e.SessionID)
	putLong(&b, int64(e.ProgressSeconds))
	return b.Bytes(), nil
}

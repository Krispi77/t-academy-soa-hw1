package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"cinema/hw5/internal/event"
	"cinema/hw5/internal/retry"
	"github.com/segmentio/kafka-go"
)

type app struct {
	writer   *kafka.Writer
	schemaID uint32
}

func randomInt(n int64) int64 {
	value, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		panic(err)
	}
	return value.Int64()
}

func uuid() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func register(ctx context.Context) (uint32, error) {
	schema, err := event.Schema()
	if err != nil {
		return 0, err
	}
	base := os.Getenv("SCHEMA_REGISTRY_URL")
	var id uint32
	err = retry.Do(ctx, 15, func() error {
		body, _ := json.Marshal(map[string]string{"schema": string(schema), "schemaType": "AVRO"})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/subjects/movie-events-value/versions", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/vnd.schemaregistry.v1+json")
		res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			data, _ := io.ReadAll(res.Body)
			return fmt.Errorf("registry: %s %s", res.Status, data)
		}
		return json.NewDecoder(res.Body).Decode(&struct {
			ID *uint32 `json:"id"`
		}{ID: &id})
	})
	if err == nil {
		res, getErr := (&http.Client{Timeout: 10 * time.Second}).Get(base + "/subjects/movie-events-value/versions/latest")
		if getErr == nil {
			defer res.Body.Close()
			var latest struct {
				Version int `json:"version"`
			}
			if json.NewDecoder(res.Body).Decode(&latest) == nil {
				log.Printf("registered schema id=%d version=%d subject=movie-events-value", id, latest.Version)
			}
		}
	}
	return id, err
}

func (a *app) publish(ctx context.Context, e event.Event) error {
	wire, err := e.Wire(a.schemaID)
	if err != nil {
		return err
	}
	err = retry.Do(ctx, 5, func() error {
		return a.writer.WriteMessages(ctx, kafka.Message{Key: []byte(e.UserID), Value: wire, Time: e.Timestamp})
	})
	if err == nil {
		log.Printf("published event_id=%s event_type=%s timestamp=%s", e.EventID, e.EventType, e.Timestamp.Format(time.RFC3339Nano))
	}
	return err
}

func (a *app) serveEvent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", 405)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	e, err := event.Decode(raw)
	if err != nil {
		http.Error(w, err.Error(), 422)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	if err := a.publish(ctx, e); err != nil {
		log.Printf("publish failed: %v", err)
		http.Error(w, "Kafka publication failed", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(201)
	json.NewEncoder(w).Encode(map[string]string{"event_id": e.EventID})
}

func (a *app) generate(ctx context.Context) {
	step, _ := time.ParseDuration(os.Getenv("GENERATOR_STEP"))
	if step <= 0 {
		step = 200 * time.Millisecond
	}
	interval, _ := time.ParseDuration(os.Getenv("GENERATOR_INTERVAL"))
	if interval <= 0 {
		interval = 3 * time.Second
	}
	for ctx.Err() == nil {
		user := fmt.Sprintf("user-%d", randomInt(60)+1)
		movie := fmt.Sprintf("movie-%d", randomInt(15)+1)
		session := uuid()
		device := []string{"MOBILE", "DESKTOP", "TV", "TABLET"}[randomInt(4)]
		sequence := []struct {
			kind     string
			progress int32
		}{{"VIEW_STARTED", 0}, {"VIEW_PAUSED", 180}, {"VIEW_RESUMED", 181}, {"VIEW_FINISHED", int32(1800 + randomInt(5400))}}
		length := len(sequence)
		if randomInt(4) == 0 {
			length = int(1 + randomInt(3))
		}
		for _, item := range sequence[:length] {
			e := event.Event{EventID: uuid(), UserID: user, MovieID: movie, SessionID: session, DeviceType: device, EventType: item.kind, Timestamp: time.Now().UTC(), ProgressSeconds: item.progress}
			if err := a.publish(ctx, e); err != nil {
				log.Printf("generator: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(step):
			}
		}
		if randomInt(3) == 0 {
			kind := "LIKED"
			if randomInt(2) == 0 {
				kind = "SEARCHED"
			}
			e := event.Event{EventID: uuid(), UserID: user, MovieID: movie, SessionID: session, DeviceType: device, EventType: kind, Timestamp: time.Now().UTC()}
			if err := a.publish(ctx, e); err != nil {
				log.Printf("generator: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		res, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://localhost:8000/health")
		if err != nil || res.StatusCode != 200 {
			os.Exit(1)
		}
		res.Body.Close()
		return
	}
	ctx := context.Background()
	id, err := register(ctx)
	if err != nil {
		log.Fatal(err)
	}
	brokers := strings.Split(os.Getenv("KAFKA_BOOTSTRAP_SERVERS"), ",")
	a := &app{schemaID: id, writer: &kafka.Writer{Addr: kafka.TCP(brokers...), Topic: "movie-events", Balancer: &kafka.Hash{}, RequiredAcks: kafka.RequireAll, Async: false, BatchSize: 1, WriteTimeout: 20 * time.Second}}
	defer a.writer.Close()
	if os.Getenv("GENERATE_EVENTS") != "false" {
		go a.generate(ctx)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/events", a.serveEvent)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"ok","schema_id":`+strconv.FormatUint(uint64(id), 10)+`}`)
	})
	log.Fatal(http.ListenAndServe(":8000", mux))
}

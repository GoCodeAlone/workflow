package webhook

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeadLetterReadCannotMutateStoredCustody(t *testing.T) {
	s := NewDeadLetterStore()
	s.Add(&Delivery{ID: "d", Status: StatusDeadLetter, Headers: map[string]string{"X-Receipt": "original"}, Payload: []byte("original")})
	read, ok := s.Get("d")
	if !ok {
		t.Fatal("missing original delivery")
	}
	read.Status = StatusDelivered
	read.Headers["X-Receipt"] = "rewritten"
	read.Payload[0] = 'X'
	again, ok := s.Get("d")
	if !ok || again.Status != StatusDeadLetter || again.Headers["X-Receipt"] != "original" || string(again.Payload) != "original" {
		t.Errorf("reader changed retained delivery: %+v", again)
	}
}

func TestDeadLetterAddListAndRemoveOwnership(t *testing.T) {
	s := NewDeadLetterStore()
	now := time.Now()
	d := &Delivery{ID: "d", Status: StatusDeadLetter, Headers: map[string]string{"X-Receipt": "original"}, Payload: []byte("original"), LastAttempt: &now, DeliveredAt: &now}
	s.Add(d)
	d.Status = StatusDelivered
	d.Headers["X-Receipt"] = "forged"
	d.Payload[0] = 'X'
	*d.LastAttempt = time.Time{}
	row := s.List()[0]
	if row.Status != StatusDeadLetter || row.Headers["X-Receipt"] != "original" || string(row.Payload) != "original" || row.LastAttempt.IsZero() || row.DeliveredAt.IsZero() {
		t.Fatalf("producer altered retained data %+v", row)
	}
	row.Status = StatusDelivered
	row.Headers["X-Receipt"] = "forged"
	row.Payload[0] = 'X'
	*row.LastAttempt = time.Time{}
	*row.DeliveredAt = time.Time{}
	removed, ok := s.Remove("d")
	if !ok || removed.Status != StatusDeadLetter || removed.Headers["X-Receipt"] != "original" || string(removed.Payload) != "original" || removed.LastAttempt.IsZero() || removed.DeliveredAt.IsZero() || s.Count() != 0 {
		t.Fatalf("list alias or failed transfer %+v", removed)
	}
}

func TestDeadLetterFailedReplayRetainsDetachedRecord(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != "original" || r.Header.Get("X-Receipt") != "original" {
			t.Errorf("replayed mutated request: %q", body)
		}
		if attempts.Add(1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	store := NewDeadLetterStore()
	rm := NewRetryManager(RetryConfig{MaxRetries: 1, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond, Timeout: time.Second}, store)
	rm.config.MaxRetries = 0
	payload := []byte("original")
	headers := map[string]string{"X-Receipt": "original"}
	first, err := rm.Send(t.Context(), srv.URL, payload, headers)
	if err == nil {
		t.Fatal("expected failed first send")
	}
	payload[0] = 'X'
	headers["X-Receipt"] = "forged"
	first.Payload[0] = 'X'
	first.Headers["X-Receipt"] = "forged"
	second, err := rm.Replay(t.Context(), first.ID)
	if err == nil || second == nil || store.Count() != 1 {
		t.Fatal("failed replay not retained")
	}
	second.Payload[0] = 'X'
	second.Headers["X-Receipt"] = "forged"
	third, err := rm.Replay(t.Context(), first.ID)
	if err != nil || third.Status != StatusDelivered || store.Count() != 0 || attempts.Load() != 3 {
		t.Fatalf("valid replay failed %+v %v", third, err)
	}
}

func TestDeadLetterConcurrentReadersAndReplayDoNotShareCustody(t *testing.T) {
	store := NewDeadLetterStore()
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	rm := NewRetryManager(RetryConfig{MaxRetries: 1, Timeout: time.Second}, store)
	store.Add(&Delivery{ID: "d", URL: srv.URL, Status: StatusDeadLetter, Payload: []byte("original"), Headers: map[string]string{"X-Receipt": "original"}})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if row, ok := store.Get("d"); ok {
				row.Payload[0] = 'X'
				row.Headers["X-Receipt"] = "forged"
				row.Status = StatusDelivered
			}
			_ = store.Stats()
		}()
	}
	wg.Wait()
	done := make(chan error, 1)
	go func() { _, err := rm.Replay(context.Background(), "d"); done <- err }()
	<-entered
	_, err := rm.Replay(t.Context(), "d")
	close(release)
	if err == nil {
		t.Fatal("concurrent replay reused in-flight record")
	}
	if err := <-done; err != nil || store.Count() != 0 {
		t.Fatalf("original replay failed err=%v", err)
	}
}

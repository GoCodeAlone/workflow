package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These are registered-route tests. The recorder is an in-process observer,
// not evidence that a disconnected client receives the response.
func TestRegisteredWebhookReplayCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		successor bool
	}{
		{name: "restore-failed-generation"},
		{name: "preserve-same-id-successor", successor: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewDeadLetterStore()
			old := replayGenerationDelivery("same", "old")
			next := replayGenerationDelivery("same", "new")
			store.Add(old)

			watchdog, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			ctx, cancel := context.WithCancel(watchdog)
			defer cancel()
			entered := make(chan struct{})
			observed := make(chan error, 1)
			done := make(chan struct{})
			var calls atomic.Int32
			var firstEnteredAt, freshEnteredAt time.Time
			rt := replayGenerationTransport(func(req *http.Request) (*http.Response, error) {
				n := calls.Add(1)
				body, err := io.ReadAll(req.Body)
				_ = req.Body.Close()
				if err != nil {
					return nil, err
				}
				marker := string(body)
				if req.Method != http.MethodPost || req.URL.Host != "webhook.invalid" ||
					req.URL.Path != "/"+marker || req.Header.Get("X-Generation") != marker ||
					req.Header.Get("Content-Type") != "application/json" {
					t.Error("synthetic request identity mismatch")
				}
				if n == 1 {
					if marker != "old" {
						t.Error("first delivery is not original generation")
					}
					firstEnteredAt = time.Now()
					close(entered)
					<-req.Context().Done()
					err := req.Context().Err()
					observed <- err
					return nil, err
				}
				wantMarker := "old"
				if tc.successor {
					wantMarker = "new"
				}
				if n != 2 || marker != wantMarker || req.Context().Err() != nil {
					t.Error("fresh transport did not use exact retained generation and live context")
				}
				freshEnteredAt = time.Now()
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
			})
			// Unlike the existing single-attempt replay-generation fixture,
			// keep one ordinary retry configured. The cancellation must stop
			// it without counting an attempt that never reached the transport.
			manager := NewRetryManager(RetryConfig{
				MaxRetries: 1, InitialBackoff: time.Hour, MaxBackoff: time.Hour,
				BackoffMultiplier: 1, Timeout: 10 * time.Second,
			}, store)
			manager.SetClient(&http.Client{Transport: rt})
			mux := http.NewServeMux()
			NewHandler(store, manager).RegisterRoutes(mux)
			request := func(c context.Context) *http.Request {
				return httptest.NewRequest(http.MethodPost, "/api/webhooks/dead-letter/same/retry", nil).WithContext(c)
			}
			first := httptest.NewRecorder()
			firstRequestAt := time.Now()
			go func() {
				defer close(done)
				mux.ServeHTTP(first, request(ctx))
			}()
			t.Cleanup(func() {
				cancel()
				// Never let a failed fixture return with its owned handler
				// alive. The enclosing test process requires a hard timeout.
				<-done
			})
			select {
			case <-entered:
			case <-watchdog.Done():
				t.Fatal("first registered replay did not enter transport")
			}
			if _, ok := store.Get(old.ID); ok || store.Count() != 0 {
				t.Fatal("first claim did not transfer exact visible row")
			}
			if tc.successor {
				store.Add(next)
			}

			// The busy request is concurrent with the first registered
			// handler, using its own independent uncanceled context.
			busy := httptest.NewRecorder()
			mux.ServeHTTP(busy, request(watchdog))
			var busyResult struct {
				Error    string    `json:"error"`
				Delivery *Delivery `json:"delivery"`
			}
			if busy.Code != http.StatusNotFound || json.Unmarshal(busy.Body.Bytes(), &busyResult) != nil ||
				busyResult.Error != "dead letter \"same\" replay in progress" || busyResult.Delivery != nil || calls.Load() != 1 {
				t.Fatal("busy registered replay did not refuse without a second delivery")
			}
			if got, ok := store.Get(old.ID); tc.successor {
				if !ok || !reflect.DeepEqual(got, next) || store.Count() != 1 {
					t.Fatal("busy request changed successor")
				}
			} else if ok || store.Count() != 0 {
				t.Fatal("busy request resurrected claimed row")
			}

			cancel()
			select {
			case err := <-observed:
				if !errors.Is(err, context.Canceled) {
					t.Fatal("outbound context did not observe explicit request cancellation")
				}
			case <-watchdog.Done():
				t.Fatal("outbound transport did not observe cancellation")
			}
			select {
			case <-done:
			case <-watchdog.Done():
				t.Fatal("registered canceled replay did not settle")
			}
			var failed struct {
				Error    string    `json:"error"`
				Delivery *Delivery `json:"delivery"`
			}
			if first.Code != http.StatusUnprocessableEntity || json.Unmarshal(first.Body.Bytes(), &failed) != nil ||
				failed.Error != context.Canceled.Error() || failed.Delivery == nil || calls.Load() != 1 {
				t.Fatal("registered cancellation did not yield one observed transport and exact failed response")
			}
			d := failed.Delivery
			if d.ID != old.ID || d.URL != old.URL || !reflect.DeepEqual(d.Payload, old.Payload) ||
				!reflect.DeepEqual(d.Headers, old.Headers) || !d.CreatedAt.Equal(old.CreatedAt) ||
				d.Status != StatusDeadLetter || d.LastError != context.Canceled.Error() ||
				d.StatusCode != 0 || d.DeliveredAt != nil || d.LastAttempt == nil {
				t.Fatal("canceled response lost original generation or exact failure")
			}
			// This is the prospective substantive RED: current deliver sets
			// Attempts before waiting for the canceled retry backoff.
			// Keep the rest of the custody/fresh replay assertions running.
			if d.Attempts != 1 {
				t.Errorf("canceled response counted unstarted retry: attempts=%d transport=%d", d.Attempts, calls.Load())
			}
			if d.LastAttempt.Before(firstRequestAt) || d.LastAttempt.After(firstEnteredAt) {
				t.Error("canceled response recorded an attempt timestamp outside actual first transport entry")
			}

			retained, ok := store.Get(old.ID)
			if !ok || store.Count() != 1 {
				t.Fatal("failed claim did not retain one replayable row")
			}
			want := old
			if tc.successor {
				want = next
				if !reflect.DeepEqual(retained, next) {
					t.Fatal("old failure overwrote independent successor")
				}
			} else {
				// Compare canonical JSON of exact retained response, so
				// the local time.Location pointer is not an oracle.
				storedBytes, err := json.Marshal(retained)
				if err != nil {
					t.Fatal("retained response encoding")
				}
				responseBytes, err := json.Marshal(d)
				if err != nil || string(storedBytes) != string(responseBytes) {
					t.Fatal("ordinary cancellation lost retained failed generation")
				}
			}

			fresh := httptest.NewRecorder()
			freshRequestAt := time.Now()
			mux.ServeHTTP(fresh, request(watchdog))
			var delivered Delivery
			if fresh.Code != http.StatusOK || json.Unmarshal(fresh.Body.Bytes(), &delivered) != nil ||
				delivered.ID != want.ID || delivered.URL != want.URL || !reflect.DeepEqual(delivered.Payload, want.Payload) ||
				!reflect.DeepEqual(delivered.Headers, want.Headers) || delivered.Status != StatusDelivered ||
				delivered.Attempts != 1 || delivered.StatusCode != http.StatusOK || delivered.DeliveredAt == nil ||
				delivered.LastError != "" || delivered.LastAttempt == nil || calls.Load() != 2 || store.Count() != 0 {
				t.Fatal("one fresh registered replay did not deliver exact retained generation")
			}
			if freshEnteredAt.IsZero() || delivered.LastAttempt.Before(freshRequestAt) || delivered.LastAttempt.After(freshEnteredAt) || delivered.DeliveredAt.Before(freshEnteredAt) {
				t.Fatal("fresh successful attempt timestamps not bound to observed transport")
			}
		})
	}
}

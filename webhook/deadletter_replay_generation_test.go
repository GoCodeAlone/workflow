package webhook

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type replayGenerationTransport func(*http.Request) (*http.Response, error)

func (f replayGenerationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func replayGenerationManager(store *DeadLetterStore, rt http.RoundTripper) *RetryManager {
	rm := NewRetryManager(RetryConfig{MaxRetries: 1, Timeout: 5 * time.Second}, store)
	rm.config.MaxRetries = 0 // one synthetic transport invocation per replay
	rm.SetClient(&http.Client{Transport: rt})
	return rm
}

func replayGenerationDelivery(id, marker string) *Delivery {
	stamp := time.Unix(123, 0).UTC()
	return &Delivery{ID: id, URL: "https://webhook.invalid/" + marker, Status: StatusDeadLetter,
		Payload: []byte(marker), Headers: map[string]string{"X-Generation": marker},
		Attempts: 7, MaxRetries: 4, LastError: "retained " + marker, StatusCode: 503,
		CreatedAt: stamp, LastAttempt: &stamp}
}

func TestDeadLetterReplaySameIDGeneration(t *testing.T) {
	for _, tc := range []struct {
		name          string
		oldStatus     int
		secondReplay  bool
		removeNew     bool
		purgeNew      bool
		noReplacement bool
	}{
		{name: "blocked-second-replay", oldStatus: 503, secondReplay: true},
		{name: "old-failure-preserves-replacement", oldStatus: 503},
		{name: "old-success-preserves-replacement", oldStatus: 200},
		{name: "removed-replacement-not-resurrected", oldStatus: 503, removeNew: true},
		{name: "purged-replacement-not-resurrected", oldStatus: 503, purgeNew: true},
		{name: "ordinary-failure-without-replacement", oldStatus: 503, noReplacement: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			store := NewDeadLetterStore()
			old := replayGenerationDelivery("same", "old")
			replacement := replayGenerationDelivery("same", "new")
			other := replayGenerationDelivery("other", "other")
			store.Add(old)
			entered := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			var oldCalls, newCalls, otherCalls atomic.Int32
			rt := replayGenerationTransport(func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				_ = req.Body.Close()
				if err != nil {
					return nil, err
				}
				marker := string(body)
				if req.URL.Host != "webhook.invalid" || req.URL.Path != "/"+marker || req.Header.Get("X-Generation") != marker {
					t.Errorf("transport identity mismatch: %q", marker)
				}
				code := 200
				switch marker {
				case "old":
					if oldCalls.Add(1) != 1 {
						t.Error("old attempt sent more than once")
					} else {
						close(entered)
					}
					select {
					case <-release:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
					code = tc.oldStatus
				case "new":
					newCalls.Add(1)
				case "other":
					otherCalls.Add(1)
				default:
					t.Errorf("unexpected synthetic payload: %q", marker)
				}
				return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
			})
			first := replayGenerationManager(store, rt)
			second := replayGenerationManager(store, rt) // same store, independent manager
			type result struct {
				d   *Delivery
				err error
			}
			done := make(chan result, 1)
			go func() { d, err := first.Replay(ctx, "same"); done <- result{d, err} }()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("first actual transport never entered")
			}
			if _, ok := store.Get("same"); ok || store.Count() != 0 {
				t.Error("claim no longer has existing detached Remove visibility semantics")
			}
			// Unrelated IDs still progress while the first transport is blocked.
			store.Add(other)
			if d, err := second.Replay(ctx, other.ID); err != nil || d == nil || d.Status != StatusDelivered || otherCalls.Load() != 1 {
				t.Errorf("unrelated replay did not progress: %v", err)
			}
			if !tc.noReplacement {
				store.Add(replacement)
				got, ok := store.Get("same")
				if !ok || !reflect.DeepEqual(got, replacement) || store.Count() != 1 {
					t.Error("replacement was not independently visible")
				}
				if tc.secondReplay {
					d, err := second.Replay(ctx, "same")
					if err == nil || d != nil || newCalls.Load() != 0 {
						t.Errorf("same-ID successor reached transport before first claim settled: calls=%d delivered=%t err=%v", newCalls.Load(), d != nil, err)
					}
					if got, ok := store.Get("same"); !ok || !reflect.DeepEqual(got, replacement) {
						t.Error("busy replay removed or changed replacement")
					}
				}
				if tc.removeNew {
					if d, ok := store.Remove("same"); !ok || !reflect.DeepEqual(d, replacement) {
						t.Error("public Remove did not independently transfer replacement")
					}
				}
				if tc.purgeNew && store.Purge() != 1 {
					t.Error("public Purge did not remove visible replacement")
				}
			}
			unblock()
			var settled result
			select {
			case settled = <-done:
			case <-ctx.Done():
				t.Fatal("old replay did not settle")
			}
			if settled.d == nil || string(settled.d.Payload) != "old" || settled.d.Attempts != 1 || settled.d.StatusCode != tc.oldStatus || oldCalls.Load() != 1 {
				t.Fatalf("old exact transport result changed: %+v", settled)
			}
			if tc.oldStatus == 503 && (settled.err == nil || settled.d.Status != StatusDeadLetter) {
				t.Fatal("old failure outcome was lost")
			}
			if tc.oldStatus == 200 && (settled.err != nil || settled.d.Status != StatusDelivered) {
				t.Fatal("old success outcome was lost")
			}
			got, ok := store.Get("same")
			switch {
			case tc.removeNew || tc.purgeNew:
				if ok || store.Count() != 0 {
					t.Error("old failure resurrected removed/purged successor custody")
				}
			case tc.noReplacement:
				if !ok || !reflect.DeepEqual(got, settled.d) {
					t.Error("ordinary failed replay was not retained")
				}
			default:
				if !ok || !reflect.DeepEqual(got, replacement) {
					t.Error("old settlement removed or overwrote independent successor")
				} else {
					d, err := second.Replay(ctx, "same")
					if err != nil || d == nil || d.Status != StatusDelivered || string(d.Payload) != "new" || newCalls.Load() != 1 || store.Count() != 0 {
						t.Errorf("successor not replayable after old claim settled: %v", err)
					}
				}
			}
		})
	}
}

func TestDeadLetterReplayRejectsNonDeadLetterStatus(t *testing.T) {
	for _, status := range []DeliveryStatus{StatusPending, StatusDelivered, StatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			store := NewDeadLetterStore()
			row := replayGenerationDelivery("row", "not-dead")
			row.Status = status
			store.Add(row)
			var calls atomic.Int32
			rm := replayGenerationManager(store, replayGenerationTransport(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
			}))
			d, err := rm.Replay(t.Context(), row.ID)
			got, ok := store.Get(row.ID)
			if err == nil || d != nil || calls.Load() != 0 || !ok || !reflect.DeepEqual(got, row) {
				t.Errorf("non-dead-letter status admitted or changed: calls=%d err=%v retained=%t", calls.Load(), err, ok)
			}
		})
	}
}

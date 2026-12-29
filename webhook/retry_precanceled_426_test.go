package webhook

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
)

// An already canceled operation never begins doSend. Replaying a retained
// failed generation resets its attempt accounting, rather than retaining a
// historical timestamp when the new replay has made zero attempts.
func TestRetryManagerPreCanceledAttemptAccounting426(t *testing.T) {
	for _, name := range []string{"send", "replay"} {
		t.Run(name, func(t *testing.T) {
			store := NewDeadLetterStore()
			old := replayGenerationDelivery("same", "old")
			var calls atomic.Int32
			manager := NewRetryManager(RetryConfig{MaxRetries: 1}, store)
			manager.SetClient(&http.Client{Transport: replayGenerationTransport(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("unexpected synthetic transport")
			})})
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			var delivery *Delivery
			var err error
			if name == "replay" {
				store.Add(old)
				delivery, err = manager.Replay(ctx, old.ID)
			} else {
				delivery, err = manager.Send(ctx, old.URL, old.Payload, old.Headers)
			}
			if !errors.Is(err, context.Canceled) || delivery == nil {
				t.Fatal("pre-canceled operation did not return its failed delivery")
			}
			if calls.Load() != 0 || delivery.Attempts != 0 || delivery.LastAttempt != nil ||
				delivery.Status != StatusDeadLetter || delivery.StatusCode != 0 ||
				delivery.LastError != context.Canceled.Error() || delivery.DeliveredAt != nil {
				t.Fatal("pre-canceled operation recorded an uninitiated attempt")
			}
			if delivery.ID == "" || delivery.URL != old.URL ||
				!reflect.DeepEqual(delivery.Payload, old.Payload) || !reflect.DeepEqual(delivery.Headers, old.Headers) {
				t.Fatal("pre-canceled operation lost exact delivery identity")
			}
			if name == "replay" && (delivery.ID != old.ID || delivery.MaxRetries != old.MaxRetries ||
				!delivery.CreatedAt.Equal(old.CreatedAt) || old.Attempts != 7 || old.LastAttempt == nil ||
				!old.LastAttempt.Equal(old.CreatedAt)) {
				t.Fatal("pre-canceled replay changed original generation identity or ownership")
			}
			retained, ok := store.Get(delivery.ID)
			if !ok || store.Count() != 1 || !reflect.DeepEqual(retained, delivery) {
				t.Fatal("pre-canceled operation did not retain the exact current failed generation")
			}
		})
	}
}

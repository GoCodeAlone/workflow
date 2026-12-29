package workflow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHTTPTriggerCanceledBeforeWrite(t *testing.T) {
	for _, adapter := range []string{"Go", "YAML"} {
		t.Run(adapter, func(t *testing.T) {
			var calls []string
			var events commitmentEvents
			router := commitmentRouter(t, adapter, commitmentCase{}, &calls, &events)
			attempts := &commitmentWriter{}
			router.AddGlobalMiddleware(attempts)
			rec := httptest.NewRecorder()
			ctx, cancel := context.WithCancel(t.Context())
			cancel() // The first pipeline checkpoint observes cancellation.
			router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/commit", nil))

			assert.Empty(t, calls)
			assert.Equal(t, []string{"pipeline:commit/execute", "failed"}, events.trace)
			assert.ErrorIs(t, events.failure, context.Canceled)
			assert.Empty(t, attempts.statuses)
			assert.Zero(t, attempts.writes)
			assert.Empty(t, rec.Header())
			assert.Zero(t, rec.Body.Len())
		})
	}
}

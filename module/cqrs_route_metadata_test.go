package module

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCQRSRouteMetadata(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		for _, tracking := range []string{"direct", "nil-store", "store"} {
			t.Run(method+"/"+tracking, func(t *testing.T) {
				testCQRSRouteMetadata(t, method, tracking)
			})
		}
	}
}

func testCQRSRouteMetadata(t *testing.T, method, tracking string) {
	var handler interface {
		http.Handler
		SetRoutePipeline(string, interfaces.PipelineRunner)
		SetExecutionTracker(ExecutionTrackerProvider)
	}
	if method == http.MethodPost {
		handler = NewCommandHandler("commands")
	} else {
		handler = NewQueryHandler("queries")
	}
	tracker := &ExecutionTracker{WorkflowID: "cqrs"}
	if tracking == "store" {
		tracker.Store = setupTestStoreWithWorkflow(t, tracker.WorkflowID)
	}
	if tracking != "direct" {
		handler.SetExecutionTracker(tracker)
	}

	const route = "/items/{id}"
	type requestKey struct{}
	type call struct {
		req, wantReq *http.Request
		dst, wantDst *httptest.ResponseRecorder
	}
	newCall := func(path string) *call {
		c := &call{dst: httptest.NewRecorder()}
		ctx := context.WithValue(t.Context(), requestKey{}, c)
		c.req = httptest.NewRequestWithContext(ctx, method, path+"?item="+path, strings.NewReader(`{"item":"`+path+`"}`))
		c.wantReq, c.wantDst = c.req, c.dst
		return c
	}
	step := &stubPipelineStep{name: "reply", exec: func(ctx context.Context, pc *PipelineContext) (*StepResult, error) {
		c, ok := ctx.Value(requestKey{}).(*call)
		if !ok {
			return nil, fmt.Errorf("lost CQRS request context")
		}
		path := c.req.URL.Path
		if pc.Metadata["_http_request"] != c.wantReq || pc.Metadata["_http_response_writer"] != c.wantDst {
			return nil, fmt.Errorf("wrong CQRS request or writer for %s", path)
		}
		if _, leaked := pc.Metadata["sentinel"]; leaked || pc.Metadata["_route_pattern"] != route {
			return nil, fmt.Errorf("wrong CQRS route metadata for %s", path)
		}
		if method == http.MethodPost {
			body, err := io.ReadAll(c.req.Body)
			parsed, _ := pc.TriggerData["body"].(map[string]any)
			if err != nil || string(body) != `{"item":"`+path+`"}` || parsed["item"] != path {
				return nil, fmt.Errorf("wrong command body for %s", path)
			}
		} else if query, _ := pc.TriggerData["query"].(url.Values); query.Get("item") != path {
			return nil, fmt.Errorf("wrong query for %s", path)
		}
		pc.Metadata["_response_handled"] = true
		_, err := io.WriteString(pc.Metadata["_http_response_writer"].(http.ResponseWriter), path)
		return &StepResult{Stop: true}, err
	}}
	p := &Pipeline{Name: "items", RoutePattern: route, Steps: []PipelineStep{step}, Metadata: map[string]any{"sentinel": true}}
	mux := http.NewServeMux()
	mux.Handle(method+" "+route, handler)
	handler.SetRoutePipeline(method+" "+route, p)
	a, b := newCall("/items/a"), newCall("/items/b")
	if tracker.Store != nil {
		serveOverlappingCQRS(t, tracker.Store, func() { mux.ServeHTTP(a.dst, a.req) }, func() { mux.ServeHTTP(b.dst, b.req) })
		var completed int
		err := tracker.Store.DB().QueryRow("SELECT COUNT(DISTINCT id) FROM workflow_executions WHERE workflow_id = ? AND status = 'completed'", tracker.WorkflowID).Scan(&completed)
		require.NoError(t, err)
		assert.Equal(t, 2, completed)
	} else {
		mux.ServeHTTP(a.dst, a.req)
		mux.ServeHTTP(b.dst, b.req)
	}
	for _, c := range []*call{a, b} {
		assert.Equal(t, http.StatusOK, c.dst.Code)
		assert.Equal(t, c.req.URL.Path, c.dst.Body.String())
	}

	// Last-segment lookup must still honor HTTP objects supplied by the enclosing context.
	mux.Handle(method+" /legacy/view", handler)
	handler.SetRoutePipeline("view", p)
	c := newCall("/legacy/view")
	c.wantReq, c.wantDst = httptest.NewRequest(method, "/override", nil), httptest.NewRecorder()
	ctx := context.WithValue(c.req.Context(), HTTPRequestContextKey, c.wantReq)
	c.req = c.req.WithContext(context.WithValue(ctx, HTTPResponseWriterContextKey, c.wantDst))
	mux.ServeHTTP(c.dst, c.req)
	assert.Empty(t, c.dst.Body.String())
	assert.Equal(t, "/legacy/view", c.wantDst.Body.String())
	if len(p.Metadata) != 1 || p.Metadata["sentinel"] != true {
		t.Error("registered CQRS metadata changed")
	}
}

// Hold the test store's only connection so each request reaches InsertExecution
// after binding HTTP metadata and before the real tracker copies the pipeline.
func serveOverlappingCQRS(t *testing.T, store *V1Store, calls ...func()) {
	t.Helper()
	db := store.DB()
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	done := make(chan struct{}, len(calls))
	started := 0
	for _, serve := range calls {
		before := db.Stats().WaitCount
		started++
		go func() {
			serve()
			done <- struct{}{}
		}()
		if !assert.Eventually(t, func() bool { return db.Stats().WaitCount > before }, 5*time.Second, time.Millisecond, "tracker did not wait for store") {
			break
		}
	}
	require.NoError(t, conn.Close())
	for range started {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("CQRS request did not finish")
		}
	}
}

package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/handlers"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/GoCodeAlone/workflow/module"
	httpplugin "github.com/GoCodeAlone/workflow/plugins/http"
	"github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Observe attempts inside StandardHTTPRouter. Its own tracked writer suppresses
// duplicate WriteHeader calls before they can reach the outer recorder.
type commitmentWriter struct {
	http.ResponseWriter
	statuses   []int
	writes     int
	afterWrite func()
	short      bool
}

func (w *commitmentWriter) Process(next http.Handler) http.Handler {
	return http.HandlerFunc(func(dst http.ResponseWriter, r *http.Request) {
		w.ResponseWriter = dst
		next.ServeHTTP(w, r)
	})
}

func (w *commitmentWriter) WriteHeader(code int) {
	w.statuses = append(w.statuses, code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *commitmentWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 1 && w.short && len(p) > 4 {
		n, err := w.ResponseWriter.Write(p[:4])
		if err != nil {
			return n, err
		}
		return n, io.ErrShortWrite
	}
	n, err := w.ResponseWriter.Write(p)
	if w.writes == 1 && err == nil && w.afterWrite != nil {
		w.afterWrite() // Synchronous barrier after acceptance, before the step returns.
	}
	return n, err
}

type commitmentEvents struct {
	trace   []string
	failure error
}

func (e *commitmentEvents) EmitWorkflowStarted(_ context.Context, workflow, action string, _ map[string]any) {
	e.trace = append(e.trace, workflow+"/"+action)
}
func (e *commitmentEvents) EmitWorkflowFailed(_ context.Context, _, _ string, _ time.Duration, err error) {
	e.trace = append(e.trace, "failed")
	e.failure = err
}
func (e *commitmentEvents) EmitWorkflowCompleted(_ context.Context, _, _ string, _ time.Duration, _ map[string]any) {
	e.trace = append(e.trace, "completed")
}

type commitmentCase struct {
	name                                              string
	write, cancel, respond, final, short, unencodable bool
	stepErr, wantErr                                  error
	status                                            int
	body                                              string

	// Only the separate implicit-completion contract opts in.
	checkContextOnExhaustion bool
}

type commitmentProbe struct {
	name  string
	tc    commitmentCase
	calls *[]string
}

func (p *commitmentProbe) Name() string { return p.name }
func (p *commitmentProbe) Execute(_ context.Context, pc *module.PipelineContext) (*module.StepResult, error) {
	*p.calls = append(*p.calls, p.name)
	if p.name == "tail" {
		return &module.StepResult{}, nil
	}
	if p.tc.write {
		w := pc.Metadata["_http_response_writer"].(http.ResponseWriter)
		w.Header().Set("X-Result", "original")
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusCreated)
		if _, err := io.WriteString(w, "sent"); err != nil {
			return nil, err
		}
	}
	if p.tc.stepErr != nil {
		return nil, p.tc.stepErr
	}
	answer := map[string]any{"ok": true}
	if p.tc.unencodable {
		answer["ok"] = make(chan struct{})
	}
	return &module.StepResult{Output: map[string]any{"answer": answer}}, nil
}

func commitmentRouter(t *testing.T, adapter string, tc commitmentCase, calls *[]string, events *commitmentEvents) *module.StandardHTTPRouter {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := modular.NewStdApplication(modular.NewStdConfigProvider(nil), logger)
	engine := NewStdEngine(app, logger)
	require.NoError(t, engine.LoadPlugin(httpplugin.New()))
	probe := func(name string) *commitmentProbe { return &commitmentProbe{name, tc, calls} }

	switch adapter {
	case "Go":
		steps := []module.PipelineStep{probe("begin")}
		if tc.respond {
			response, err := module.NewJSONResponseStepFactory()("respond", map[string]any{
				"status": 201, "body_from": "answer", "headers": map[string]any{"X-Result": "original"},
			}, app)
			require.NoError(t, err)
			steps = append(steps, response)
		}
		if !tc.final {
			steps = append(steps, probe("tail"))
		}
		handler := handlers.NewPipelineWorkflowHandler()
		handler.AddPipeline("commit", &module.Pipeline{Name: "commit", Steps: steps, OnError: module.ErrorStrategyStop, Logger: logger, CheckContextOnExhaustion: tc.checkContextOnExhaustion})
		engine.RegisterWorkflowHandler(handler)
		require.NoError(t, engine.BuildFromConfig(&config.WorkflowConfig{
			Modules: []config.ModuleConfig{{Name: "router", Type: "http.router"}},
			Triggers: map[string]any{"http": map[string]any{"routes": []any{map[string]any{
				"method": "POST", "path": "/commit", "workflow": "pipeline:commit", "action": "execute",
			}}}},
		}))
	case "YAML":
		require.NoError(t, engine.LoadPlugin(pipelinesteps.New()))
		engine.AddStepType("step.commit_probe", func(name string, _ map[string]any, _ modular.Application) (module.PipelineStep, error) {
			return probe(name), nil
		})
		doc := `
modules:
  - {name: router, type: http.router}
pipelines:
  commit:
    trigger: {type: http, config: {method: POST, path: /commit}}
`
		if tc.checkContextOnExhaustion {
			doc += "    check_context_on_exhaustion: true\n"
		}
		doc += `    steps:
      - {name: begin, type: step.commit_probe}
`
		if tc.respond {
			doc += `      - name: respond
        type: step.json_response
        config: {status: 201, body_from: answer, headers: {X-Result: original}}
`
		}
		if !tc.final {
			doc += "      - {name: tail, type: step.commit_probe}\n"
		}
		cfg, err := config.LoadFromString(doc)
		require.NoError(t, err)
		require.NoError(t, engine.BuildFromConfig(cfg))
	default:
		t.Fatal("unknown adapter", adapter)
	}
	engine.eventEmitter = events
	require.NoError(t, engine.Start(t.Context()))
	t.Cleanup(func() { assert.NoError(t, engine.Stop(context.Background())) })
	var router *module.StandardHTTPRouter
	require.NoError(t, app.GetService("router", &router))
	require.True(t, router.HasRoute("POST", "/commit"))
	return router
}

func TestHTTPTriggerResponseCommitment(t *testing.T) {
	runtimeErr := errors.New("ordinary failure")
	invalid := interfaces.NewValidationError("invalid input", http.StatusUnprocessableEntity)
	const success = "{\"ok\":true}\n"
	for _, tc := range []commitmentCase{
		{name: "error_before", stepErr: runtimeErr, wantErr: runtimeErr, status: 500},
		{name: "validation_before", stepErr: invalid, wantErr: invalid, status: 422},
		{name: "error_after", write: true, stepErr: runtimeErr, wantErr: runtimeErr, status: 201, body: "sent"},
		{name: "validation_after", write: true, stepErr: invalid, wantErr: invalid, status: 201, body: "sent"},
		{name: "cancel_before_next", write: true, cancel: true, wantErr: context.Canceled, status: 201, body: "sent"},
		{name: "partial_write", respond: true, short: true, wantErr: io.ErrShortWrite, status: 201, body: success[:4]},
		{name: "encode_after_header", respond: true, unencodable: true, status: 201},
		{name: "stop", respond: true, status: 201, body: success},
		// The existing executor honors a successful final Stop even if the
		// request was canceled during Write. No next-step checkpoint runs.
		{name: "cancel_final_stop", respond: true, final: true, cancel: true, status: 201, body: success},
		{name: "unwritten", status: 202, body: `{"status": "workflow triggered"}`},
	} {
		for _, adapter := range []string{"Go", "YAML"} {
			t.Run(adapter+"/"+tc.name, func(t *testing.T) {
				var calls []string
				var events commitmentEvents
				router := commitmentRouter(t, adapter, tc, &calls, &events)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				attempts := &commitmentWriter{short: tc.short}
				if tc.cancel {
					attempts.afterWrite = cancel
				}
				router.AddGlobalMiddleware(attempts)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/commit", nil))
				resp := rec.Result()
				defer func() { assert.NoError(t, resp.Body.Close()) }()

				wantCalls := []string{"begin"}
				if tc.name == "unwritten" {
					wantCalls = append(wantCalls, "tail")
				}
				assert.Equal(t, wantCalls, calls)
				assert.Equal(t, tc.cancel, errors.Is(ctx.Err(), context.Canceled))
				terminal := "completed"
				if tc.wantErr != nil || tc.unencodable {
					terminal = "failed"
				}
				assert.Equal(t, []string{"pipeline:commit/execute", terminal}, events.trace)
				if tc.unencodable {
					var unsupported *json.UnsupportedTypeError
					assert.ErrorAs(t, events.failure, &unsupported)
				} else {
					assert.ErrorIs(t, events.failure, tc.wantErr)
				}

				assert.Equal(t, tc.status, resp.StatusCode)
				assert.Equal(t, []int{tc.status}, attempts.statuses)
				assert.Equal(t, resp.Header, rec.Header(), "headers changed after commitment")
				wantWrites := 1
				if tc.unencodable {
					wantWrites = 0
				}
				assert.Equal(t, wantWrites, attempts.writes)
				contentType := "application/json"
				if tc.write {
					contentType = "text/plain"
				} else if tc.status == 500 {
					contentType = "text/plain; charset=utf-8"
				}
				assert.Equal(t, contentType, resp.Header.Get("Content-Type"))
				if tc.status == 201 {
					assert.Equal(t, "original", resp.Header.Get("X-Result"))
				}
				if tc.status >= 400 {
					assert.Contains(t, rec.Body.String(), tc.wantErr.Error())
					if tc.status == 422 {
						assert.True(t, json.Valid(rec.Body.Bytes()))
					}
				} else {
					assert.Equal(t, tc.body, rec.Body.String())
				}
			})
		}
	}
}

// Regression for the opt-in implicit-exhaustion policy through the registered
// HTTP route. The ordinary custom probe commits a response and returns a
// successful non-Stop StepResult. Cancellation is synchronous after the real
// writer accepts the body; it is not evidence of network delivery or rollback.
func TestHTTPTriggerCommittedImplicitExhaustion1304(t *testing.T) {
	for _, adapter := range []string{"Go", "YAML"} {
		for _, mode := range []string{"legacy-default", "opt-in"} {
			t.Run(adapter+"/"+mode, func(t *testing.T) {
				optIn := mode == "opt-in"
				tc := commitmentCase{
					name: "cancel_final_ordinary", write: true, cancel: true, final: true,
					status: http.StatusCreated, body: "sent", checkContextOnExhaustion: optIn,
				}
				var calls []string
				var events commitmentEvents
				router := commitmentRouter(t, adapter, tc, &calls, &events)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				attempts := &commitmentWriter{}
				cancelCalls := 0
				attempts.afterWrite = func() {
					cancelCalls++
					require.NoError(t, ctx.Err())
					cancel()
					require.ErrorIs(t, ctx.Err(), context.Canceled)
				}
				router.AddGlobalMiddleware(attempts)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/commit", nil))
				resp := rec.Result()
				defer func() { require.NoError(t, resp.Body.Close()) }()

				require.Equal(t, 1, cancelCalls)
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.Equal(t, []string{"begin"}, calls)
				if optIn {
					require.Equal(t, []string{"pipeline:commit/execute", "failed"}, events.trace)
					require.ErrorIs(t, events.failure, context.Canceled)
				} else {
					require.Equal(t, []string{"pipeline:commit/execute", "completed"}, events.trace)
					require.NoError(t, events.failure)
				}
				require.Equal(t, http.StatusCreated, resp.StatusCode)
				require.Equal(t, []int{http.StatusCreated}, attempts.statuses)
				require.Equal(t, 1, attempts.writes)
				require.Equal(t, resp.Header, rec.Header(), "headers changed after commitment")
				require.Equal(t, "original", resp.Header.Get("X-Result"))
				require.Equal(t, "text/plain", resp.Header.Get("Content-Type"))
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, "sent", string(body))
			})
		}
	}
}

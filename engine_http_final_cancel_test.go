package workflow

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/handlers"
	"github.com/GoCodeAlone/workflow/module"
	httpplugin "github.com/GoCodeAlone/workflow/plugins/http"
	"github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type finalCancelStep struct {
	cancel      context.CancelFunc
	stop        bool
	calls       int
	afterCancel error
}

func (*finalCancelStep) Name() string { return "final" }

func (s *finalCancelStep) Execute(ctx context.Context, _ *module.PipelineContext) (*module.StepResult, error) {
	s.calls++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.cancel()
	s.afterCancel = ctx.Err()
	return &module.StepResult{Stop: s.stop, Output: map[string]any{"stop": s.stop}}, nil
}

// No further step checkpoint runs. The final successful result must reach
// the engine, but the canceled request must receive no automatic 202.
func TestHTTPTriggerCanceledDuringUnwrittenFinalStep(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop bool
	}{{"ordinary", false}, {"stop", true}} {
		for _, adapter := range []string{"Go", "YAML"} {
			t.Run(adapter+"/"+tc.name, func(t *testing.T) {
				holder := &module.PipelineContextHolder{}
				ctx, cancel := context.WithCancel(context.WithValue(t.Context(), module.PipelineContextKey, holder))
				defer cancel()
				step := &finalCancelStep{cancel: cancel, stop: tc.stop}
				var events commitmentEvents
				router := finalCancelRouter(t, adapter, step, &events)
				attempts := &commitmentWriter{}
				router.AddGlobalMiddleware(attempts)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/commit", nil))

				assert.Equal(t, 1, step.calls)
				assert.ErrorIs(t, step.afterCancel, context.Canceled)
				assert.ErrorIs(t, ctx.Err(), context.Canceled)
				assert.Equal(t, []string{"pipeline:commit/execute", "completed"}, events.trace)
				assert.NoError(t, events.failure)
				pc := holder.Get()
				require.NotNil(t, pc)
				assert.NotEmpty(t, pc.Metadata["completed_at"])
				assert.Equal(t, map[string]any{"stop": tc.stop}, pc.StepOutputs["final"])
				require.NotNil(t, attempts.ResponseWriter)
				assert.Empty(t, attempts.statuses)
				assert.Zero(t, attempts.writes)
				assert.Empty(t, rec.Header())
				assert.Zero(t, rec.Body.Len())
			})
		}
	}
}

func finalCancelRouter(t *testing.T, adapter string, step *finalCancelStep, events *commitmentEvents) *module.StandardHTTPRouter {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := modular.NewStdApplication(modular.NewStdConfigProvider(nil), logger)
	engine := NewStdEngine(app, logger)
	require.NoError(t, engine.LoadPlugin(httpplugin.New()))
	switch adapter {
	case "Go":
		handler := handlers.NewPipelineWorkflowHandler()
		handler.AddPipeline("commit", &module.Pipeline{Name: "commit", Steps: []module.PipelineStep{step}, Logger: logger})
		engine.RegisterWorkflowHandler(handler)
		require.NoError(t, engine.BuildFromConfig(&config.WorkflowConfig{
			Modules: []config.ModuleConfig{{Name: "router", Type: "http.router"}},
			Triggers: map[string]any{"http": map[string]any{"routes": []any{map[string]any{
				"method": "POST", "path": "/commit", "workflow": "pipeline:commit", "action": "execute",
			}}}},
		}))
	case "YAML":
		require.NoError(t, engine.LoadPlugin(pipelinesteps.New()))
		engine.AddStepType("step.final_cancel", func(string, map[string]any, modular.Application) (module.PipelineStep, error) {
			return step, nil
		})
		cfg, err := config.LoadFromString(`
modules:
  - {name: router, type: http.router}
pipelines:
  commit:
    trigger: {type: http, config: {method: POST, path: /commit}}
    steps:
      - {name: final, type: step.final_cancel}
`)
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

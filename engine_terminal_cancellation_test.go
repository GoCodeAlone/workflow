package workflow

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
	"github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

type terminalProbe struct {
	name string
	run  func(context.Context) (*module.StepResult, error)
}

func (p terminalProbe) Name() string { return p.name }

func (p terminalProbe) Execute(ctx context.Context, _ *module.PipelineContext) (*module.StepResult, error) {
	return p.run(ctx)
}

type terminalEvents struct {
	id     string
	events []string
	onStep func()
}

func (r *terminalEvents) RecordEvent(_ context.Context, id, kind string, data map[string]any) error {
	if len(r.events) == 0 {
		r.id = id
	}
	if id != r.id || id == "" {
		kind = "unexpected execution ID"
	}
	if name, ok := data["step_name"].(string); ok {
		kind += ":" + name
	}
	r.events = append(r.events, kind)
	if kind == "step.started:final" && r.onStep != nil {
		r.onStep()
	}
	return nil
}

// Cancel after the real JSON response step writes the body, before it returns Stop.
type terminalResponse struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w *terminalResponse) Write(b []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(b)
	w.cancel()
	return n, err
}

// Characterize current completion boundaries. A canceled caller can still
// observe an effect. Neither the returned error nor the tracker authorizes retry.
func TestPipelineTerminalCancellationCharacterization(t *testing.T) {
	const (
		completed = "execution.started step.started:final step.completed:final execution.completed"
		failed    = "execution.started step.started:final step.failed:final execution.failed"
	)
	refused := errors.New("synthetic refusal")
	for _, entry := range []string{"go-tracked", "yaml"} {
		for _, tc := range []struct {
			name    string
			wantErr error
			events  string
			effects int
			output  map[string]any
		}{
			{"live", nil, completed, 1, map[string]any{"value": "ok"}},
			{"success", nil, completed, 1, map[string]any{"value": "ok"}},
			{"stop", nil, completed, 1, map[string]any{"value": "ok"}},
			{"nil-result", nil, completed, 1, map[string]any{}},
			{"guard", nil, "execution.started step.started:final step.skipped:final execution.completed", 0, nil},
			{"skip-error", nil, "execution.started step.started:final step.failed:final step.skipped:final execution.completed", 1,
				map[string]any{"_error": context.Canceled.Error(), "_skipped": true}},
			{"context-error", context.Canceled, failed, 1, nil},
			{"step-error", refused, failed, 1, nil},
			{"before-start", context.Canceled, "execution.started execution.failed", 0, nil},
			{"empty", nil, "execution.started execution.completed", 0, nil},
			{"next", context.Canceled, "execution.started step.started:final step.completed:final execution.failed", 1, map[string]any{"value": "ok"}},
			{"written", nil, completed, 0, map[string]any{"status": http.StatusCreated}},
		} {
			t.Run(entry+"/"+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				writer := &terminalResponse{httptest.NewRecorder(), cancel}
				ctx = context.WithValue(ctx, module.HTTPResponseWriterContextKey, writer)
				record := &terminalEvents{}
				var effects []string // independent of step output and pipeline metadata
				factory := func(name string, _ map[string]any, _ modular.Application) (module.PipelineStep, error) {
					return terminalProbe{name, func(stepCtx context.Context) (*module.StepResult, error) {
						require.NoError(t, stepCtx.Err())
						effects = append(effects, name)
						if tc.name != "live" {
							cancel()
							require.ErrorIs(t, stepCtx.Err(), context.Canceled)
						}
						switch tc.name {
						case "nil-result":
							return nil, nil
						case "context-error", "skip-error":
							return nil, stepCtx.Err()
						case "step-error":
							return nil, refused
						}
						return &module.StepResult{Output: map[string]any{"value": "ok"}, Stop: tc.name == "stop"}, nil
					}}, nil
				}
				const probe = "step.terminal_probe"
				spec := config.PipelineConfig{OnError: "stop", Steps: []config.PipelineStepConfig{{Name: "final", Type: probe}}}
				switch tc.name {
				case "empty":
					spec.Steps = nil
					cancel()
				case "before-start":
					cancel()
				case "guard":
					spec.Steps[0].SkipIf = "true"
					record.onStep = cancel // after admission, before the real guard runs
				case "skip-error":
					spec.OnError = "skip"
				case "written":
					spec.Steps[0].Type = "step.json_response"
					spec.Steps[0].Config = map[string]any{"status": http.StatusCreated, "body": map[string]any{"saved": true}}
				}
				if tc.name == "stop" || tc.name == "next" || tc.name == "written" {
					spec.Steps = append(spec.Steps, config.PipelineStepConfig{Name: "unreachable", Type: probe})
				}

				pc, err := runTerminalPipeline(t, ctx, entry, spec, factory, record)
				if tc.wantErr == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, tc.wantErr)
					if tc.wantErr == refused {
						require.NotErrorIs(t, err, context.Canceled)
					}
				}
				if tc.name == "live" {
					require.NoError(t, ctx.Err())
				} else {
					require.ErrorIs(t, ctx.Err(), context.Canceled)
				}
				require.Equal(t, strings.Fields(tc.events), record.events)
				require.Len(t, effects, tc.effects)
				if tc.effects != 0 {
					require.Equal(t, "final", effects[0])
				}
				// Pipeline.Run withholds the context on error. The tracker returns it.
				if entry == "yaml" && err != nil {
					require.Nil(t, pc)
					return
				}
				require.NotNil(t, pc)
				if tc.name == "written" {
					require.Equal(t, http.StatusCreated, writer.Code)
					require.Equal(t, "{\"saved\":true}\n", writer.Body.String())
					require.Equal(t, true, pc.Metadata["_response_handled"])
				}
				if tc.output == nil {
					require.NotContains(t, pc.StepOutputs, "final")
				} else {
					require.Equal(t, tc.output, pc.StepOutputs["final"])
				}
				require.NotContains(t, pc.StepOutputs, "unreachable")
				_, stamped := pc.Metadata["completed_at"]
				require.Equal(t, tc.wantErr == nil, stamped)
			})
		}
	}
}

func runTerminalPipeline(t *testing.T, ctx context.Context, entry string, spec config.PipelineConfig, probe module.StepFactory, record *terminalEvents) (*module.PipelineContext, error) {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	app := modular.NewStdApplication(nil, logger)
	if entry == "yaml" {
		engine := NewStdEngine(app, logger)
		require.NoError(t, engine.LoadPlugin(pipelinesteps.New()))
		engine.AddStepType("step.terminal_probe", probe)
		raw, err := yaml.Marshal(map[string]any{"pipelines": map[string]any{"example": spec}})
		require.NoError(t, err)
		cfg, err := config.LoadFromBytes(raw)
		require.NoError(t, err)
		require.NoError(t, engine.BuildFromConfig(cfg))
		t.Cleanup(func() { _ = engine.Stop(context.Background()) })
		p, ok := engine.GetPipeline("example")
		require.True(t, ok)
		p.ExecutionID, p.EventRecorder = "yaml-execution", record
		return engine.ExecutePipelineContext(ctx, "example", nil)
	}

	reg := module.NewStepRegistry()
	reg.Register("step.terminal_probe", probe)
	reg.Register("step.json_response", module.NewJSONResponseStepFactory())
	p := &module.Pipeline{Name: "example", Logger: logger, OnError: module.ErrorStrategy(spec.OnError), EventRecorder: record}
	for _, s := range spec.Steps {
		step, err := reg.Create(s.Type, s.Name, s.Config, app)
		require.NoError(t, err)
		if s.SkipIf != "" {
			step = module.NewSkippableStep(step, s.SkipIf, "")
		}
		p.Steps = append(p.Steps, step)
	}
	store, err := module.OpenV1Store(filepath.Join(t.TempDir(), "tracker.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, _, _, workflowID, err := store.EnsureSystemHierarchy("fixture", "pipelines: {}")
	require.NoError(t, err)
	tracker := &module.ExecutionTracker{Store: store, WorkflowID: workflowID}
	pc, runErr := tracker.TrackPipelineExecution(ctx, p, nil, nil)
	// Read back by the execution ID observed by the chained recorder.
	var status, message, completedAt string
	err = store.DB().QueryRowContext(t.Context(),
		"SELECT status, error_message, completed_at FROM workflow_executions WHERE workflow_id = ? AND id = ?",
		workflowID, record.id).Scan(&status, &message, &completedAt)
	require.NoError(t, err)
	require.NotEmpty(t, completedAt)
	if runErr == nil {
		require.Equal(t, "completed", status)
		require.Empty(t, message)
	} else {
		require.Equal(t, "failed", status)
		require.Equal(t, runErr.Error(), message)
	}
	return pc, runErr
}

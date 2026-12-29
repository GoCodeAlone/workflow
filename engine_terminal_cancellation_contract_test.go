package workflow

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
	"github.com/GoCodeAlone/workflow/observability/tracing"
	"github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"gopkg.in/yaml.v3"
)

// Derived from the separate #1242 characterization (59694eafc512a360af0aeac346ae131ba9d04e98).
// The two expectations are independent of the executor. Only implicit exhaustion
// changes. A failed execution does not undo an effect or authorize another attempt.
type terminal382Outcome int

const (
	terminal382OK terminal382Outcome = iota
	terminal382Canceled
	terminal382Deadline
	terminal382StepCanceled
	terminal382Refused
	terminal382RouteError
)

type terminal382Case struct {
	name          string
	legacy, optIn terminal382Outcome
	steps         string
	effects       int
	output        map[string]any
}

const (
	terminal382Completed    = "step.started:final step.completed:final"
	terminal382Failed       = "step.started:final step.failed:final"
	terminal382Guard        = "step.started:final step.skipped:final"
	terminal382SkippedError = terminal382Failed + " step.skipped:final"
	terminal382ProbeType    = "step.terminal_probe"
	terminal382Timeout      = time.Minute // virtual time only
)

func (tc terminal382Case) deadline() bool {
	return tc.name == "timeout" || tc.name == "timeout-stop"
}

func TestPipelineTerminalCancellationContract(t *testing.T) {
	value := map[string]any{"value": "ok"}
	skipped := map[string]any{"_error": context.Canceled.Error(), "_skipped": true}
	// The original twelve cases on both adapters. Five changes per adapter.
	matrix := []terminal382Case{
		{"live", terminal382OK, terminal382OK, terminal382Completed, 1, value},
		{"success", terminal382OK, terminal382Canceled, terminal382Completed, 1, value},
		{"stop", terminal382OK, terminal382OK, terminal382Completed, 1, value},
		{"nil-result", terminal382OK, terminal382Canceled, terminal382Completed, 1, map[string]any{}},
		{"guard", terminal382OK, terminal382Canceled, terminal382Guard, 0, nil},
		{"skip-error", terminal382OK, terminal382Canceled, terminal382SkippedError, 1, skipped},
		{"context-error", terminal382StepCanceled, terminal382StepCanceled, terminal382Failed, 1, nil},
		{"step-error", terminal382Refused, terminal382Refused, terminal382Failed, 1, nil},
		{"before-start", terminal382Canceled, terminal382Canceled, "", 0, nil},
		{"empty", terminal382OK, terminal382Canceled, "", 0, nil},
		{"next", terminal382Canceled, terminal382Canceled, terminal382Completed, 1, value},
		{"written", terminal382OK, terminal382OK, terminal382Completed, 0, map[string]any{"status": http.StatusCreated}},
	}
	// Additional precedence and timing controls are outside the 24-case crosswalk.
	boundaries := []terminal382Case{
		{"live-empty", terminal382OK, terminal382OK, "", 0, nil},
		{"live-guard", terminal382OK, terminal382OK, terminal382Guard, 0, nil},
		{"live-skip", terminal382OK, terminal382OK, terminal382SkippedError, 1, skipped},
		{"skipped-stop", terminal382OK, terminal382Canceled, terminal382Guard, 1, nil},
		{"error-stop", terminal382Refused, terminal382Refused, terminal382Failed, 1, nil},
		{"stop-route", terminal382OK, terminal382OK, terminal382Completed, 1, value},
		{"bad-route", terminal382RouteError, terminal382RouteError, terminal382Completed, 1, value},
		{"before-exhaustion", terminal382OK, terminal382Canceled, terminal382Completed, 1, value},
		{"after-decision", terminal382OK, terminal382OK, terminal382Completed, 1, value},
		{"timeout", terminal382OK, terminal382Deadline, terminal382Completed, 1, value},
		{"timeout-stop", terminal382OK, terminal382OK, terminal382Completed, 1, value},
	}
	for _, mode := range []string{"legacy-default", "opt-in"} {
		for _, entry := range []string{"go-tracked", "yaml"} {
			for _, group := range []struct {
				name  string
				cases []terminal382Case
			}{{"matrix", matrix}, {"boundaries", boundaries}} {
				for _, tc := range group.cases {
					adapter := entry
					if tc.deadline() && entry == "go-tracked" {
						// Keep SQLite and tracing out of the virtual-time controls.
						adapter = "go-direct"
					}
					t.Run(mode+"/"+adapter+"/"+group.name+"/"+tc.name, func(t *testing.T) {
						checkTerminal382(t, adapter, mode == "opt-in", tc)
					})
				}
			}
		}
	}
}

type terminal382Probe struct {
	name string
	run  func(context.Context) (*module.StepResult, error)
}

func (p terminal382Probe) Name() string { return p.name }
func (p terminal382Probe) Execute(ctx context.Context, _ *module.PipelineContext) (*module.StepResult, error) {
	return p.run(ctx)
}

type terminal382Recorder struct {
	id       string
	events   []string
	failure  string
	cancelAt string
	cancel   context.CancelFunc
}

func (r *terminal382Recorder) RecordEvent(_ context.Context, id, kind string, data map[string]any) error {
	if len(r.events) == 0 {
		r.id = id
	}
	if id == "" || id != r.id {
		kind = "unexpected execution ID"
	}
	if name, ok := data["step_name"].(string); ok {
		kind += ":" + name
	}
	r.events = append(r.events, kind)
	if kind == "execution.failed" {
		r.failure, _ = data["error"].(string)
	}
	// RecordEvent is synchronous. Cancel at the requested boundary before
	// returning to the executor, with no scheduler or sleep dependency.
	if kind == r.cancelAt {
		r.cancel()
	}
	return nil
}

// An injected writer exercises the real JSON response step. This is not an
// HTTP trigger, a test of route fallback, or evidence of delivery to a client.
type terminal382Response struct {
	*httptest.ResponseRecorder
	cancel  context.CancelFunc
	headers []int
	writes  int
}

func (w *terminal382Response) WriteHeader(code int) {
	w.headers = append(w.headers, code)
	w.ResponseRecorder.WriteHeader(code)
}

func (w *terminal382Response) Write(b []byte) (int, error) {
	w.writes++
	n, err := w.ResponseRecorder.Write(b)
	w.cancel()
	return n, err
}

func checkTerminal382(t *testing.T, entry string, optIn bool, tc terminal382Case) {
	t.Helper()
	want := tc.legacy
	if optIn {
		want = tc.optIn
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	writer := &terminal382Response{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	ctx = context.WithValue(ctx, module.HTTPResponseWriterContextKey, writer)
	record := &terminal382Recorder{cancel: cancel}
	refused := errors.New("synthetic refusal")
	var effects []string
	live := tc.name == "live" || strings.HasPrefix(tc.name, "live-")
	var admissionErr, deadlineErr error
	factory := func(name string, _ map[string]any, _ modular.Application) (module.PipelineStep, error) {
		return terminal382Probe{name, func(stepCtx context.Context) (*module.StepResult, error) {
			admissionErr = stepCtx.Err()
			effects = append(effects, name)
			switch {
			case tc.deadline():
				// Waiting here advances the virtual clock only after admission
				// and the independent effect. The second timer bounds a missing
				// or misconfigured pipeline timeout.
				select {
				case <-stepCtx.Done():
					deadlineErr = stepCtx.Err()
				case <-time.After(2 * terminal382Timeout):
					deadlineErr = errors.New("pipeline timeout did not reach final step")
				}
			case !live && record.cancelAt == "":
				cancel()
				require.ErrorIs(t, stepCtx.Err(), context.Canceled)
			}
			result := &module.StepResult{Output: map[string]any{"value": "ok"}}
			switch tc.name {
			case "nil-result":
				return nil, nil
			case "context-error", "skip-error":
				return nil, stepCtx.Err()
			case "live-skip":
				return nil, context.Canceled
			case "step-error":
				return nil, refused
			case "error-stop":
				return &module.StepResult{Stop: true}, refused
			case "skipped-stop":
				result.Skipped, result.Stop = true, true
			case "stop-route", "bad-route":
				result.NextStep, result.Stop = "missing", tc.name == "stop-route"
			case "stop", "timeout-stop":
				result.Stop = true
			}
			return result, nil
		}}, nil
	}
	spec := config.PipelineConfig{OnError: "stop", Steps: []config.PipelineStepConfig{{Name: "final", Type: terminal382ProbeType}}}
	switch tc.name {
	case "empty", "live-empty":
		spec.Steps = nil
		if !live {
			cancel()
		}
	case "before-start":
		cancel()
	case "guard", "live-guard":
		spec.Steps[0].SkipIf = "true"
		if !live {
			record.cancelAt = "step.started:final"
		}
	case "skip-error", "live-skip":
		spec.OnError = "skip"
	case "before-exhaustion":
		record.cancelAt = "step.completed:final"
	case "after-decision":
		record.cancelAt = "execution.completed"
	case "timeout", "timeout-stop":
		spec.Timeout = terminal382Timeout.String()
	case "written":
		spec.Steps[0].Type = "step.json_response"
		spec.Steps[0].Config = map[string]any{"status": http.StatusCreated, "body": map[string]any{"saved": true}}
	}
	if tc.name == "stop" || tc.name == "written" || tc.name == "next" {
		spec.Steps = append(spec.Steps, config.PipelineStepConfig{Name: "unreachable", Type: terminal382ProbeType})
	}
	pc, err := runTerminal382(t, ctx, entry, optIn, spec, factory, record)
	require.NoError(t, admissionErr)
	if tc.deadline() {
		require.ErrorIs(t, deadlineErr, context.DeadlineExceeded)
	}
	if live || tc.deadline() {
		require.NoError(t, ctx.Err())
	} else {
		require.ErrorIs(t, ctx.Err(), context.Canceled)
	}
	events := append([]string{"execution.started"}, strings.Fields(tc.steps)...)
	if want == terminal382OK {
		require.NoError(t, err)
		require.Empty(t, record.failure)
		events = append(events, "execution.completed")
	} else {
		require.Error(t, err)
		message := ""
		switch want {
		case terminal382Canceled:
			require.ErrorIs(t, err, context.Canceled)
			message = "pipeline \"example\" cancelled: context canceled"
		case terminal382Deadline:
			require.ErrorIs(t, err, context.DeadlineExceeded)
			message = "pipeline \"example\" cancelled: context deadline exceeded"
		case terminal382StepCanceled:
			require.ErrorIs(t, err, context.Canceled)
			message = "step \"final\" failed: context canceled"
		case terminal382Refused:
			require.ErrorIs(t, err, refused)
			require.NotErrorIs(t, err, context.Canceled)
			message = "step \"final\" failed: synthetic refusal"
		case terminal382RouteError:
			require.NotErrorIs(t, err, context.Canceled)
			message = "step \"final\" routed to unknown step \"missing\""
		}
		require.Equal(t, message, record.failure)
		if entry == "yaml" {
			message = "workflow execution failed: pipeline \"example\" execution failed: " + message
		}
		require.EqualError(t, err, message)
		events = append(events, "execution.failed")
	}
	require.Equal(t, events, record.events)
	require.Len(t, effects, tc.effects)
	if tc.effects != 0 {
		require.Equal(t, "final", effects[0])
	}
	if tc.name == "written" {
		response := writer.Result()
		t.Cleanup(func() { require.NoError(t, response.Body.Close()) })
		require.Equal(t, []int{http.StatusCreated}, writer.headers)
		require.Equal(t, 1, writer.writes)
		require.Equal(t, http.StatusCreated, response.StatusCode)
		require.Equal(t, "application/json", response.Header.Get("Content-Type"))
		body, readErr := io.ReadAll(response.Body)
		require.NoError(t, readErr)
		require.Equal(t, "{\"saved\":true}\n", string(body))
	} else {
		require.Empty(t, writer.headers)
		require.Zero(t, writer.writes)
		require.Zero(t, writer.Body.Len())
	}
	// Run withholds the context on error. TrackPipelineExecution preserves it.
	if entry == "yaml" && want != terminal382OK {
		require.Nil(t, pc)
		return
	}
	require.NotNil(t, pc)
	if tc.name == "written" {
		require.Equal(t, true, pc.Metadata["_response_handled"])
	}
	if tc.output == nil {
		require.NotContains(t, pc.StepOutputs, "final")
	} else {
		require.Equal(t, tc.output, pc.StepOutputs["final"])
	}
	require.NotContains(t, pc.StepOutputs, "unreachable")
	_, stamped := pc.Metadata["completed_at"]
	require.Equal(t, want == terminal382OK, stamped)
}

// Proposed per-pipeline wiring, following StrictTemplates. Reflection keeps this
// test buildable before the opt-in exists. Omission is the legacy control. An
// absent or ignored opt-in must fail even in cases with identical behavior.
func selectTerminal382(t *testing.T, p *module.Pipeline, entry string, optIn bool) {
	t.Helper()
	field := reflect.ValueOf(p).Elem().FieldByName("CheckContextOnExhaustion")
	if !field.IsValid() {
		require.False(t, optIn, "missing explicit %s terminal cancellation opt-in: Pipeline.CheckContextOnExhaustion", entry)
		return
	}
	require.Equal(t, reflect.Bool, field.Kind())
	if entry != "yaml" && optIn {
		require.True(t, field.CanSet())
		field.SetBool(true)
	}
	// Never patch the YAML result. Check the instance built by the engine.
	require.Equal(t, optIn, field.Bool(), "unexpected %s policy after configuration", entry)
}

func runTerminal382(t *testing.T, ctx context.Context, entry string, optIn bool, spec config.PipelineConfig, probe module.StepFactory, record *terminal382Recorder) (*module.PipelineContext, error) {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	app := modular.NewStdApplication(nil, logger)
	if entry == "yaml" {
		engine := NewStdEngine(app, logger)
		require.NoError(t, engine.LoadPlugin(pipelinesteps.New()))
		engine.AddStepType(terminal382ProbeType, probe)
		cfgBytes, err := yaml.Marshal(spec)
		require.NoError(t, err)
		var fields map[string]any
		require.NoError(t, yaml.Unmarshal(cfgBytes, &fields))
		require.NotContains(t, fields, "check_context_on_exhaustion")
		if optIn {
			fields["check_context_on_exhaustion"] = true
		}
		raw, err := yaml.Marshal(map[string]any{"pipelines": map[string]any{"example": fields}})
		require.NoError(t, err)
		cfg, err := config.LoadFromBytes(raw)
		require.NoError(t, err)
		require.NoError(t, engine.BuildFromConfig(cfg))
		t.Cleanup(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, engine.Stop(stopCtx))
			require.NoError(t, stopCtx.Err())
		})
		p, ok := engine.GetPipeline("example")
		require.True(t, ok)
		selectTerminal382(t, p, entry, optIn)
		p.ExecutionID, p.EventRecorder = "yaml-execution", record
		if spec.Timeout != "" {
			return deadlineTerminal382(t, func(parent context.Context) (*module.PipelineContext, error) {
				return engine.ExecutePipelineContext(parent, "example", nil)
			})
		}
		return engine.ExecutePipelineContext(ctx, "example", nil)
	}

	reg := module.NewStepRegistry()
	reg.Register(terminal382ProbeType, probe)
	reg.Register("step.json_response", module.NewJSONResponseStepFactory())
	p := &module.Pipeline{Name: "example", Logger: logger, OnError: module.ErrorStrategy(spec.OnError), EventRecorder: record}
	selectTerminal382(t, p, entry, optIn)
	if spec.Timeout != "" {
		timeout, err := time.ParseDuration(spec.Timeout)
		require.NoError(t, err)
		p.Timeout = timeout
	}
	for _, s := range spec.Steps {
		step, err := reg.Create(s.Type, s.Name, s.Config, app)
		require.NoError(t, err)
		if s.SkipIf != "" {
			step = module.NewSkippableStep(step, s.SkipIf, "")
		}
		p.Steps = append(p.Steps, step)
	}
	if entry == "go-direct" {
		p.ExecutionID = "go-execution"
		return deadlineTerminal382(t, func(parent context.Context) (*module.PipelineContext, error) {
			return p.Execute(parent, nil)
		})
	}
	return trackTerminal382(t, ctx, p, record)
}

// Run only the synchronous invocation on a virtual clock. Assembly, registered
// engine cleanup and any I/O stay outside. The executor's own WithTimeout must
// expire the effective context while its parent stays live.
func deadlineTerminal382(t *testing.T, run func(context.Context) (*module.PipelineContext, error)) (*module.PipelineContext, error) {
	t.Helper()
	var pc *module.PipelineContext
	var err error
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()
		start := time.Now()
		pc, err = run(parent)
		require.NoError(t, parent.Err())
		require.Equal(t, terminal382Timeout, time.Since(start))
	})
	return pc, err
}

func trackTerminal382(t *testing.T, ctx context.Context, p *module.Pipeline, record *terminal382Recorder) (*module.PipelineContext, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tracker.db")
	store, err := module.OpenV1Store(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, _, _, workflowID, err := store.EnsureSystemHierarchy("fixture", "pipelines: {}")
	require.NoError(t, err)
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	tracker := &module.ExecutionTracker{Store: store, WorkflowID: workflowID, Tracer: tracing.NewWorkflowTracer(provider.Tracer("terminal-contract"))}
	pc, runErr := tracker.TrackPipelineExecution(ctx, p, nil, nil)
	require.NotEmpty(t, record.id)
	wantStatus, wantMessage, wantCode := "completed", "", codes.Ok
	if runErr != nil {
		wantStatus, wantMessage, wantCode = "failed", runErr.Error(), codes.Error
	}

	// Check the healthy tracker independently of the returned context. Both
	// outcomes have a durable timestamp. Only success stamps pipeline metadata.
	read := func(db *module.V1Store) string {
		t.Helper()
		var status, message, completedAt string
		err := db.DB().QueryRowContext(t.Context(),
			"SELECT status, error_message, completed_at FROM workflow_executions WHERE workflow_id = ? AND id = ?",
			workflowID, record.id).Scan(&status, &message, &completedAt)
		require.NoError(t, err)
		require.NotEmpty(t, completedAt)
		require.Equal(t, wantStatus, status)
		require.Equal(t, wantMessage, message)
		return completedAt
	}
	stamp := read(store)
	require.NoError(t, store.Close())
	reopened, err := module.OpenV1Store(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.Equal(t, stamp, read(reopened))

	// Only assert the execution span. Step-level tracking is separate,
	// especially for a guard skip without a step.completed event.
	ended := 0
	for _, span := range exporter.GetSpans() {
		if span.Name != "workflow.execute" {
			continue
		}
		ended++
		attributes := map[string]string{}
		for _, attr := range span.Attributes {
			attributes[string(attr.Key)] = attr.Value.AsString()
		}
		require.Equal(t, record.id, attributes["execution.id"])
		require.Equal(t, workflowID, attributes["workflow.id"])
		require.Equal(t, wantStatus, attributes["execution.status"])
		require.Equal(t, wantCode, span.Status.Code)
	}
	require.Equal(t, 1, ended)
	return pc, runErr
}

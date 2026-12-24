package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
	pluginpipeline "github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
)

type stepLogContextKey struct{}
type stepLogContextHandler struct{ slog.Handler }

func (h stepLogContextHandler) Handle(ctx context.Context, r slog.Record) error {
	if val, ok := ctx.Value(stepLogContextKey{}).(string); ok {
		r.AddAttrs(slog.String("context_marker", val))
	}
	return h.Handler.Handle(ctx, r)
}

// Exercise the same message, severity, output and scoped logger contract
// through both public Go construction and the registered YAML engine path.
func TestStepLogConfiguredLoggerContract(t *testing.T) {
	const message = "step-log-contract {{ .value }}"
	const resolved = "step-log-contract synthetic"
	var global bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&global, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	ctx := context.WithValue(t.Context(), stepLogContextKey{}, "synthetic-context")
	for _, entry := range []string{"go", "yaml"} {
		t.Run(entry, func(t *testing.T) {
			for _, tc := range []struct {
				name, level      string
				threshold        slog.Level
				adapter, discard bool
				want             bool
			}{
				{"app-one-debug", "debug", slog.LevelDebug, false, false, true},
				{"app-two-default", "", slog.LevelDebug, false, false, true},
				{"decorated-warn", "warn", slog.LevelInfo, true, false, true},
				{"decorated-error", "error", slog.LevelInfo, true, false, true},
				{"filtered-debug", "debug", slog.LevelWarn, true, false, false},
				{"discard", "info", slog.LevelDebug, true, true, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					global.Reset()
					var out, secondary bytes.Buffer
					var writer, secondaryWriter io.Writer = &out, &secondary
					if tc.discard {
						writer = io.Discard
						secondaryWriter = io.Discard
					}
					handler := slog.NewJSONHandler(writer, &slog.HandlerOptions{Level: tc.threshold}).WithAttrs([]slog.Attr{slog.String("application", tc.name)})
					sl := slog.New(stepLogContextHandler{handler})
					var logger modular.Logger = sl
					if tc.adapter {
						second := slog.New(slog.NewJSONHandler(secondaryWriter, &slog.HandlerOptions{Level: tc.threshold}))
						logger = modular.NewDualWriterLoggerDecorator(modular.NewSlogAdapter(sl), modular.NewSlogAdapter(second))
					}
					app := modular.NewStdApplication(nil, logger)
					if entry == "go" {
						step, err := module.NewLogStepFactory()("emit", map[string]any{"message": message, "level": tc.level}, app)
						if err != nil {
							t.Fatal(err)
						}
						pc := module.NewPipelineContext(map[string]any{"value": "synthetic"}, nil)
						result, err := step.Execute(ctx, pc)
						if err != nil {
							t.Fatal(err)
						}
						if result == nil || len(result.Output) != 0 || result.Stop || result.NextStep != "" {
							t.Fatal("step output contract changed")
						}
					} else {
						engine := NewStdEngine(app, logger)
						if err := engine.LoadPlugin(pluginpipeline.New()); err != nil {
							t.Fatal(err)
						}
						yaml := fmt.Sprintf("pipelines:\n  logging:\n    steps:\n      - name: emit\n        type: step.log\n        config:\n          message: %q\n          level: %q\n", message, tc.level)
						cfg, err := config.LoadFromString(yaml)
						if err != nil {
							t.Fatal(err)
						}
						if err := engine.BuildFromConfig(cfg); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = engine.Stop(context.Background()) })
						pc, err := engine.ExecutePipelineContext(ctx, "logging", map[string]any{"value": "synthetic"})
						if err != nil {
							t.Fatal(err)
						}
						if output, ok := pc.StepOutputs["emit"]; !ok || len(output) != 0 {
							t.Fatal("step output contract changed")
						}
					}
					if strings.Contains(global.String(), resolved) {
						t.Error("step message escaped configured logger to process default")
					}
					count := 0
					for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
						if line == "" {
							continue
						}
						var record map[string]any
						if err := json.Unmarshal([]byte(line), &record); err != nil {
							t.Fatal(err)
						}
						if record["msg"] != resolved {
							continue
						}
						count++
						wantLevel := strings.ToUpper(tc.level)
						if wantLevel == "" {
							wantLevel = "INFO"
						}
						if record["level"] != wantLevel || record["step"] != "emit" || record["application"] != tc.name {
							t.Errorf("step log severity or attributes differ: %v", record)
						}
						if !tc.adapter && record["context_marker"] != "synthetic-context" {
							t.Error("slog operation context not preserved")
						}
					}
					want := 0
					if tc.want {
						want = 1
					}
					if count != want {
						t.Errorf("configured logger received %d step records; want %d", count, want)
					}
					if tc.adapter {
						if got := strings.Count(secondary.String(), `"msg":"`+resolved+`"`); got != want {
							t.Errorf("decorator secondary sink received %d step records; want %d", got, want)
						}
					}
				})
			}
		})
	}
	// Legacy construction without app honors a caller-provided PipelineContext
	// logger, or retains the old process-default behavior when none exists.
	t.Run("legacy-go-fallback", func(t *testing.T) {
		for _, configured := range []bool{false, true} {
			t.Run(fmt.Sprint(configured), func(t *testing.T) {
				global.Reset()
				var out bytes.Buffer
				step, err := module.NewLogStepFactory()("emit", map[string]any{"message": message}, nil)
				if err != nil {
					t.Fatal(err)
				}
				pc := module.NewPipelineContext(map[string]any{"value": "synthetic"}, nil)
				if configured {
					pc.Logger = slog.New(slog.NewJSONHandler(&out, nil))
				}
				if _, err := step.Execute(ctx, pc); err != nil {
					t.Fatal(err)
				}
				if configured && (!strings.Contains(out.String(), resolved) || strings.Contains(global.String(), resolved)) {
					t.Error("explicit pipeline logger not honored")
				}
				if !configured && !strings.Contains(global.String(), resolved) {
					t.Error("legacy default logger lost")
				}
			})
		}
	})
}

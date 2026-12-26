package workflow

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
	"github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
	"gopkg.in/yaml.v3"
)

// Run the same child step through a directly constructed Pipeline and the
// named YAML pipeline registered by the production pipeline steps plugin.
func runChildPolicy(t *testing.T, entry, kind string, cfg map[string]any, strict bool, logger *slog.Logger, app modular.Application) (*module.PipelineContext, error) {
	t.Helper()
	input := map[string]any{
		"label": "ok", "again": true,
		"items": []any{map[string]any{"value": "first"}, map[string]any{}},
	}
	if entry == "go" {
		reg := module.NewStepRegistry()
		reg.Register("step.set", module.NewSetStepFactory())
		reg.Register("step.log", module.NewLogStepFactory())
		get := func() *module.StepRegistry { return reg }
		reg.Register("step.foreach", module.NewForEachStepFactory(get))
		reg.Register("step.parallel", module.NewParallelStepFactory(get))
		reg.Register("step.while", module.NewWhileStepFactory(get))
		step, err := reg.Create(kind, "outer", cfg, app)
		if err != nil {
			t.Fatal(err)
		}
		p := module.Pipeline{Name: "nested", Steps: []module.PipelineStep{step}, StrictTemplates: strict, Logger: logger}
		return p.Execute(t.Context(), input)
	}

	engine := NewStdEngine(app, logger)
	if err := engine.LoadPlugin(pipelinesteps.New()); err != nil {
		t.Fatal(err)
	}
	raw, err := yaml.Marshal(map[string]any{"pipelines": map[string]any{
		"nested": map[string]any{
			"strict_templates": strict,
			"steps":            []any{map[string]any{"name": "outer", "type": kind, "config": cfg}},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	wf, err := config.LoadFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.BuildFromConfig(wf); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Stop(context.Background()) })
	return engine.ExecutePipelineContext(t.Context(), "nested", input)
}

func TestChildPipelinePolicy(t *testing.T) {
	const missing = `map has no entry for key "absent"`
	for _, entry := range []string{"go", "yaml"} {
		for _, shape := range []string{"foreach", "concurrent", "parallel", "while", "accumulate"} {
			for _, tc := range []struct {
				name, expr, wantErr string
				strict              bool
			}{
				{"present", "{{ .trigger.label }}", "", true},
				{"direct", "{{ .trigger.absent }}", missing, true},
				{"helper", `{{ trigger "absent" }}`, `trigger: key "absent" not found`, true},
				{"warning", "{{ .trigger.absent }}", "", false},
			} {
				t.Run(entry+"/"+shape+"/"+tc.name, func(t *testing.T) {
					values := map[string]any{"value": tc.expr}
					read := map[string]any{"name": "read", "type": "step.set", "values": values}
					cfg := map[string]any{"steps": []any{read}}
					kind := "step." + shape
					copies := 1
					switch shape {
					case "foreach", "concurrent":
						kind, cfg["collection"], copies = "step.foreach", "items", 2
						if shape == "concurrent" {
							cfg["concurrency"] = 2
						}
					case "while", "accumulate":
						kind, cfg["condition"], cfg["max_iterations"] = "step.while", "{{ .again }}", 1
						values["again"] = false
						from := "{{ .steps.read.value }}"
						if shape == "accumulate" {
							values["value"], from = "body", tc.expr
						}
						cfg["accumulate"] = map[string]any{"key": "seen", "from": from}
					}
					var logs bytes.Buffer
					logger := slog.New(slog.NewJSONHandler(&logs, nil))
					app := modular.NewStdApplication(nil, slog.New(slog.DiscardHandler))
					pc, err := runChildPolicy(t, entry, kind, cfg, tc.strict, logger, app)
					if tc.wantErr != "" {
						if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
							t.Fatalf("expected nested error containing %q, got %v", tc.wantErr, err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					out := pc.StepOutputs["outer"]
					if !tc.strict {
						if got := strings.Count(logs.String(), `"msg":"template resolved missing key to zero value"`); got != copies {
							t.Fatalf("pipeline logger got %d warnings, want %d", got, copies)
						}
						return
					}
					want := map[string]any{"value": "ok"}
					switch kind {
					case "step.foreach":
						if !reflect.DeepEqual(out["results"], []any{want, want}) {
							t.Errorf("unexpected foreach results: %v", out)
						}
					case "step.parallel":
						if !reflect.DeepEqual(out["results"], map[string]any{"read": want}) {
							t.Errorf("unexpected parallel results: %v", out)
						}
					case "step.while":
						if out["iterations"] != 1 || !reflect.DeepEqual(out["seen"], []any{"ok"}) {
							t.Errorf("unexpected while accumulation: %v", out)
						}
					}
				})
			}
		}
	}
}

func TestChildPipelinePolicyCollectErrors(t *testing.T) {
	for _, entry := range []string{"go", "yaml"} {
		for _, kind := range []string{"step.foreach", "step.parallel"} {
			t.Run(entry+"/"+kind, func(t *testing.T) {
				set := func(name, expr string) map[string]any {
					return map[string]any{"name": name, "type": "step.set", "values": map[string]any{"value": expr}}
				}
				cfg := map[string]any{"error_strategy": "collect_errors"}
				if kind == "step.foreach" {
					cfg["collection"], cfg["concurrency"] = "items", 2
					cfg["step"] = set("read", "{{ .item.value }}")
				} else {
					cfg["steps"] = []any{set("good", "first"), set("bad", "{{ .trigger.value }}")}
				}
				logger := slog.New(slog.DiscardHandler)
				pc, err := runChildPolicy(t, entry, kind, cfg, true, logger, modular.NewStdApplication(nil, logger))
				if err != nil {
					t.Fatal(err)
				}
				out := pc.StepOutputs["outer"]
				want := map[string]any{"value": "first"}
				const missing = `map has no entry for key "value"`
				if kind == "step.foreach" {
					rows, _ := out["results"].([]any)
					if out["error_count"] != 1 || len(rows) != 2 || !reflect.DeepEqual(rows[0], want) {
						t.Fatalf("unexpected foreach results: %v", out)
					}
					bad, _ := rows[1].(map[string]any)
					if msg, _ := bad["_error"].(string); bad["_index"] != 1 || !strings.Contains(msg, missing) {
						t.Errorf("unexpected failed item: %v", bad)
					}
				} else {
					errs, _ := out["errors"].(map[string]any)
					msg, _ := errs["bad"].(string)
					if out["completed"] != 1 || out["failed"] != 1 || !strings.Contains(msg, missing) ||
						!reflect.DeepEqual(out["results"], map[string]any{"good": want}) {
						t.Errorf("unexpected parallel results: %v", out)
					}
				}
			})
		}
	}
}

func TestChildPipelinePolicyLogPrecedence(t *testing.T) {
	for _, entry := range []string{"go", "yaml"} {
		t.Run(entry, func(t *testing.T) {
			var appLogs, pipelineLogs bytes.Buffer
			app := modular.NewStdApplication(nil, slog.New(slog.NewJSONHandler(&appLogs, nil)))
			logger := slog.New(slog.NewJSONHandler(&pipelineLogs, nil))
			cfg := map[string]any{
				"collection": "items",
				"step":       map[string]any{"name": "emit", "type": "step.log", "message": "child {{ .trigger.label }}"},
			}
			if _, err := runChildPolicy(t, entry, "step.foreach", cfg, true, logger, app); err != nil {
				t.Fatal(err)
			}
			const marker = `"msg":"child ok"`
			if strings.Count(appLogs.String(), marker) != 2 || strings.Contains(pipelineLogs.String(), marker) {
				t.Error("expected both child messages exclusively on the application logger")
			}
		})
	}
}

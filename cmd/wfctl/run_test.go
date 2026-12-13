package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
)

func TestBuildRunEngine_BuiltinHTTP(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")
	cfg, err := config.LoadFromBytes([]byte(`modules:
  - name: smoke-server
    type: http.server
    config:
      address: "127.0.0.1:18735"
  - name: smoke-router
    type: http.router
    dependsOn: [smoke-server]
  - name: smoke-handler
    type: http.handler
    config:
      contentType: application/json
workflows:
  http:
    server: smoke-server
    router: smoke-router
    routes:
      - method: GET
        path: /__workflow_core_smoke
        handler: smoke-handler
`))
	if err != nil {
		t.Fatal(err)
	}
	engine, err := buildRunEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("build run engine with built-in HTTP modules: %v", err)
	}
	router, ok := engine.App().SvcRegistry()["smoke-router"].(*module.StandardHTTPRouter)
	if !ok {
		t.Fatal("run engine did not register its built-in HTTP router")
	}
	// Starting only the router compiles its in-process mux; the HTTP server is
	// never started, so this test does not bind a network listener.
	if err := router.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/__workflow_core_smoke", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", response.Code)
	}
	if got := response.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("GET content type = %q, want application/json", got)
	}
	want := "{\"handler\":\"smoke-handler\",\"message\":\"Default handler response\",\"status\":\"success\"}\n"
	if got := response.Body.String(); got != want {
		t.Fatalf("GET body = %q, want %q", got, want)
	}
	refusal := httptest.NewRecorder()
	router.ServeHTTP(refusal, httptest.NewRequest(http.MethodPost, "/__workflow_core_smoke", nil))
	if refusal.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", refusal.Code)
	}
}

func TestBuildRunEngine_EmptyConfig(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")
	if _, err := buildRunEngine(config.NewEmptyWorkflowConfig(), slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("empty run configuration: %v", err)
	}
}

func TestBuildRunEngine_RejectsUnknownModule(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")
	cfg := config.NewEmptyWorkflowConfig()
	cfg.Modules = []config.ModuleConfig{{Name: "unknown", Type: "run.test.missing"}}
	_, err := buildRunEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "run.test.missing") {
		t.Fatalf("unknown module error = %v, want refusal naming run.test.missing", err)
	}
}

func TestBuildRunEngine_BuiltinPipelineExecutesOnce(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	cfg := config.NewEmptyWorkflowConfig()
	cfg.Pipelines = map[string]any{
		"smoke": map[string]any{
			"steps": []any{
				map[string]any{"name": "log-once", "type": "step.log", "config": map[string]any{"message": "socketless-run-pipeline-once"}},
				map[string]any{"name": "set-result", "type": "step.set", "config": map[string]any{"values": map[string]any{"marker": "run-builtin"}}},
				map[string]any{"name": "output", "type": "step.pipeline_output", "config": map[string]any{"source": "steps.set-result"}},
			},
		},
	}
	engine, err := buildRunEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	result, err := engine.ExecutePipeline(context.Background(), "smoke", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result["marker"] != "run-builtin" {
		t.Fatalf("pipeline output = %#v, want marker run-builtin", result)
	}
	if count := strings.Count(logs.String(), "socketless-run-pipeline-once"); count != 1 {
		t.Fatalf("pipeline log count = %d, want 1; logs: %s", count, logs.String())
	}
}

func TestBuildRunEngine_RejectsInvalidLicenseToken(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "test-invalid-license")
	_, err := buildRunEngine(config.NewEmptyWorkflowConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "license-validator-wiring") {
		t.Fatalf("invalid license error = %v, want explicit license-validator-wiring refusal", err)
	}
}

func TestRunRejectsMissingOrMalformedConfig(t *testing.T) {
	root := t.TempDir()
	malformed := filepath.Join(root, "malformed.yaml")
	if err := os.WriteFile(malformed, []byte("modules: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{name: "no argument", want: "config file path is required"},
		{name: "missing file", args: []string{filepath.Join(root, "absent.yaml")}, want: "failed to load config"},
		{name: "malformed file", args: []string{malformed}, want: "failed to load config"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := runRun(tt.args); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("runRun error = %v, want %q", err, tt.want)
			}
		})
	}
}

package module_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/GoCodeAlone/modular"
	workflow "github.com/GoCodeAlone/workflow"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
	httpplugin "github.com/GoCodeAlone/workflow/plugins/http"
	integrationplugin "github.com/GoCodeAlone/workflow/plugins/integration"
	"github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
	"github.com/GoCodeAlone/workflow/plugins/storage"
)

func TestLegacyIntegrationHTTPBoundaryPreservesAuthoredPipeline(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := modular.NewStdApplication(modular.NewStdConfigProvider(nil), logger)
	engine := workflow.NewStdEngine(app, logger)
	if err := engine.LoadPlugin(httpplugin.New()); err != nil {
		t.Fatal(err)
	}
	if err := engine.LoadPlugin(integrationplugin.New()); err != nil {
		t.Fatal(err)
	}
	if err := engine.LoadPlugin(pipelinesteps.New()); err != nil {
		t.Fatal(err)
	}
	if err := engine.LoadPlugin(storage.New()); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFromString(`
modules:
  - name: router
    type: http.router
  - name: fixture-db
    type: database.workflow
    config:
      driver: sqlite
      dsn: ":memory:"
      maxOpenConns: 1
      maxIdleConns: 1
triggers:
  http:
    routes:
      - path: /legacy
        method: POST
        workflow: integration
        action: fixture-registry:execute
pipelines:
  trusted-read:
    trigger:
      type: http
      config:
        path: /trusted
        method: POST
    steps:
      - name: parse
        type: step.request_parse
        config:
          parse_body: true
      - name: query
        type: step.db_query
        config:
          database: fixture-db
          mode: single
          query: "SELECT value FROM boundary_items WHERE value = $1"
          params:
            - '{{ .body.value }}'
      - name: respond
        type: step.json_response
        config:
          status: 200
          body_from: steps.query.row
`)
	if err != nil {
		t.Fatal(err)
	}
	if err = engine.BuildFromConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err = engine.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	var router *module.StandardHTTPRouter
	if err = app.GetService("router", &router); err != nil {
		t.Fatal(err)
	}
	var db *module.WorkflowDatabase
	if err = app.GetService("fixture-db", &db); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Execute(t.Context(), "CREATE TABLE boundary_items(value TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	literal := "literal ' ; UPDATE boundary_items SET value='unexpected'; --"
	if _, err = db.Execute(t.Context(), "INSERT INTO boundary_items(value) VALUES (?)", literal); err != nil {
		t.Fatal(err)
	}
	registry := module.NewIntegrationRegistry("fixture-registry")
	conn := module.NewDatabaseIntegrationConnector("fixture-connector", db)
	registry.RegisterConnector(conn)
	if err = app.RegisterService("fixture-registry", registry); err != nil {
		t.Fatal(err)
	}

	// A real registered trigger is intentionally not given the old private
	// application context. Requests cannot construct an integration plan.
	values := url.Values{"connector": {"fixture-connector"}, "sql": {"UPDATE boundary_items SET value='unexpected'"}}
	req := httptest.NewRequest(http.MethodPost, "/legacy?"+values.Encode(), strings.NewReader(`{"steps":[{"connector":"fixture-connector","action":"execute","input":{"sql":"DELETE FROM boundary_items"}}]}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("untrusted registered integration returned %d, want 400", w.Code)
	}
	if conn.IsConnected() {
		t.Error("runtime route connected a database connector")
	}
	read, err := db.Query(t.Context(), "SELECT value FROM boundary_items")
	if err != nil || read.Count != 1 || read.Rows[0]["value"] != literal {
		t.Fatalf("runtime route changed durable state: %v %v", read, err)
	}

	// Existing authored YAML uses a literal SQL statement and bound value.
	// Exercise the same real router/engine and native Workflow database.
	raw, err := json.Marshal(map[string]any{"value": literal})
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "/trusted", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	var response map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil || response["value"] != literal {
		t.Fatalf("authored bound query failed: status=%d body=%s", w.Code, w.Body.String())
	}
}

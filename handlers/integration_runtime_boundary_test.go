package handlers

import (
	"context"
	"net/http"
	"testing"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/interfaces"
	"github.com/GoCodeAlone/workflow/module"
)

func TestLegacyIntegrationRuntimePlanBoundary(t *testing.T) {
	db := module.NewWorkflowDatabase("boundary-db", module.DatabaseConfig{Driver: "sqlite", DSN: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1})
	registry := module.NewIntegrationRegistry("boundary-registry")
	conn := module.NewDatabaseIntegrationConnector("boundary-connector", db)
	if err := conn.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Disconnect(context.Background()); err != nil {
			t.Error(err)
		}
	})
	registry.RegisterConnector(conn)
	if _, err := db.Execute(t.Context(), "CREATE TABLE boundary_items(value TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Execute(t.Context(), "INSERT INTO boundary_items(value) VALUES (?)", "original"); err != nil {
		t.Fatal(err)
	}
	app := newMockApp()
	app.services["boundary-registry"] = registry
	h := NewIntegrationWorkflowHandler()
	untrustedSQL := "UPDATE boundary_items SET value = 'unexpected'"
	seeded := context.WithValue(t.Context(), applicationContextKey, modular.Application(app))
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		action string
		data   map[string]any
	}{
		{"runtime steps with seeded context", seeded, "boundary-registry", map[string]any{"steps": []any{map[string]any{"connector": "boundary-connector", "action": "execute", "input": map[string]any{"sql": untrustedSQL}}}}},
		{"runtime single action with seeded context", seeded, "boundary-registry:execute", map[string]any{"connector": "boundary-connector", "sql": untrustedSQL}},
		{"runtime step substitution with seeded context", seeded, "boundary-registry", map[string]any{"statement": untrustedSQL, "steps": []any{map[string]any{"connector": "boundary-connector", "action": "execute", "input": map[string]any{"sql": "${statement}"}}}}},
		{"no application context", t.Context(), "boundary-registry:execute", map[string]any{"connector": "boundary-connector", "sql": untrustedSQL}},
		{"wrong application context type", context.WithValue(t.Context(), applicationContextKey, "not an application"), "boundary-registry:execute", map[string]any{"connector": "boundary-connector", "sql": untrustedSQL}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Restore only the owned fixture row between red/green cases.
			if _, err := db.Execute(t.Context(), "UPDATE boundary_items SET value = ?", "original"); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if got := recover(); got != nil {
					t.Errorf("runtime dispatch panicked rather than refusing: %v", got)
				}
				result, err := db.Query(t.Context(), "SELECT value FROM boundary_items")
				if err != nil || result.Count != 1 || result.Rows[0]["value"] != "original" {
					t.Errorf("runtime dispatch changed fixture DB: %v, %v", result, err)
				}
			}()
			result, err := h.ExecuteWorkflow(tc.ctx, "integration", tc.action, tc.data)
			if result != nil || !interfaces.IsValidationError(err) || interfaces.ValidationErrorStatus(err) != http.StatusBadRequest {
				t.Errorf("runtime-supplied integration definition was not refused: result=%v error=%v", result, err)
			}
		})
	}
	// Trusted Go constructs the step/action/SQL. Runtime values are supplied
	// only as bound args and cannot alter the statement or its identifiers.
	literal := "O'Reilly'; UPDATE boundary_items SET value = 'unexpected'; --"
	steps := []IntegrationStep{
		{Name: "insert", Connector: "boundary-connector", Action: "execute", Input: map[string]any{"sql": "INSERT INTO boundary_items(value) VALUES (?)", "args": "${bound}"}},
		{Name: "read", Connector: "boundary-connector", Action: "query", Input: map[string]any{"sql": "SELECT value FROM boundary_items WHERE value = ?", "args": "${bound}"}},
	}
	results, err := h.ExecuteIntegrationWorkflow(t.Context(), registry, steps, map[string]any{"bound": []any{literal}})
	if err != nil {
		t.Fatal(err)
	}
	rows, ok := results["read"].(map[string]any)["rows"].([]map[string]any)
	if !ok || len(rows) != 1 || rows[0]["value"] != literal {
		t.Fatalf("bound Go values did not round-trip: %v", results)
	}
	all, err := db.Query(t.Context(), "SELECT value FROM boundary_items ORDER BY rowid")
	if err != nil || all.Count != 2 || all.Rows[0]["value"] != "original" || all.Rows[1]["value"] != literal {
		t.Fatalf("expected original and literal only: %v %v", all, err)
	}
}

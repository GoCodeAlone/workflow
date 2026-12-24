package module

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
	"gopkg.in/yaml.v3"
)

func buildModuleResponseContractTestGen(t *testing.T, yamlCfg string) (*OpenAPIGenerator, *config.WorkflowConfig) {
	t.Helper()
	cfg, err := config.LoadFromString(yamlCfg)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	gen := NewOpenAPIGenerator("test-openapi", OpenAPIGeneratorConfig{
		Title:   "Contract API",
		Version: "1.0.0",
	})
	gen.BuildSpec(cfg.Workflows)
	// Also add any HTTP-triggered pipelines as routes for Go callers.
	var routes []RouteDefinition
	for name, raw := range cfg.Pipelines {
		pm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		trig, ok := pm["trigger"].(map[string]any)
		if !ok || trig["type"] != "http" {
			continue
		}
		tcfg, ok := trig["config"].(map[string]any)
		if !ok {
			continue
		}
		method, _ := tcfg["method"].(string)
		path, _ := tcfg["path"].(string)
		if method != "" && path != "" {
			routes = append(routes, RouteDefinition{
				Method:  strings.ToUpper(method),
				Path:    path,
				Handler: name,
				Tags:    []string{"pipelines"},
			})
		}
	}
	if len(routes) > 0 {
		// Merge existing workflow routes so both remain in the spec.
		if existing := gen.GetSpec(); existing != nil {
			for p, item := range existing.Paths {
				for _, m := range []struct {
					name string
					op   *OpenAPIOperation
				}{
					{"GET", item.Get}, {"POST", item.Post}, {"PUT", item.Put},
					{"DELETE", item.Delete}, {"PATCH", item.Patch}, {"OPTIONS", item.Options},
				} {
					if m.op != nil {
						routes = append(routes, RouteDefinition{
							Method:  m.name,
							Path:    p,
							Summary: m.op.Summary,
							Tags:    m.op.Tags,
						})
					}
				}
			}
		}
		gen.BuildSpecFromRoutes(routes)
	}
	return gen, cfg
}

func TestOpenAPIGeneratorApplyResponseContract_MethodsAndConcurrency(t *testing.T) {
	const cfgYAML = `
workflows:
  http:
    routes:
      - method: GET
        path: /items
        summary: List items
      - method: PUT
        path: /items
      - method: DELETE
        path: /items
      - method: PATCH
        path: /items
      - method: OPTIONS
        path: /items
  non_map_ignored: "skip"
pipelines:
  create_item:
    trigger:
      type: http
      config:
        method: POST
        path: /items
  scheduled_ignored:
    trigger:
      type: schedule
      config:
        cron: "0 * * * *"
  not_a_map: "skip"
`
	gen, cfg := buildModuleResponseContractTestGen(t, cfgYAML)
	// Exercise ApplySchemas on OPTIONS before applying the authored contract.
	gen.SetOperationSchema("OPTIONS", "/items", nil, &OpenAPISchema{Type: "object"})
	gen.ApplySchemas()
	// Also inject a non-map route entry into workflows to exercise defensive skipping.
	wfMap := cfg.Workflows["http"].(map[string]any)
	wfMap["routes"] = append(wfMap["routes"].([]any), "non-map-route")

	const authoredResp = `{"description":"Authored item response","content":{"application/json":{"schema":{"type":"object","properties":{"id":{"type":"string","format":"uuid"},"tags":{"type":"array","items":{"type":"string"}},"meta":{"type":"object","nullable":true}},"required":["id"]}}}}`

	for _, method := range []string{"get", "post", "put", "delete", "patch", "options"} {
		contract := fmt.Sprintf(`{"openapi":"3.0.3","paths":{"/items":{%q:{"responses":{"200":%s}}}}}`, method, authoredResp)
		if err := gen.ApplyResponseContract(cfg, []byte(contract)); err != nil {
			t.Fatalf("ApplyResponseContract(%s): %v", method, err)
		}
	}

	// Verify both JSON and YAML HTTP handlers reflect the authored contract.
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		decode  func([]byte, any) error
	}{
		{"json", gen.ServeJSON, json.Unmarshal},
		{"yaml", gen.ServeYAML, yaml.Unmarshal},
	} {
		rec := httptest.NewRecorder()
		tc.handler(rec, httptest.NewRequest(http.MethodGet, "/api/openapi."+tc.name, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", tc.name, rec.Code)
		}
		var spec OpenAPISpec
		if err := tc.decode(rec.Body.Bytes(), &spec); err != nil {
			t.Fatalf("decode %s: %v", tc.name, err)
		}
		for _, method := range []string{"get", "post", "put", "delete", "patch", "options"} {
			op := responseContractOperation(spec.Paths["/items"], method)
			if op == nil || op.Responses["200"] == nil || op.Responses["200"].Description != "Authored item response" {
				t.Fatalf("%s %s missing authored response", tc.name, method)
			}
			schema := op.Responses["200"].Content["application/json"].Schema
			if schema == nil || schema.Properties["meta"] == nil || !schema.Properties["meta"].Nullable {
				t.Fatalf("%s %s missing nullable meta schema", tc.name, method)
			}
		}
	}

	// Concurrent reads via ServeJSON/ServeYAML/GetSpec alongside ApplyResponseContract under -race.
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	contractBytes := []byte(fmt.Sprintf(`{"openapi":"3.0.3","paths":{"/items":{"get":{"responses":{"200":%s}}}}}`, authoredResp))
	for range 4 {
		wg.Add(3)
		go func() {
			defer wg.Done()
			for range 10 {
				if err := gen.ApplyResponseContract(cfg, contractBytes); err != nil {
					errCh <- err
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range 10 {
				rec := httptest.NewRecorder()
				gen.ServeJSON(rec, httptest.NewRequest(http.MethodGet, "/api/openapi.json", nil))
				if rec.Code != http.StatusOK {
					errCh <- fmt.Errorf("ServeJSON status %d", rec.Code)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range 10 {
				rec := httptest.NewRecorder()
				gen.ServeYAML(rec, httptest.NewRequest(http.MethodGet, "/api/openapi.yaml", nil))
				if rec.Code != http.StatusOK {
					errCh <- fmt.Errorf("ServeYAML status %d", rec.Code)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestApplyOpenAPIResponseContract_DirectEdgeCasesAndFiles(t *testing.T) {
	const cfgYAML = `
workflows:
  http:
    routes:
      - method: GET
        path: /health
`
	gen, cfg := buildModuleResponseContractTestGen(t, cfgYAML)
	valid := []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"Healthy"}}}}}}`)

	// Nil spec / nil config rejected without panic.
	if err := ApplyOpenAPIResponseContract(nil, cfg, valid); err == nil {
		t.Fatal("expected error for nil spec")
	}
	if err := ApplyOpenAPIResponseContract(gen.GetSpec(), nil, valid); err == nil {
		t.Fatal("expected error for nil config")
	}
	// Unknown method lookup helper returns nil cleanly.
	if op := responseContractOperation(gen.GetSpec().Paths["/health"], "trace"); op != nil {
		t.Fatalf("expected nil op for unsupported method, got %v", op)
	}

	// Direct byte-slice bounds, UTF-8, and JSON decoder error paths.
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", []byte("")},
		{"invalid_utf8", append(append([]byte(nil), valid...), 0xff)},
		{"oversized", bytes.Repeat([]byte(" "), OpenAPIResponseContractMaxBytes+1)},
		{"truncated_object_key", []byte(`{"openapi":`)},
		{"truncated_object_eof", []byte(`{"openapi":"3.0.3"`)},
		{"truncated_array", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"x","content":{"application/json":{"schema":{"type":"object","required":["a"`)},
		{"unexpected_close_bracket", []byte(`]`)},
		{"unexpected_close_brace", []byte(`}`)},
		{"invalid_array_element", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"x","content":{"application/json":{"schema":{"type":"object","required":[} ]}}}}}}}}`)},
		{"non_object_root", []byte(`[]`)},
		{"trailing_json", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok"}}}}}} {}`)},
		{"duplicate_member", []byte(`{"openapi":"3.0.3","openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok"}}}}}}`)},
		{"wrong_openapi", []byte(`{"openapi":"3.1.0","paths":{"/health":{"get":{"responses":{"200":{"description":"ok"}}}}}}`)},
		{"empty_paths", []byte(`{"openapi":"3.0.3","paths":{}}`)},
		{"unsupported_root_member", []byte(`{"openapi":"3.0.3","paths":{},"components":{}}`)},
		{"query_path", []byte(`{"openapi":"3.0.3","paths":{"/health?x=1":{"get":{"responses":{"200":{"description":"ok"}}}}}}`)},
		{"empty_methods", []byte(`{"openapi":"3.0.3","paths":{"/health":{}}}`)},
		{"unknown_target", []byte(`{"openapi":"3.0.3","paths":{"/missing":{"get":{"responses":{"200":{"description":"ok"}}}}}}`)},
		{"unsupported_op_member", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"summary":"x","responses":{"200":{"description":"ok"}}}}}}`)},
		{"empty_responses", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{}}}}}`)},
		{"wildcard_status", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"2XX":{"description":"ok"}}}}}}`)},
		{"unsupported_response_member", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","headers":{}}}}}}}`)},
		{"empty_description", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":" "}}}}}}`)},
		{"unsupported_media", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"text/plain":{"schema":{"type":"string"}}}}}}}}}`)},
		{"unsupported_media_member", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"string"},"example":"x"}}}}}}}}}`)},
		{"unsupported_schema_type", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"null"}}}}}}}}}`)},
		{"invalid_format_on_bool", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"boolean","format":"uuid"}}}}}}}}}`)},
		{"invalid_nullable", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"string","nullable":"yes"}}}}}}}}}`)},
		{"properties_on_string", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"string","properties":{"a":{"type":"string"}}}}}}}}}}}`)},
		{"invalid_property_schema", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"object","properties":{"a":{"type":"null"}}}}}}}}}}}`)},
		{"required_not_array", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"object","properties":{"a":{"type":"string"}},"required":"a"}}}}}}}}}`)},
		{"required_duplicate", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"object","properties":{"a":{"type":"string"}},"required":["a","a"]}}}}}}}}}`)},
		{"required_undeclared", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"object","properties":{"a":{"type":"string"}},"required":["b"]}}}}}}}}}`)},
		{"array_missing_items", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"array"}}}}}}}}}`)},
		{"items_on_nonarray", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"type":"string","items":{"type":"string"}}}}}}}}}}}`)},
		{"too_deep", []byte(strings.Repeat(`{"x":`, OpenAPIResponseContractMaxDepth+1) + "null" + strings.Repeat("}", OpenAPIResponseContractMaxDepth+1))},
		{"unsupported_schema_member", []byte(`{"openapi":"3.0.3","paths":{"/health":{"get":{"responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"$ref":"#/components/schemas/X"}}}}}}}}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ApplyOpenAPIResponseContract(gen.GetSpec(), cfg, tc.data); err == nil {
				t.Fatalf("expected rejection for %s", tc.name)
			}
		})
	}

	// File helper happy path, missing file, directory, and output aliasing.
	dir := t.TempDir()
	contractPath := filepath.Join(dir, "contract.json")
	if err := os.WriteFile(contractPath, valid, 0600); err != nil {
		t.Fatal(err)
	}
	if err := gen.ApplyResponseContractFile(cfg, contractPath, contractPath); err == nil {
		t.Fatal("expected output alias rejection")
	}
	if err := gen.ApplyResponseContractFile(cfg, dir, ""); err == nil {
		t.Fatal("expected directory input rejection")
	}
	if err := gen.ApplyResponseContractFile(cfg, filepath.Join(dir, "missing.json"), ""); err == nil {
		t.Fatal("expected missing file rejection")
	}
	if err := gen.ApplyResponseContractFile(cfg, contractPath, filepath.Join(dir, "out.json")); err != nil {
		t.Fatalf("ApplyResponseContractFile failed: %v", err)
	}
	if got := gen.GetSpec().Paths["/health"].Get.Responses["200"].Description; got != "Healthy" {
		t.Fatalf("description = %q, want Healthy", got)
	}
}

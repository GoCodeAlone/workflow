package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
)

const responseContractFixture = `# Synthetic extraction input only. No modules, plugins, imports or credentials.
pipelines:
  fixture_early_error:
    trigger:
      type: http
      config:
        path: /fixtures/extract/early-error
        method: POST
    steps:
      - name: source
        type: step.set
        config:
          values:
            outcome: ok
            currency_evidence:
              version: 1
              state: unknown
              code: null
      - name: route
        type: step.conditional
        config:
          field: outcome
          routes:
            error: respond_error
          default: respond_success
      - name: respond_error
        type: step.json_response
        config:
          status: 400
          body:
            error: synthetic_failure
      - name: respond_success
        type: step.json_response
        config:
          status: 200
          body:
            ok: true
            currency_evidence:
              _from: steps.source.currency_evidence
  fixture_call:
    trigger:
      type: http
      config:
        path: /fixtures/extract/workflow-call
        method: POST
    steps:
      - name: delegate
        type: step.workflow_call
        config:
          workflow: fixture_child
          mode: sync
          stop_pipeline: true
  fixture_child:
    steps:
      - name: source
        type: step.set
        config:
          values:
            currency_evidence:
              version: 1
              state: unknown
              code: null
      - name: respond_success
        type: step.json_response
        config:
          status: 200
          body:
            ok: true
            currency_evidence:
              _from: steps.source.currency_evidence
workflows:
  http:
    routes:
      - method: GET
        path: /untouched
        summary: Keep metadata
        tags: [fixture]
        middlewares: [auth]
`

const responseContractSuccess = `{"description":"Authored success","content":{"application/json":{"schema":{"type":"object","properties":{"ok":{"type":"boolean"},"currency_evidence":{"type":"object","nullable":true}},"required":["ok"]}}}}`

func responseContractTestDocument(path, method, status, response string) []byte {
	return []byte(fmt.Sprintf(`{"openapi":"3.0.3","paths":{%q:{%q:{"responses":{%q:%s}}}}}`, path, method, status, response))
}

func responseContractWrite(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func responseContractRun(t *testing.T, fixture string, contract []byte) []byte {
	t.Helper()
	dir := t.TempDir()
	input := responseContractWrite(t, dir, "config.yaml", []byte(fixture))
	output := filepath.Join(dir, "openapi.json")
	args := []string{"-output", output}
	if contract != nil {
		path := responseContractWrite(t, dir, "contract.json", contract)
		args = append(args, "-response-contract", path)
	}
	if err := runAPIExtract(append(args, input)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRunAPIExtractResponseContractSelectedResponses(t *testing.T) {
	baseline := responseContractRun(t, responseContractFixture, nil)
	for _, target := range []struct {
		name, path, status string
	}{
		{"early_error_200", "/fixtures/extract/early-error", "200"},
		{"workflow_call_200", "/fixtures/extract/workflow-call", "200"},
		{"early_error_400", "/fixtures/extract/early-error", "400"},
	} {
		t.Run(target.name, func(t *testing.T) {
			contract := responseContractTestDocument(target.path, "post", target.status, responseContractSuccess)
			actual := responseContractRun(t, responseContractFixture, contract)
			var expected module.OpenAPISpec
			if err := json.Unmarshal(baseline, &expected); err != nil {
				t.Fatal(err)
			}
			var response module.OpenAPIResponse
			if err := json.Unmarshal([]byte(responseContractSuccess), &response); err != nil {
				t.Fatal(err)
			}
			expected.Paths[target.path].Post.Responses[target.status] = &response
			want, err := json.MarshalIndent(&expected, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, '\n')
			if !bytes.Equal(actual, want) {
				t.Fatal("selected response differs or an unselected field changed")
			}
			if again := responseContractRun(t, responseContractFixture, contract); !bytes.Equal(actual, again) {
				t.Fatal("contract output is not deterministic")
			}
		})
	}
}

func TestRunAPIExtractResponseContractNoFlagGolden(t *testing.T) {
	const fixture = "workflows:\n  http:\n    routes:\n      - method: GET\n        path: /untouched\n        summary: Keep metadata\n"
	const golden = "{\n  \"openapi\": \"3.0.3\",\n  \"info\": {\n    \"title\": \"Workflow API\",\n    \"version\": \"1.0.0\"\n  },\n  \"paths\": {\n    \"/untouched\": {\n      \"get\": {\n        \"summary\": \"Keep metadata\",\n        \"operationId\": \"getUntouched\",\n        \"tags\": [\n          \"http\"\n        ],\n        \"responses\": {\n          \"200\": {\n            \"description\": \"Successful response\",\n            \"content\": {\n              \"application/json\": {\n                \"schema\": {\n                  \"type\": \"object\"\n                }\n              }\n            }\n          },\n          \"400\": {\n            \"description\": \"Bad request\"\n          },\n          \"500\": {\n            \"description\": \"Internal server error\"\n          }\n        }\n      }\n    }\n  }\n}\n"
	if actual := responseContractRun(t, fixture, nil); string(actual) != golden {
		t.Fatalf("no-option output changed:\n%s", actual)
	}
}

func TestRunAPIExtractResponseContractRejectsBeforeOutput(t *testing.T) {
	valid := responseContractTestDocument("/fixtures/extract/early-error", "post", "200", responseContractSuccess)
	ambiguous := responseContractFixture + `    # A second declaration of the selected pipeline route.
      - method: POST
        path: /fixtures/extract/early-error
`
	for _, tc := range []struct {
		name     string
		data     []byte
		fixture  string
		repeated bool
	}{
		{name: "malformed", data: []byte("{")},
		{name: "duplicate_root", data: []byte(strings.Replace(string(valid), `"openapi":"3.0.3"`, `"openapi":"3.0.3","openapi":"3.0.3"`, 1))},
		{name: "duplicate_nested", data: []byte(strings.Replace(string(valid), `"nullable":true`, `"nullable":true,"nullable":false`, 1))},
		{name: "reference", data: responseContractTestDocument("/fixtures/extract/early-error", "post", "200", `{"description":"No references","content":{"application/json":{"schema":{"$ref":"https://example.invalid/schema"}}}}`)},
		{name: "unknown_route", data: responseContractTestDocument("/missing", "post", "200", responseContractSuccess)},
		{name: "method_case", data: responseContractTestDocument("/fixtures/extract/early-error", "POST", "200", responseContractSuccess)},
		{name: "unknown_status", data: responseContractTestDocument("/fixtures/extract/early-error", "post", "201", responseContractSuccess)},
		{name: "wildcard_status", data: responseContractTestDocument("/fixtures/extract/early-error", "post", "2XX", responseContractSuccess)},
		{name: "unsupported_media", data: []byte(strings.Replace(string(valid), "application/json", "text/plain", 1))},
		{name: "invalid_utf8", data: append(append([]byte(nil), valid...), 0xff)},
		{name: "wrong_openapi", data: []byte(strings.Replace(string(valid), "3.0.3", "3.1.0", 1))},
		{name: "empty_paths", data: []byte(`{"openapi":"3.0.3","paths":{}}`)},
		{name: "unsupported_root_member", data: []byte(`{"openapi":"3.0.3","paths":{},"components":{}}`)},
		{name: "query_path", data: responseContractTestDocument("/fixtures/extract/early-error?secret=no", "post", "200", responseContractSuccess)},
		{name: "empty_responses", data: []byte(`{"openapi":"3.0.3","paths":{"/fixtures/extract/early-error":{"post":{"responses":{}}}}}`)},
		{name: "unsupported_operation_member", data: []byte(`{"openapi":"3.0.3","paths":{"/fixtures/extract/early-error":{"post":{"summary":"not authored here","responses":{}}}}}`)},
		{name: "empty_description", data: responseContractTestDocument("/fixtures/extract/early-error", "post", "200", `{"description":" "}`)},
		{name: "unsupported_response_member", data: responseContractTestDocument("/fixtures/extract/early-error", "post", "200", `{"description":"invalid","headers":{}}`)},
		{name: "unsupported_media_member", data: responseContractTestDocument("/fixtures/extract/early-error", "post", "200", `{"description":"invalid","content":{"application/json":{"schema":{"type":"string"},"example":"no"}}}`)},
		{name: "unsupported_schema_type", data: responseContractTestDocument("/fixtures/extract/early-error", "post", "200", `{"description":"invalid","content":{"application/json":{"schema":{"type":"null"}}}}`)},
		{name: "invalid_nullable", data: []byte(strings.Replace(string(valid), `"nullable":true`, `"nullable":"true"`, 1))},
		{name: "invalid_format", data: []byte(strings.Replace(string(valid), `"type":"boolean"`, `"type":"boolean","format":"uuid"`, 1))},
		{name: "invalid_properties", data: []byte(strings.Replace(string(valid), `"type":"object","properties"`, `"type":"string","properties"`, 1))},
		{name: "required_not_array", data: []byte(strings.Replace(string(valid), `"required":["ok"]`, `"required":"ok"`, 1))},
		{name: "required_duplicate", data: []byte(strings.Replace(string(valid), `"required":["ok"]`, `"required":["ok","ok"]`, 1))},
		{name: "required_undeclared", data: []byte(strings.Replace(string(valid), `"required":["ok"]`, `"required":["missing"]`, 1))},
		{name: "array_without_items", data: []byte(strings.Replace(string(valid), `"type":"boolean"`, `"type":"array"`, 1))},
		{name: "items_on_nonarray", data: []byte(strings.Replace(string(valid), `"type":"boolean"`, `"type":"boolean","items":{"type":"string"}`, 1))},

		{name: "trailing", data: append(append([]byte(nil), valid...), []byte(" {}")...)},
		{name: "too_deep", data: []byte(strings.Repeat(`{"x":`, responseContractMaxDepth+1) + "null" + strings.Repeat("}", responseContractMaxDepth+1))},
		{name: "too_large", data: []byte(strings.Repeat(" ", responseContractMaxBytes+1))},
		{name: "null_schema", data: responseContractTestDocument("/fixtures/extract/early-error", "post", "200", `{"description":"Null","content":{"application/json":{"schema":null}}}`)},
		{name: "unknown_schema_field", data: []byte(strings.Replace(string(valid), `"nullable":true`, `"nullable":true,"oneOf":[]`, 1))},
		{name: "duplicate_source_route", data: valid, fixture: ambiguous},
		{name: "repeated_flag", data: valid, repeated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, preexisting := range []bool{false, true} {
				dir := t.TempDir()
				fixture := responseContractFixture
				if tc.fixture != "" {
					fixture = tc.fixture
				}
				input := responseContractWrite(t, dir, "config.yaml", []byte(fixture))
				contract := responseContractWrite(t, dir, "contract.json", tc.data)
				output := filepath.Join(dir, "openapi.json")
				const sentinel = "preserve existing output\n"
				if preexisting {
					responseContractWrite(t, dir, "openapi.json", []byte(sentinel))
				}
				args := []string{"-output", output, "-response-contract", contract}
				if tc.repeated {
					args = append(args, "-response-contract", contract)
				}
				if err := runAPIExtract(append(args, input)); err == nil {
					t.Fatal("invalid contract was accepted")
				}
				data, err := os.ReadFile(output)
				if preexisting {
					if err != nil || string(data) != sentinel {
						t.Fatal("rejected contract changed existing output")
					}
				} else if !os.IsNotExist(err) {
					t.Fatal("rejected contract created output")
				}
			}
		})
	}
}

func TestResponseContractValidationDoesNotPartiallyApply(t *testing.T) {
	baseline := responseContractRun(t, responseContractFixture, nil)
	dir := t.TempDir()
	input := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
	cfg, err := config.LoadFromFile(input)
	if err != nil {
		t.Fatal(err)
	}
	var spec module.OpenAPISpec
	if err := json.Unmarshal(baseline, &spec); err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(&spec)
	if err != nil {
		t.Fatal(err)
	}
	contract := fmt.Sprintf(`{"openapi":"3.0.3","paths":{"/fixtures/extract/early-error":{"post":{"responses":{"200":%s}}},"/missing":{"post":{"responses":{"200":%s}}}}}`, responseContractSuccess, responseContractSuccess)
	if err := applyResponseContract(&spec, cfg, []byte(contract)); err == nil {
		t.Fatal("missing target was accepted")
	}
	after, err := json.Marshal(&spec)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("rejected contract partially mutated the spec")
	}
}

func TestRunAPIExtractResponseContractRejectsOutputAlias(t *testing.T) {
	dir := t.TempDir()
	input := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
	original := responseContractTestDocument("/fixtures/extract/early-error", "post", "200", responseContractSuccess)
	path := responseContractWrite(t, dir, "contract.json", original)
	if err := runAPIExtract([]string{"-response-contract", path, "-output", path, input}); err == nil {
		t.Fatal("input/output alias was accepted")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("input/output alias changed authored input")
	}
}

func TestRunAPIExtractResponseContractSupportedMethodsAndSchemas(t *testing.T) {
	for _, method := range []string{"get", "put", "delete", "patch", "options"} {
		t.Run(method, func(t *testing.T) {
			fixture := fmt.Sprintf("workflows:\n  http:\n    routes:\n      - method: %s\n        path: /fixtures/schema\n        summary: Keep metadata\n", strings.ToUpper(method))
			const authored = `{"description":"Authored list","content":{"application/json":{"schema":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string","format":"uuid","description":"identifier"},"count":{"type":"integer","format":"int64"},"ratio":{"type":"number","format":"double"}},"required":["id"]}}}}}`
			data := responseContractRun(t, fixture, responseContractTestDocument("/fixtures/schema", method, "200", authored))
			var spec module.OpenAPISpec
			if err := json.Unmarshal(data, &spec); err != nil {
				t.Fatal(err)
			}
			op := responseContractOperation(spec.Paths["/fixtures/schema"], method)
			if op == nil || op.Summary != "Keep metadata" || op.Responses["200"].Description != "Authored list" {
				t.Fatal("authored response or operation metadata missing")
			}
			var expected module.OpenAPIResponse
			if err := json.Unmarshal([]byte(authored), &expected); err != nil {
				t.Fatal(err)
			}
			want, err := json.Marshal(&expected)
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(op.Responses["200"])
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("supported schema changed: %s", got)
			}
		})
	}
	data := responseContractRun(t, responseContractFixture, responseContractTestDocument("/untouched", "get", "200", `{"description":"No content"}`))
	var spec module.OpenAPISpec
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	response := spec.Paths["/untouched"].Get.Responses["200"]
	if response.Description != "No content" || len(response.Content) != 0 {
		t.Fatal("description-only authored response changed")
	}
}

func TestRunAPIExtractResponseContractInvalidInputFilePreservesOutput(t *testing.T) {
	dir := t.TempDir()
	fixture := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
	output := responseContractWrite(t, dir, "openapi.json", []byte("unchanged"))
	for _, path := range []string{dir, filepath.Join(dir, "missing.json")} {
		if err := runAPIExtract([]string{"-response-contract", path, "-output", output, fixture}); err == nil {
			t.Fatal("invalid input accepted")
		}
		content, err := os.ReadFile(output)
		if err != nil || string(content) != "unchanged" {
			t.Fatal("invalid input changed output")
		}
	}
}

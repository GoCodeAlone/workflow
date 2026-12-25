package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
	"gopkg.in/yaml.v3"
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
	return responseContractRunWithFormat(t, fixture, contract, "json", true)
}

func responseContractRunWithFormat(t *testing.T, fixture string, contract []byte, format string, includeSchemas bool) []byte {
	t.Helper()
	dir := t.TempDir()
	input := responseContractWrite(t, dir, "config.yaml", []byte(fixture))
	ext := "json"
	if format == "yaml" {
		ext = "yaml"
	}
	output := filepath.Join(dir, "openapi."+ext)
	args := []string{
		"extract",
		"-format", format,
		fmt.Sprintf("-include-schemas=%t", includeSchemas),
		"-output", output,
	}
	if contract != nil {
		path := responseContractWrite(t, dir, "contract.json", contract)
		args = append(args, "-response-contract", path)
	}
	if err := runAPI(append(args, input)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func responseContractOperationForTest(path *module.OpenAPIPath, method string) *module.OpenAPIOperation {
	if path == nil {
		return nil
	}
	switch method {
	case "get":
		return path.Get
	case "post":
		return path.Post
	case "put":
		return path.Put
	case "delete":
		return path.Delete
	case "patch":
		return path.Patch
	case "options":
		return path.Options
	}
	return nil
}

// authoredContractEntrypoint invokes a real public entrypoint (exported Go API
// or wfctl CLI in JSON or YAML format) and returns the resulting OpenAPISpec
// and raw encoded document, or an error on rejection.
type authoredContractEntrypoint func(t *testing.T, fixtureYAML string, contract []byte, includeSchemas bool) (*module.OpenAPISpec, []byte, error)

func invokeGoAPIResponseContract(t *testing.T, fixtureYAML string, contract []byte, includeSchemas bool) (*module.OpenAPISpec, []byte, error) {
	t.Helper()
	cfg, err := config.LoadFromString(fixtureYAML)
	if err != nil {
		return nil, nil, err
	}
	apiTitle := extractTitleFromConfig(cfg)
	if apiTitle == "" {
		apiTitle = "Workflow API"
	}
	gen := module.NewOpenAPIGenerator("api-extract", module.OpenAPIGeneratorConfig{
		Title:   apiTitle,
		Version: "1.0.0",
	})
	gen.BuildSpec(cfg.Workflows)
	if len(cfg.Pipelines) > 0 {
		pipelineRoutes := extractPipelineRoutes(cfg.Pipelines, includeSchemas, gen)
		if len(pipelineRoutes) > 0 {
			gen.BuildSpecFromRoutes(appendToExistingSpec(gen, pipelineRoutes))
		}
	}
	if includeSchemas {
		gen.ApplySchemas()
	}
	if contract != nil {
		if err := gen.ApplyResponseContract(cfg, contract); err != nil {
			return nil, nil, err
		}
	}
	spec := gen.GetSpec()
	encoded, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return spec, append(encoded, '\n'), nil
}

func invokeCLIResponseContract(format string) authoredContractEntrypoint {
	return func(t *testing.T, fixtureYAML string, contract []byte, includeSchemas bool) (*module.OpenAPISpec, []byte, error) {
		t.Helper()
		dir := t.TempDir()
		input := responseContractWrite(t, dir, "config.yaml", []byte(fixtureYAML))
		output := filepath.Join(dir, "openapi."+format)
		args := []string{
			"extract",
			"-format", format,
			fmt.Sprintf("-include-schemas=%t", includeSchemas),
			"-output", output,
		}
		if contract != nil {
			path := responseContractWrite(t, dir, "contract.json", contract)
			args = append(args, "-response-contract", path)
		}
		if err := runAPI(append(args, input)); err != nil {
			return nil, nil, err
		}
		data, err := os.ReadFile(output)
		if err != nil {
			return nil, nil, err
		}
		var spec module.OpenAPISpec
		switch format {
		case "yaml":
			if err := yaml.Unmarshal(data, &spec); err != nil {
				return nil, nil, fmt.Errorf("unmarshal yaml spec: %w", err)
			}
		default:
			if err := json.Unmarshal(data, &spec); err != nil {
				return nil, nil, fmt.Errorf("unmarshal json spec: %w", err)
			}
		}
		return &spec, data, nil
	}
}

// runAuthoredResponseContractSuite executes one shared behavioral contract
// across every real supported entrypoint (Go library API, CLI JSON, CLI YAML).
func runAuthoredResponseContractSuite(t *testing.T, invoke authoredContractEntrypoint) {
	t.Helper()

	t.Run("selected-responses-replace-only-targeted-entries", func(t *testing.T) {
		baselineSpec, _, err := invoke(t, responseContractFixture, nil, true)
		if err != nil {
			t.Fatalf("baseline failed: %v", err)
		}
		baselineJSON, err := json.Marshal(baselineSpec)
		if err != nil {
			t.Fatal(err)
		}

		for _, target := range []struct {
			name, path, method, status, authored string
		}{
			{"early_error_200", "/fixtures/extract/early-error", "post", "200", responseContractSuccess},
			{"workflow_call_200", "/fixtures/extract/workflow-call", "post", "200", responseContractSuccess},
			{"early_error_400", "/fixtures/extract/early-error", "post", "400", responseContractSuccess},
			{"workflow_route_description_only", "/untouched", "get", "200", `{"description":"No content"}`},
		} {
			t.Run(target.name, func(t *testing.T) {
				contract := responseContractTestDocument(target.path, target.method, target.status, target.authored)
				actualSpec, actualRaw, err := invoke(t, responseContractFixture, contract, true)
				if err != nil {
					t.Fatalf("contract apply failed: %v", err)
				}

				var expected module.OpenAPISpec
				if err := json.Unmarshal(baselineJSON, &expected); err != nil {
					t.Fatal(err)
				}
				var response module.OpenAPIResponse
				if err := json.Unmarshal([]byte(target.authored), &response); err != nil {
					t.Fatal(err)
				}
				op := responseContractOperationForTest(expected.Paths[target.path], target.method)
				op.Responses[target.status] = &response

				wantCanon, err := json.Marshal(&expected)
				if err != nil {
					t.Fatal(err)
				}
				gotCanon, err := json.Marshal(actualSpec)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(gotCanon, wantCanon) {
					t.Fatalf("selected response differs or an unselected field changed:\ngot:  %s\nwant: %s", gotCanon, wantCanon)
				}

				// Deterministic across repeated invocations.
				_, againRaw, err := invoke(t, responseContractFixture, contract, true)
				if err != nil {
					t.Fatalf("second invocation failed: %v", err)
				}
				if !bytes.Equal(actualRaw, againRaw) {
					t.Fatal("contract output is not deterministic")
				}
			})
		}
	})

	t.Run("include-schemas-false-still-applies-authored-response", func(t *testing.T) {
		contract := responseContractTestDocument("/fixtures/extract/early-error", "post", "200", responseContractSuccess)
		spec, _, err := invoke(t, responseContractFixture, contract, false)
		if err != nil {
			t.Fatalf("include-schemas=false failed: %v", err)
		}
		resp := spec.Paths["/fixtures/extract/early-error"].Post.Responses["200"]
		if resp == nil || resp.Description != "Authored success" {
			t.Fatalf("expected authored response with include-schemas=false, got %+v", resp)
		}
		schema := resp.Content["application/json"].Schema
		if schema == nil || schema.Properties["currency_evidence"] == nil || !schema.Properties["currency_evidence"].Nullable {
			t.Fatalf("expected nullable currency_evidence property, got %+v", schema)
		}
	})

	t.Run("supported-methods-and-schema-features", func(t *testing.T) {
		const authored = `{"description":"Authored list","content":{"application/json":{"schema":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string","format":"uuid","description":"identifier"},"count":{"type":"integer","format":"int64"},"ratio":{"type":"number","format":"double"}},"required":["id"]}}}}}`
		for _, method := range []string{"get", "post", "put", "delete", "patch", "options"} {
			t.Run(method, func(t *testing.T) {
				fixture := fmt.Sprintf("workflows:\n  http:\n    routes:\n      - method: %s\n        path: /fixtures/schema\n        summary: Keep metadata\n", strings.ToUpper(method))
				spec, _, err := invoke(t, fixture, responseContractTestDocument("/fixtures/schema", method, "200", authored), true)
				if err != nil {
					t.Fatalf("%s failed: %v", method, err)
				}
				op := responseContractOperationForTest(spec.Paths["/fixtures/schema"], method)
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
	})

	t.Run("validation-rejections", func(t *testing.T) {
		valid := responseContractTestDocument("/fixtures/extract/early-error", "post", "200", responseContractSuccess)
		ambiguous := responseContractFixture + `    # A second declaration of the selected pipeline route.
      - method: POST
        path: /fixtures/extract/early-error
`
		partialSecondMissing := []byte(fmt.Sprintf(
			`{"openapi":"3.0.3","paths":{"/fixtures/extract/early-error":{"post":{"responses":{"200":%s}}},"/missing":{"post":{"responses":{"200":%s}}}}}`,
			responseContractSuccess, responseContractSuccess,
		))
		for _, tc := range []struct {
			name    string
			data    []byte
			fixture string
		}{
			{name: "empty", data: []byte("")},
			{name: "malformed", data: []byte("{")},
			{name: "duplicate_root", data: []byte(strings.Replace(string(valid), `"openapi":"3.0.3"`, `"openapi":"3.0.3","openapi":"3.0.3"`, 1))},
			{name: "duplicate_nested", data: []byte(strings.Replace(string(valid), `"nullable":true`, `"nullable":true,"nullable":false`, 1))},
			{name: "reference", data: responseContractTestDocument("/fixtures/extract/early-error", "post", "200", `{"description":"No references","content":{"application/json":{"schema":{"$ref":"https://example.invalid/schema"}}}}`)},
			{name: "unknown_route", data: responseContractTestDocument("/missing", "post", "200", responseContractSuccess)},
			{name: "partial_missing_second_route", data: partialSecondMissing},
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
			{name: "too_deep", data: []byte(strings.Repeat(`{"x":`, module.OpenAPIResponseContractMaxDepth+1) + "null" + strings.Repeat("}", module.OpenAPIResponseContractMaxDepth+1))},
			{name: "too_large", data: []byte(strings.Repeat(" ", module.OpenAPIResponseContractMaxBytes+1))},
			{name: "null_schema", data: responseContractTestDocument("/fixtures/extract/early-error", "post", "200", `{"description":"Null","content":{"application/json":{"schema":null}}}`)},
			{name: "unknown_schema_field", data: []byte(strings.Replace(string(valid), `"nullable":true`, `"nullable":true,"oneOf":[]`, 1))},
			{name: "duplicate_source_route", data: valid, fixture: ambiguous},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fixture := responseContractFixture
				if tc.fixture != "" {
					fixture = tc.fixture
				}
				if _, _, err := invoke(t, fixture, tc.data, true); err == nil {
					t.Fatalf("invalid contract %s was accepted", tc.name)
				}
			})
		}
	})
}

func TestAuthoredResponseContract_GoAPI(t *testing.T) {
	runAuthoredResponseContractSuite(t, invokeGoAPIResponseContract)
}

func TestAuthoredResponseContract_CLI_JSON(t *testing.T) {
	runAuthoredResponseContractSuite(t, invokeCLIResponseContract("json"))
}

func TestAuthoredResponseContract_CLI_YAML(t *testing.T) {
	runAuthoredResponseContractSuite(t, invokeCLIResponseContract("yaml"))
}

func TestRunAPIExtractResponseContractNoFlagGolden(t *testing.T) {
	const fixture = "workflows:\n  http:\n    routes:\n      - method: GET\n        path: /untouched\n        summary: Keep metadata\n"
	const golden = "{\n  \"openapi\": \"3.0.3\",\n  \"info\": {\n    \"title\": \"Workflow API\",\n    \"version\": \"1.0.0\"\n  },\n  \"paths\": {\n    \"/untouched\": {\n      \"get\": {\n        \"summary\": \"Keep metadata\",\n        \"operationId\": \"getUntouched\",\n        \"tags\": [\n          \"http\"\n        ],\n        \"responses\": {\n          \"200\": {\n            \"description\": \"Successful response\",\n            \"content\": {\n              \"application/json\": {\n                \"schema\": {\n                  \"type\": \"object\"\n                }\n              }\n            }\n          },\n          \"400\": {\n            \"description\": \"Bad request\"\n          },\n          \"500\": {\n            \"description\": \"Internal server error\"\n          }\n        }\n      }\n    }\n  }\n}\n"
	if actual := responseContractRun(t, fixture, nil); string(actual) != golden {
		t.Fatalf("no-option output changed:\n%s", actual)
	}
}

func TestRunAPIExtractNoFlagMixedRoutesGoldenJSONAndYAML(t *testing.T) {
	const mixedFixture = `workflows:
  http:
    routes:
      - method: GET
        path: /items
        summary: List items
      - method: OPTIONS
        path: /items
        summary: Preflight items
pipelines:
  create_item:
    trigger:
      type: http
      config:
        method: POST
        path: /items
    steps:
      - name: reply
        type: step.json_response
        config:
          status: 200
          body:
            id: "123"
  preflight_widget:
    trigger:
      type: http
      config:
        method: OPTIONS
        path: /widgets
    steps:
      - name: reply
        type: step.json_response
        config:
          status: 200
          body:
            allow: "GET,POST,OPTIONS"
`
	const goldenJSON = `{
  "openapi": "3.0.3",
  "info": {
    "title": "Workflow API",
    "version": "1.0.0"
  },
  "paths": {
    "/items": {
      "get": {
        "summary": "List items",
        "operationId": "getItems",
        "tags": [
          "http"
        ],
        "responses": {
          "200": {
            "description": "Successful response",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object"
                }
              }
            }
          },
          "400": {
            "description": "Bad request"
          },
          "500": {
            "description": "Internal server error"
          }
        }
      },
      "post": {
        "summary": "POST /items (pipeline: create_item)",
        "operationId": "postItems",
        "tags": [
          "pipelines"
        ],
        "requestBody": {
          "required": true,
          "content": {
            "application/json": {
              "schema": {
                "type": "object"
              }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Successful response",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "properties": {
                    "id": {
                      "type": "string"
                    }
                  }
                }
              }
            }
          },
          "400": {
            "description": "Bad request"
          },
          "500": {
            "description": "Internal server error"
          }
        }
      },
      "options": {
        "summary": "Preflight items",
        "operationId": "optionsItems",
        "tags": [
          "http"
        ],
        "responses": {
          "200": {
            "description": "Successful response",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object"
                }
              }
            }
          },
          "400": {
            "description": "Bad request"
          },
          "500": {
            "description": "Internal server error"
          }
        }
      }
    },
    "/widgets": {
      "options": {
        "summary": "OPTIONS /widgets (pipeline: preflight_widget)",
        "operationId": "optionsWidgets",
        "tags": [
          "pipelines"
        ],
        "responses": {
          "200": {
            "description": "Successful response",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "properties": {
                    "allow": {
                      "type": "string"
                    }
                  }
                }
              }
            }
          },
          "400": {
            "description": "Bad request"
          },
          "500": {
            "description": "Internal server error"
          }
        }
      }
    }
  }
}
`
	const goldenYAML = `openapi: 3.0.3
info:
  title: Workflow API
  version: 1.0.0
paths:
  /items:
    get:
      summary: List items
      operationId: getItems
      tags:
        - http
      responses:
        "200":
          description: Successful response
          content:
            application/json:
              schema:
                type: object
        "400":
          description: Bad request
        "500":
          description: Internal server error
    post:
      summary: 'POST /items (pipeline: create_item)'
      operationId: postItems
      tags:
        - pipelines
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
      responses:
        "200":
          description: Successful response
          content:
            application/json:
              schema:
                type: object
                properties:
                  id:
                    type: string
        "400":
          description: Bad request
        "500":
          description: Internal server error
    options:
      summary: Preflight items
      operationId: optionsItems
      tags:
        - http
      responses:
        "200":
          description: Successful response
          content:
            application/json:
              schema:
                type: object
        "400":
          description: Bad request
        "500":
          description: Internal server error
  /widgets:
    options:
      summary: 'OPTIONS /widgets (pipeline: preflight_widget)'
      operationId: optionsWidgets
      tags:
        - pipelines
      responses:
        "200":
          description: Successful response
          content:
            application/json:
              schema:
                type: object
                properties:
                  allow:
                    type: string
        "400":
          description: Bad request
        "500":
          description: Internal server error
`
	if actualJSON := string(responseContractRunWithFormat(t, mixedFixture, nil, "json", true)); actualJSON != goldenJSON {
		t.Fatalf("mixed-route no-flag JSON golden mismatch:\ngot:\n%s\nwant:\n%s", actualJSON, goldenJSON)
	}
	if actualYAML := string(responseContractRunWithFormat(t, mixedFixture, nil, "yaml", true)); actualYAML != goldenYAML {
		t.Fatalf("mixed-route no-flag YAML golden mismatch:\ngot:\n%s\nwant:\n%s", actualYAML, goldenYAML)
	}
}

func TestRunAPIExtractResponseContractRejectsBeforeOutput(t *testing.T) {
	valid := responseContractTestDocument("/fixtures/extract/early-error", "post", "200", responseContractSuccess)
	for _, tc := range []struct {
		name     string
		data     []byte
		repeated bool
		empty    bool
	}{
		{name: "malformed", data: []byte("{")},
		{name: "unknown_route", data: responseContractTestDocument("/missing", "post", "200", responseContractSuccess)},
		{name: "repeated_flag", data: valid, repeated: true},
		{name: "empty_flag", data: valid, empty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, preexisting := range []bool{false, true} {
				dir := t.TempDir()
				input := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
				contract := responseContractWrite(t, dir, "contract.json", tc.data)
				output := filepath.Join(dir, "openapi.json")
				const sentinel = "preserve existing output\n"
				if preexisting {
					responseContractWrite(t, dir, "openapi.json", []byte(sentinel))
				}
				var args []string
				if tc.empty {
					args = []string{"-output", output, "-response-contract", " "}
				} else {
					args = []string{"-output", output, "-response-contract", contract}
					if tc.repeated {
						args = append(args, "-response-contract", contract)
					}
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
	original := responseContractTestDocument("/fixtures/extract/early-error", "post", "200", responseContractSuccess)

	t.Run("same_path", func(t *testing.T) {
		dir := t.TempDir()
		input := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
		path := responseContractWrite(t, dir, "contract.json", original)
		if err := runAPIExtract([]string{"-response-contract", path, "-output", path, input}); err == nil {
			t.Fatal("input/output alias was accepted")
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(original, after) {
			t.Fatal("input/output alias changed authored input")
		}
	})

	t.Run("hardlink", func(t *testing.T) {
		dir := t.TempDir()
		input := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
		contractPath := responseContractWrite(t, dir, "contract.json", original)
		outputPath := filepath.Join(dir, "hardlink.json")
		if err := os.Link(contractPath, outputPath); err != nil {
			t.Fatal(err)
		}
		if err := runAPIExtract([]string{"-response-contract", contractPath, "-output", outputPath, input}); err == nil {
			t.Fatal("hardlink output alias was accepted")
		}
		after, err := os.ReadFile(contractPath)
		if err != nil || !bytes.Equal(original, after) {
			t.Fatal("hardlink output alias changed authored input")
		}
	})

	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		input := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
		contractPath := responseContractWrite(t, dir, "contract.json", original)
		outputPath := filepath.Join(dir, "symlink.json")
		if err := os.Symlink(contractPath, outputPath); err != nil {
			t.Fatal(err)
		}
		if err := runAPIExtract([]string{"-response-contract", contractPath, "-output", outputPath, input}); err == nil {
			t.Fatal("symlink output alias was accepted")
		}
		after, err := os.ReadFile(contractPath)
		if err != nil || !bytes.Equal(original, after) {
			t.Fatal("symlink output alias changed authored input")
		}
	})

	for _, tc := range []struct {
		name        string
		preexisting bool
		replace     func(contractPath, outputPath string) error
	}{
		{
			name: "replaced_with_symlink_between_validation_and_publish",
			replace: func(contractPath, outputPath string) error {
				return os.Symlink(contractPath, outputPath)
			},
		},
		{
			name: "replaced_with_hardlink_between_validation_and_publish",
			replace: func(contractPath, outputPath string) error {
				return os.Link(contractPath, outputPath)
			},
		},
		{
			name:        "existing_file_replaced_with_symlink_between_validation_and_publish",
			preexisting: true,
			replace: func(contractPath, outputPath string) error {
				if err := os.Remove(outputPath); err != nil {
					return err
				}
				return os.Symlink(contractPath, outputPath)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			input := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
			contractPath := responseContractWrite(t, dir, "contract.json", original)
			outputPath := filepath.Join(dir, "openapi.json")
			if tc.preexisting {
				responseContractWrite(t, dir, "openapi.json", []byte("prior output\n"))
			}

			oldHook := beforeAuthoredOutputPublish
			beforeAuthoredOutputPublish = func(out string) error {
				return tc.replace(contractPath, out)
			}
			t.Cleanup(func() { beforeAuthoredOutputPublish = oldHook })

			if err := runAPIExtract([]string{"-response-contract", contractPath, "-output", outputPath, input}); err == nil {
				t.Fatalf("expected deterministic replacement %s to be rejected", tc.name)
			}
			after, err := os.ReadFile(contractPath)
			if err != nil || !bytes.Equal(original, after) {
				t.Fatalf("authored contract was modified on %s", tc.name)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".wfctl-openapi-") {
					t.Fatalf("leftover temp file after rejection: %s", e.Name())
				}
			}
		})
	}
}

func TestRunAPIExtractResponseContractUnsupportedFormatPreservesOutput(t *testing.T) {
	dir := t.TempDir()
	input := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
	contractPath := responseContractWrite(t, dir, "contract.json",
		responseContractTestDocument("/fixtures/extract/early-error", "post", "200", responseContractSuccess))
	outputPath := responseContractWrite(t, dir, "openapi.json", []byte("preserve\n"))
	if err := runAPIExtract([]string{"-format", "xml", "-response-contract", contractPath, "-output", outputPath, input}); err == nil {
		t.Fatal("expected unsupported format to fail")
	}
	got, err := os.ReadFile(outputPath)
	if err != nil || string(got) != "preserve\n" {
		t.Fatalf("unsupported format modified existing output: %q err=%v", got, err)
	}
	if err := runAPIExtract([]string{"-response-contract", contractPath, "-output", filepath.Join(dir, "missing-dir", "openapi.json"), input}); err == nil {
		t.Fatal("expected missing output directory to fail")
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

func TestRunAPIExtractResponseContractStdoutJSONAndYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
	contractPath := responseContractWrite(t, dir, "contract.json",
		responseContractTestDocument("/fixtures/extract/workflow-call", "post", "200", responseContractSuccess))

	for _, format := range []string{"json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			oldStdout := os.Stdout
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			os.Stdout = w
			runErr := runAPI([]string{"extract", "-format", format, "-response-contract", contractPath, cfgPath})
			w.Close()
			os.Stdout = oldStdout
			out, readErr := io.ReadAll(r)
			r.Close()
			if runErr != nil {
				t.Fatalf("runAPI(%s stdout): %v", format, runErr)
			}
			if readErr != nil {
				t.Fatal(readErr)
			}
			var spec module.OpenAPISpec
			if format == "yaml" {
				if err := yaml.Unmarshal(out, &spec); err != nil {
					t.Fatalf("decode yaml stdout: %v", err)
				}
			} else {
				if err := json.Unmarshal(out, &spec); err != nil {
					t.Fatalf("decode json stdout: %v", err)
				}
			}
			resp := spec.Paths["/fixtures/extract/workflow-call"].Post.Responses["200"]
			if resp == nil || resp.Description != "Authored success" {
				t.Fatalf("%s stdout missing authored response: %+v", format, resp)
			}
		})
	}
}

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
)

// This is an authored response subset, not a complete OpenAPI document.
const responseContractMaxBytes = 64 << 10
const responseContractMaxDepth = 32

type responseContractFlag struct {
	path string
	seen bool
}

func (f *responseContractFlag) String() string { return f.path }

func (f *responseContractFlag) Set(path string) error {
	if f.seen || strings.TrimSpace(path) == "" {
		return fmt.Errorf("response-contract must be supplied once with a nonempty file path")
	}
	f.path, f.seen = path, true
	return nil
}

type responseContractReplacement struct {
	operation *module.OpenAPIOperation
	status    string
	response  *module.OpenAPIResponse
}

func applyResponseContractFile(spec *module.OpenAPISpec, cfg *config.WorkflowConfig, path, output string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("response contract: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("response contract: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("response contract must be a regular file")
	}
	if output != "" {
		outInfo, err := os.Stat(output)
		if err == nil && os.SameFile(info, outInfo) {
			return fmt.Errorf("response contract and output must be different files")
		}
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("response contract output: %w", err)
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, responseContractMaxBytes+1))
	if err != nil {
		return fmt.Errorf("response contract: %w", err)
	}
	if len(data) > responseContractMaxBytes || !utf8.Valid(data) {
		return fmt.Errorf("response contract must be UTF-8 JSON of at most %d bytes", responseContractMaxBytes)
	}
	return applyResponseContract(spec, cfg, data)
}

func applyResponseContract(spec *module.OpenAPISpec, cfg *config.WorkflowConfig, data []byte) error {
	if len(data) > responseContractMaxBytes || !utf8.Valid(data) {
		return fmt.Errorf("response contract exceeds its UTF-8 input bound")
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	value, err := responseContractValue(dec, 0)
	if err != nil {
		return fmt.Errorf("response contract: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("response contract: trailing or malformed JSON")
	}
	root, err := responseContractObject(value, "openapi", "paths")
	if err != nil {
		return err
	}
	if root["openapi"] != "3.0.3" {
		return fmt.Errorf("response contract requires openapi 3.0.3")
	}
	paths, ok := root["paths"].(map[string]any)
	if !ok || len(paths) == 0 || spec == nil || cfg == nil {
		return fmt.Errorf("response contract requires paths and an existing generated spec")
	}
	counts := responseContractRouteCounts(cfg)
	var replacements []responseContractReplacement
	for _, path := range responseContractKeys(paths) {
		if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#\r\n") {
			return fmt.Errorf("response contract requires a literal configured path")
		}
		methods, err := responseContractObject(paths[path], "get", "post", "put", "delete", "patch", "options")
		if err != nil || len(methods) == 0 {
			return fmt.Errorf("response contract path requires supported methods")
		}
		for _, method := range responseContractKeys(methods) {
			op := responseContractOperation(spec.Paths[path], method)
			if counts[method+" "+path] != 1 || op == nil {
				return fmt.Errorf("response contract target %s %s is missing or ambiguous", method, path)
			}
			entry, err := responseContractObject(methods[method], "responses")
			if err != nil {
				return err
			}
			responses, ok := entry["responses"].(map[string]any)
			if !ok || len(responses) == 0 {
				return fmt.Errorf("response contract operation requires responses")
			}
			for _, status := range responseContractKeys(responses) {
				if len(status) != 3 || status[0] < '1' || status[0] > '5' ||
					status[1] < '0' || status[1] > '9' || status[2] < '0' || status[2] > '9' ||
					op.Responses[status] == nil {
					return fmt.Errorf("response contract requires an existing exact numeric response status")
				}
				if err := validateResponseContractResponse(responses[status]); err != nil {
					return err
				}
				encoded, err := json.Marshal(responses[status])
				if err != nil {
					return fmt.Errorf("response contract: %w", err)
				}
				var response module.OpenAPIResponse
				if err := json.Unmarshal(encoded, &response); err != nil {
					return fmt.Errorf("response contract: %w", err)
				}
				replacements = append(replacements, responseContractReplacement{op, status, &response})
			}
		}
	}
	// No partial mutation when any declaration fails validation.
	for _, replacement := range replacements {
		replacement.operation.Responses[replacement.status] = replacement.response
	}
	return nil
}

// Token decoding rejects duplicate members before encoding/json can overwrite them.
func responseContractValue(dec *json.Decoder, depth int) (any, error) {
	if depth > responseContractMaxDepth {
		return nil, fmt.Errorf("nesting limit exceeded")
	}
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, fmt.Errorf("object member must be a string")
			}
			if _, exists := object[key]; exists {
				return nil, fmt.Errorf("duplicate JSON member")
			}
			value, err := responseContractValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		if close, err := dec.Token(); err != nil || close != json.Delim('}') {
			return nil, fmt.Errorf("invalid object")
		}
		return object, nil
	case json.Delim('['):
		array := make([]any, 0)
		for dec.More() {
			value, err := responseContractValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		if close, err := dec.Token(); err != nil || close != json.Delim(']') {
			return nil, fmt.Errorf("invalid array")
		}
		return array, nil
	default:
		if _, delimiter := token.(json.Delim); delimiter {
			return nil, fmt.Errorf("unexpected delimiter")
		}
		return token, nil
	}
}

func responseContractObject(value any, allowed ...string) (map[string]any, error) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("response contract requires an object")
	}
	for _, key := range responseContractKeys(object) {
		found := false
		for _, name := range allowed {
			found = found || key == name
		}
		if !found {
			return nil, fmt.Errorf("response contract has unsupported member %q", key)
		}
	}
	return object, nil
}

func responseContractKeys(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func validateResponseContractResponse(value any) error {
	response, err := responseContractObject(value, "description", "content")
	if err != nil {
		return err
	}
	description, ok := response["description"].(string)
	if !ok || strings.TrimSpace(description) == "" {
		return fmt.Errorf("response contract requires a response description")
	}
	if content, exists := response["content"]; exists {
		media, err := responseContractObject(content, "application/json")
		if err != nil || len(media) != 1 {
			return fmt.Errorf("response contract supports application/json content only")
		}
		body, err := responseContractObject(media["application/json"], "schema")
		if err != nil {
			return err
		}
		return validateResponseContractSchema(body["schema"])
	}
	return nil
}

func validateResponseContractSchema(value any) error {
	schema, err := responseContractObject(value, "type", "nullable", "description", "format", "properties", "required", "items")
	if err != nil {
		return err
	}
	kind, ok := schema["type"].(string)
	if !ok || (kind != "object" && kind != "array" && kind != "string" &&
		kind != "number" && kind != "integer" && kind != "boolean") {
		return fmt.Errorf("response contract requires an explicit supported schema type")
	}
	for _, key := range []string{"description", "format"} {
		if value, exists := schema[key]; exists {
			if _, ok := value.(string); !ok || (key == "format" && kind != "string" && kind != "integer" && kind != "number") {
				return fmt.Errorf("response contract has an invalid schema string member")
			}
		}
	}
	if nullable, exists := schema["nullable"]; exists {
		if _, ok := nullable.(bool); !ok {
			return fmt.Errorf("response contract nullable must be boolean")
		}
	}
	properties := map[string]any(nil)
	if raw, exists := schema["properties"]; exists {
		var ok bool
		properties, ok = raw.(map[string]any)
		if !ok || kind != "object" {
			return fmt.Errorf("response contract properties require an object schema")
		}
		for _, key := range responseContractKeys(properties) {
			if err := validateResponseContractSchema(properties[key]); err != nil {
				return err
			}
		}
	}
	if raw, exists := schema["required"]; exists {
		required, ok := raw.([]any)
		if !ok || kind != "object" {
			return fmt.Errorf("response contract required must be an object property list")
		}
		seen := make(map[string]bool)
		for _, value := range required {
			key, ok := value.(string)
			if !ok || seen[key] {
				return fmt.Errorf("response contract required entries must be unique property names")
			}
			if _, exists := properties[key]; !exists {
				return fmt.Errorf("response contract required property is undeclared")
			}
			seen[key] = true
		}
	}
	items, hasItems := schema["items"]
	if kind == "array" {
		if !hasItems {
			return fmt.Errorf("response contract array requires items")
		}
		return validateResponseContractSchema(items)
	}
	if hasItems {
		return fmt.Errorf("response contract items require an array schema")
	}
	return nil
}

func responseContractRouteCounts(cfg *config.WorkflowConfig) map[string]int {
	counts := make(map[string]int)
	for _, raw := range cfg.Workflows {
		workflow, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		routes, _ := workflow["routes"].([]any)
		for _, raw := range routes {
			route, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			method, _ := route["method"].(string)
			path, _ := route["path"].(string)
			if method != "" && path != "" {
				counts[strings.ToLower(method)+" "+path]++
			}
		}
	}
	for name, raw := range cfg.Pipelines {
		if pipeline, ok := raw.(map[string]any); ok {
			if endpoint := parsePipelineEndpoint(name, pipeline, false); endpoint != nil {
				counts[strings.ToLower(endpoint.method)+" "+endpoint.path]++
			}
		}
	}
	return counts
}

func responseContractOperation(path *module.OpenAPIPath, method string) *module.OpenAPIOperation {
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

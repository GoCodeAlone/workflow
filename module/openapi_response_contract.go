package module

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/GoCodeAlone/workflow/config"
)

// OpenAPIResponseContractMaxBytes is the maximum UTF-8 JSON size accepted for
// an authored OpenAPI response contract document (64 KiB).
const OpenAPIResponseContractMaxBytes = 64 << 10

// OpenAPIResponseContractMaxDepth is the maximum JSON value nesting depth
// accepted for an authored OpenAPI response contract document.
const OpenAPIResponseContractMaxDepth = 32

type responseContractReplacement struct {
	operation *OpenAPIOperation
	status    string
	response  *OpenAPIResponse
}

// ApplyResponseContract validates an authored OpenAPI response contract JSON
// document against a copy-on-write snapshot of the generator's current spec
// and atomically swaps the published spec under lock. Existing callers holding
// a *OpenAPISpec returned by GetSpec can safely continue reading or marshaling
// that snapshot concurrently.
func (g *OpenAPIGenerator) ApplyResponseContract(cfg *config.WorkflowConfig, data []byte) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.spec == nil {
		return fmt.Errorf("response contract requires paths and an existing generated spec")
	}
	next := cloneOpenAPISpecForResponseContract(g.spec)
	if err := ApplyOpenAPIResponseContract(next, cfg, data); err != nil {
		return err
	}
	g.spec = next
	return nil
}

// ApplyResponseContractFile reads an authored OpenAPI response contract JSON
// file without holding the generator lock, validates it against a copy-on-write
// snapshot of the generator's current spec, and atomically swaps the published
// spec under lock. When output is non-empty, it also rejects aliasing the
// contract file and output path.
func (g *OpenAPIGenerator) ApplyResponseContractFile(cfg *config.WorkflowConfig, path, output string) error {
	data, info, err := ReadOpenAPIResponseContractFile(path)
	if err != nil {
		return err
	}
	if output != "" {
		if err := ValidateOpenAPIResponseContractOutputPath(info, output); err != nil {
			return err
		}
	}
	return g.ApplyResponseContract(cfg, data)
}

// ReadOpenAPIResponseContractFile opens path without blocking on nonregular
// files, validates that the opened descriptor is a regular file, reads at most
// OpenAPIResponseContractMaxBytes of valid UTF-8, and returns both the bytes
// and the verified file identity from the opened descriptor.
func ReadOpenAPIResponseContractFile(path string) ([]byte, os.FileInfo, error) {
	f, info, err := openRegularResponseContractFile(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, OpenAPIResponseContractMaxBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("response contract: %w", err)
	}
	if len(data) > OpenAPIResponseContractMaxBytes || !utf8.Valid(data) {
		return nil, nil, fmt.Errorf("response contract must be UTF-8 JSON of at most %d bytes", OpenAPIResponseContractMaxBytes)
	}
	return data, info, nil
}

// ValidateOpenAPIResponseContractOutputPath verifies that output does not alias
// the authored contract file (including same path, hardlinks, and symlinks) and
// is not an existing nonregular file.
func ValidateOpenAPIResponseContractOutputPath(contractInfo os.FileInfo, output string) error {
	lstatInfo, err := os.Lstat(output)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("response contract output: %w", err)
	}
	if os.SameFile(contractInfo, lstatInfo) {
		return fmt.Errorf("response contract and output must be different files")
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 {
		targetInfo, statErr := os.Stat(output)
		if statErr == nil {
			if os.SameFile(contractInfo, targetInfo) {
				return fmt.Errorf("response contract and output must be different files")
			}
			if !targetInfo.Mode().IsRegular() {
				return fmt.Errorf("response contract output must be a regular file")
			}
		} else if !os.IsNotExist(statErr) {
			return fmt.Errorf("response contract output: %w", statErr)
		}
		return nil
	}
	if !lstatInfo.Mode().IsRegular() {
		return fmt.Errorf("response contract output must be a regular file")
	}
	return nil
}

// ApplyOpenAPIResponseContractFile reads an authored OpenAPI response contract
// from one regular UTF-8 JSON file (up to OpenAPIResponseContractMaxBytes) and
// atomically replaces only explicitly selected existing responses on spec.
// Like ApplyOpenAPIResponseContract, it mutates spec in place and requires
// external synchronization when spec is shared across goroutines.
func ApplyOpenAPIResponseContractFile(spec *OpenAPISpec, cfg *config.WorkflowConfig, path, output string) error {
	data, info, err := ReadOpenAPIResponseContractFile(path)
	if err != nil {
		return err
	}
	if output != "" {
		if err := ValidateOpenAPIResponseContractOutputPath(info, output); err != nil {
			return err
		}
	}
	return ApplyOpenAPIResponseContract(spec, cfg, data)
}

// ApplyOpenAPIResponseContract validates an authored OpenAPI 3.0.3 response
// contract subset in JSON form and atomically replaces only the explicitly
// selected existing method/path/status responses on spec. All declarations are
// validated before any replacement is applied.
//
// ApplyOpenAPIResponseContract mutates spec in place; callers sharing spec
// across goroutines must synchronize externally (or use
// (*OpenAPIGenerator).ApplyResponseContract, which swaps a copy-on-write
// snapshot under lock).
func ApplyOpenAPIResponseContract(spec *OpenAPISpec, cfg *config.WorkflowConfig, data []byte) error {
	if len(data) > OpenAPIResponseContractMaxBytes || !utf8.Valid(data) {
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
				response, err := parseResponseContractResponse(responses[status])
				if err != nil {
					return err
				}
				replacements = append(replacements, responseContractReplacement{op, status, response})
			}
		}
	}
	// No partial mutation when any declaration fails validation.
	for _, replacement := range replacements {
		replacement.operation.Responses[replacement.status] = replacement.response
	}
	return nil
}

// cloneOpenAPISpecForResponseContract creates a copy-on-write snapshot of src
// with fresh path items, operations, and response maps so replacing response
// entries never mutates any map or struct reachable from an earlier GetSpec
// snapshot.
func cloneOpenAPISpecForResponseContract(src *OpenAPISpec) *OpenAPISpec {
	cp := *src
	if src.Paths != nil {
		cp.Paths = make(map[string]*OpenAPIPath, len(src.Paths))
		for path, item := range src.Paths {
			if item == nil {
				cp.Paths[path] = nil
				continue
			}
			itemCopy := &OpenAPIPath{
				Get:     cloneOpenAPIOperationForResponseContract(item.Get),
				Post:    cloneOpenAPIOperationForResponseContract(item.Post),
				Put:     cloneOpenAPIOperationForResponseContract(item.Put),
				Delete:  cloneOpenAPIOperationForResponseContract(item.Delete),
				Patch:   cloneOpenAPIOperationForResponseContract(item.Patch),
				Options: cloneOpenAPIOperationForResponseContract(item.Options),
			}
			cp.Paths[path] = itemCopy
		}
	}
	return &cp
}

func cloneOpenAPIOperationForResponseContract(src *OpenAPIOperation) *OpenAPIOperation {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Responses != nil {
		cp.Responses = make(map[string]*OpenAPIResponse, len(src.Responses))
		for status, resp := range src.Responses {
			cp.Responses[status] = resp
		}
	}
	return &cp
}

// Token decoding rejects duplicate members before encoding/json can overwrite them.
func responseContractValue(dec *json.Decoder, depth int) (any, error) {
	if depth > OpenAPIResponseContractMaxDepth {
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
			key, _ := keyToken.(string)
			if _, exists := object[key]; exists {
				return nil, fmt.Errorf("duplicate JSON member")
			}
			value, err := responseContractValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		if _, err := dec.Token(); err != nil {
			return nil, fmt.Errorf("invalid object: %w", err)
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
		if _, err := dec.Token(); err != nil {
			return nil, fmt.Errorf("invalid array: %w", err)
		}
		return array, nil
	default:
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

func parseResponseContractResponse(value any) (*OpenAPIResponse, error) {
	response, err := responseContractObject(value, "description", "content")
	if err != nil {
		return nil, err
	}
	description, ok := response["description"].(string)
	if !ok || strings.TrimSpace(description) == "" {
		return nil, fmt.Errorf("response contract requires a response description")
	}
	out := &OpenAPIResponse{Description: description}
	if content, exists := response["content"]; exists {
		media, err := responseContractObject(content, "application/json")
		if err != nil || len(media) != 1 {
			return nil, fmt.Errorf("response contract supports application/json content only")
		}
		body, err := responseContractObject(media["application/json"], "schema")
		if err != nil {
			return nil, err
		}
		schema, err := parseResponseContractSchema(body["schema"])
		if err != nil {
			return nil, err
		}
		out.Content = map[string]*OpenAPIMediaType{
			"application/json": {Schema: schema},
		}
	}
	return out, nil
}

func parseResponseContractSchema(value any) (*OpenAPISchema, error) {
	schema, err := responseContractObject(value, "type", "nullable", "description", "format", "properties", "required", "items")
	if err != nil {
		return nil, err
	}
	kind, ok := schema["type"].(string)
	if !ok || (kind != "object" && kind != "array" && kind != "string" &&
		kind != "number" && kind != "integer" && kind != "boolean") {
		return nil, fmt.Errorf("response contract requires an explicit supported schema type")
	}
	out := &OpenAPISchema{Type: kind}
	for _, key := range []string{"description", "format"} {
		if val, exists := schema[key]; exists {
			str, ok := val.(string)
			if !ok || (key == "format" && kind != "string" && kind != "integer" && kind != "number") {
				return nil, fmt.Errorf("response contract has an invalid schema string member")
			}
			if key == "description" {
				out.Description = str
			} else {
				out.Format = str
			}
		}
	}
	if nullable, exists := schema["nullable"]; exists {
		b, ok := nullable.(bool)
		if !ok {
			return nil, fmt.Errorf("response contract nullable must be boolean")
		}
		out.Nullable = b
	}
	properties := map[string]any(nil)
	if raw, exists := schema["properties"]; exists {
		var ok bool
		properties, ok = raw.(map[string]any)
		if !ok || kind != "object" {
			return nil, fmt.Errorf("response contract properties require an object schema")
		}
		out.Properties = make(map[string]*OpenAPISchema, len(properties))
		for _, key := range responseContractKeys(properties) {
			propSchema, err := parseResponseContractSchema(properties[key])
			if err != nil {
				return nil, err
			}
			out.Properties[key] = propSchema
		}
	}
	if raw, exists := schema["required"]; exists {
		required, ok := raw.([]any)
		if !ok || kind != "object" {
			return nil, fmt.Errorf("response contract required must be an object property list")
		}
		seen := make(map[string]bool, len(required))
		out.Required = make([]string, 0, len(required))
		for _, val := range required {
			key, ok := val.(string)
			if !ok || seen[key] {
				return nil, fmt.Errorf("response contract required entries must be unique property names")
			}
			if _, exists := properties[key]; !exists {
				return nil, fmt.Errorf("response contract required property is undeclared")
			}
			seen[key] = true
			out.Required = append(out.Required, key)
		}
	}
	items, hasItems := schema["items"]
	if kind == "array" {
		if !hasItems {
			return nil, fmt.Errorf("response contract array requires items")
		}
		itemSchema, err := parseResponseContractSchema(items)
		if err != nil {
			return nil, err
		}
		out.Items = itemSchema
		return out, nil
	}
	if hasItems {
		return nil, fmt.Errorf("response contract items require an array schema")
	}
	return out, nil
}

func responseContractRouteCounts(cfg *config.WorkflowConfig) map[string]int {
	counts := make(map[string]int)
	for _, raw := range cfg.Workflows {
		workflow, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		routes, _ := workflow["routes"].([]any)
		for _, rawRoute := range routes {
			route, ok := rawRoute.(map[string]any)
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
	for _, raw := range cfg.Pipelines {
		pipeline, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		triggerMap, ok := pipeline["trigger"].(map[string]any)
		if !ok {
			continue
		}
		if triggerType, _ := triggerMap["type"].(string); triggerType != "http" {
			continue
		}
		triggerCfg, ok := triggerMap["config"].(map[string]any)
		if !ok {
			continue
		}
		method, _ := triggerCfg["method"].(string)
		path, _ := triggerCfg["path"].(string)
		if method != "" && path != "" {
			counts[strings.ToLower(method)+" "+path]++
		}
	}
	return counts
}

func responseContractOperation(path *OpenAPIPath, method string) *OpenAPIOperation {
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

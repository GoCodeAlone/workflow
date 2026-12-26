package module

import "net/http"

// cqrsRequestPipeline snapshots a configured route for one request before
// the execution tracker can suspend it on storage I/O. A fresh metadata map
// preserves the existing CQRS contract: only the reserved HTTP metadata is
// seeded here, and Pipeline.Execute gives enclosing context values priority.
// The registered pipeline and its metadata are never mutated. Configured
// steps and other immutable pipeline settings remain shared.
func cqrsRequestPipeline(pipeline *Pipeline, w http.ResponseWriter, r *http.Request) *Pipeline {
	request := *pipeline
	request.Metadata = map[string]any{
		"_http_request":         r,
		"_http_response_writer": w,
	}
	if request.RoutePattern != "" {
		request.Metadata["_route_pattern"] = request.RoutePattern
	}
	return &request
}

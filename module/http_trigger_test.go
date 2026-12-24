package module

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/interfaces"
)

type httpBodyReadSpy struct {
	io.Reader
	readBytes int
}

func (s *httpBodyReadSpy) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	s.readBytes += n
	return n, err
}

func (s *httpBodyReadSpy) Close() error { return nil }

func bodyLimitTriggerConfig(t *testing.T, limit any) (*HTTPTrigger, *MockWorkflowEngine, error) {
	t.Helper()
	app := NewMockApplication()
	router := NewMockHTTPRouter("body-limit-router")
	engine := NewMockWorkflowEngine()
	if err := app.RegisterService("httpRouter", router); err != nil {
		t.Fatal(err)
	}
	if err := app.RegisterService("workflowEngine", engine); err != nil {
		t.Fatal(err)
	}
	trigger := NewHTTPTrigger()
	err := trigger.Configure(app, map[string]any{"routes": []any{map[string]any{
		"path": "/webhook", "method": "POST", "workflow": "pipeline:webhook", "action": "execute", "max_body_bytes": limit,
	}}})
	return trigger, engine, err
}

func TestHTTPTriggerBodyLimitBeforePipeline(t *testing.T) {
	for _, knownLength := range []bool{false, true} {
		t.Run(fmt.Sprint(knownLength), func(t *testing.T) {
			trigger, engine, err := bodyLimitTriggerConfig(t, int64(8))
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/webhook", nil)
			body := &httpBodyReadSpy{Reader: strings.NewReader(strings.Repeat("x", 64))}
			req.Body = body
			req.ContentLength = -1
			if knownLength {
				req.ContentLength = 64
			}
			w := httptest.NewRecorder()
			trigger.createHandler(trigger.routes[0]).Handle(w, req)
			if w.Code != http.StatusRequestEntityTooLarge || len(engine.triggeredWorkflows) != 0 {
				t.Fatalf("oversized body reached the pipeline: status=%d invocations=%d", w.Code, len(engine.triggeredWorkflows))
			}
			if body.readBytes > 9 {
				t.Fatalf("first trigger read was unbounded: read %d bytes for cap 8", body.readBytes)
			}
		})
	}
}

func TestHTTPTriggerBodyLimitBoundaries(t *testing.T) {
	const limit = 1 << 20
	for _, size := range []int{0, limit, limit + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			trigger, engine, err := bodyLimitTriggerConfig(t, float64(limit))
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(strings.Repeat(" ", size)))
			w := httptest.NewRecorder()
			trigger.createHandler(trigger.routes[0]).Handle(w, req)
			if size > limit {
				if w.Code != http.StatusRequestEntityTooLarge || len(engine.triggeredWorkflows) != 0 {
					t.Fatalf("oversized body was not rejected before execution: status=%d invocations=%d", w.Code, len(engine.triggeredWorkflows))
				}
			} else if w.Code != http.StatusAccepted || len(engine.triggeredWorkflows) != 1 {
				t.Fatalf("bounded body did not execute once: status=%d invocations=%d", w.Code, len(engine.triggeredWorkflows))
			}
		})
	}
}

func TestHTTPTriggerBodyLimitRejectsInvalidConfig(t *testing.T) {
	for _, value := range []any{nil, 0, -1, 1.5, math.NaN(), math.Inf(1), math.Exp2(63), "8", true} {
		t.Run(fmt.Sprintf("%T/%v", value, value), func(t *testing.T) {
			if _, _, err := bodyLimitTriggerConfig(t, value); err == nil {
				t.Fatalf("invalid max_body_bytes %v was silently ignored", value)
			}
		})
	}
}

// TestHTTPTrigger tests the HTTP trigger functionality
func TestHTTPTrigger(t *testing.T) {
	// Create a mock application
	app := NewMockApplication()

	// Create a mock HTTP router
	router := NewMockHTTPRouter("test-router")
	if err := app.RegisterService("httpRouter", router); err != nil {
		t.Fatalf("Failed to register HTTP router: %v", err)
	}

	// Create a mock workflow engine
	engine := NewMockWorkflowEngine()
	if err := app.RegisterService("workflowEngine", engine); err != nil {
		t.Fatalf("Failed to register workflow engine: %v", err)
	}

	// Create the HTTP trigger
	trigger := NewHTTPTrigger()
	if trigger.Name() != HTTPTriggerName {
		t.Errorf("Expected name '%s', got '%s'", HTTPTriggerName, trigger.Name())
	}
	app.RegisterModule(trigger)

	// Configure the trigger
	config := map[string]any{
		"routes": []any{
			map[string]any{
				"path":     "/api/workflows/test",
				"method":   "POST",
				"workflow": "test-workflow",
				"action":   "test-action",
				"params": map[string]any{
					"static_param": "static_value",
				},
			},
		},
	}

	err := trigger.Configure(app, config)
	if err != nil {
		t.Fatalf("Failed to configure trigger: %v", err)
	}

	// Start the trigger
	err = trigger.Start(context.Background())
	if err != nil {
		t.Fatalf("Failed to start trigger: %v", err)
	}

	// Verify the route was added to the router by checking the registered routes
	// No need to cast router since it's already a *MockHTTPRouter
	if len(router.routes) != 1 {
		t.Fatalf("Expected 1 registered route, got %d", len(router.routes))
	}

	routeKey := "POST /api/workflows/test"
	handler, exists := router.routes[routeKey]
	if !exists {
		t.Fatalf("Expected route '%s' to be registered", routeKey)
	}

	// Create a test request
	req := httptest.NewRequest("POST", "/api/workflows/test?query_param=query_value", strings.NewReader(""))
	w := httptest.NewRecorder()

	// Call the handler directly
	handler.Handle(w, req)

	// Verify the workflow was triggered
	if len(engine.triggeredWorkflows) != 1 {
		t.Fatalf("Expected 1 triggered workflow, got %d", len(engine.triggeredWorkflows))
	}

	workflow := engine.triggeredWorkflows[0]
	if workflow.WorkflowType != "test-workflow" {
		t.Errorf("Expected workflow type 'test-workflow', got '%s'", workflow.WorkflowType)
	}
	if workflow.Action != "test-action" {
		t.Errorf("Expected action 'test-action', got '%s'", workflow.Action)
	}

	// Check that parameters were passed correctly
	if workflow.Data["static_param"] != "static_value" {
		t.Errorf("Expected static_param 'static_value', got '%v'", workflow.Data["static_param"])
	}
	if workflow.Data["query_param"] != "query_value" {
		t.Errorf("Expected query_param 'query_value', got '%v'", workflow.Data["query_param"])
	}

	// Test stopping the trigger
	err = trigger.Stop(context.Background())
	if err != nil {
		t.Fatalf("Failed to stop trigger: %v", err)
	}
}

func TestHTTPTrigger_IncludeRawBodyExposesWebhookPayload(t *testing.T) {
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	if err := app.RegisterService("httpRouter", router); err != nil {
		t.Fatalf("RegisterService(httpRouter): %v", err)
	}
	engine := NewMockWorkflowEngine()
	if err := app.RegisterService("workflowEngine", engine); err != nil {
		t.Fatalf("RegisterService(workflowEngine): %v", err)
	}

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)

	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":             "/webhooks/stripe",
				"method":           "POST",
				"workflow":         "stripe-webhook",
				"action":           "execute",
				"include_raw_body": true,
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handler := router.routes["POST /webhooks/stripe"]
	if handler == nil {
		t.Fatal("handler not registered")
	}

	rawBody := `{"id":"evt_test","type":"checkout.session.completed"}`
	req := httptest.NewRequest("POST", "/webhooks/stripe", strings.NewReader(rawBody))
	req.Header.Set("Stripe-Signature", "t=123,v1=sig")
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	if len(engine.triggeredWorkflows) != 1 {
		t.Fatalf("Expected 1 triggered workflow, got %d", len(engine.triggeredWorkflows))
	}
	data := engine.triggeredWorkflows[0].Data
	if got := data["request_body"]; got != rawBody {
		t.Fatalf("request_body = %v, want %s", got, rawBody)
	}
	if got := data["stripe_signature"]; got != "t=123,v1=sig" {
		t.Fatalf("stripe_signature = %v", got)
	}
	if got := data["webhook_signature"]; got != "t=123,v1=sig" {
		t.Fatalf("webhook_signature = %v", got)
	}
	body, ok := data["body"].(map[string]any)
	if !ok || body["id"] != "evt_test" {
		t.Fatalf("body = %v, want parsed webhook JSON", data["body"])
	}
}

func TestHTTPTrigger_RawRequestSourceCustody(t *testing.T) {
	for _, tc := range []struct {
		name       string
		raw        string
		nilBody    bool
		parsed     bool
		signatures bool
		optIn      bool
	}{
		{name: "exact JSON and signed headers", raw: " { \"id\": \"evt_test\" }\n", parsed: true, signatures: true, optIn: true},
		{name: "empty body and absent headers", optIn: true},
		{name: "nil body and absent headers", nilBody: true, optIn: true},
		{name: "non-JSON body with signature", raw: "opaque signed data\n", signatures: true, optIn: true},
		{name: "non-opt-in keeps parameter behavior", raw: `{"id":"evt_test"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := NewMockApplication()
			router := NewStandardHTTPRouter("source-custody-router")
			engine := NewMockWorkflowEngine()
			if err := app.RegisterService("httpRouter", router); err != nil {
				t.Fatal(err)
			}
			if err := app.RegisterService("workflowEngine", engine); err != nil {
				t.Fatal(err)
			}
			trigger := NewHTTPTrigger()
			// All three parameter sources collide with request-owned fields.
			cfg := map[string]any{"routes": []any{map[string]any{
				"path": "/webhook/{request_body}", "method": "POST", "workflow": "pipeline:test", "action": "execute",
				"include_raw_body": tc.optIn,
				"params": map[string]any{
					"request_body": "static-body", "request_method": "DELETE", "request_uri": "/static",
					"method": "DELETE", "path": "/static", "body": "static-json",
					"Stripe-Signature": "static-signature", "STRIPE-SIGNATURE": "static-uppercase",
					"stripe_signature": "static-signature", "webhook_signature": "static-signature",
					"Paypal-Transmission-Sig": "static-paypal", "paypal_transmission_sig": "static-paypal",
					"paypal_transmission_time": "static-time", "unrelated": "static-ok",
				},
			}}}
			if err := trigger.Configure(app, cfg); err != nil {
				t.Fatal(err)
			}
			if err := trigger.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := router.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer trigger.Stop(context.Background())
			defer router.Stop(context.Background())
			req := httptest.NewRequest(http.MethodPost,
				"/webhook/path-spoof?request_body=query-body&request_method=PATCH&request_uri=%2Fquery&body=query-json&stripe_signature=query-signature&paypal_auth_algo=query-algo",
				strings.NewReader(tc.raw))
			if tc.nilBody {
				req.Body = nil
			}
			if tc.signatures {
				req.Header.Set("Stripe-Signature", "actual-stripe")
				req.Header.Set("Paypal-Transmission-Sig", "actual-paypal")
			}
			req.Header.Set("X-Unrelated-Secret", "not-a-pipeline-field")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusAccepted || len(engine.triggeredWorkflows) != 1 {
				t.Fatalf("registered route status=%d invocations=%d", w.Code, len(engine.triggeredWorkflows))
			}
			data := engine.triggeredWorkflows[0].Data
			if data["unrelated"] != "static-ok" {
				t.Fatal("unrelated parameter lost")
			}
			if _, ok := data["X-Unrelated-Secret"]; ok {
				t.Fatal("unexpected blanket header exposure")
			}
			if !tc.optIn {
				if data["request_body"] != "static-body" || data["request_method"] != "DELETE" || data["body"] != "static-json" {
					t.Fatal("ordinary non-raw route parameter semantics changed")
				}
				return
			}
			for key, want := range map[string]string{"request_body": tc.raw, "request_method": http.MethodPost, "request_uri": req.URL.RequestURI(), "method": http.MethodPost, "path": req.URL.Path} {
				if got := data[key]; got != want {
					t.Errorf("owned %s=%#v want %q", key, got, want)
				}
			}
			if tc.parsed {
				if got, ok := data["body"].(map[string]any); !ok || got["id"] != "evt_test" {
					t.Errorf("parsed actual body=%#v", data["body"])
				}
			} else if _, ok := data["body"]; ok {
				t.Error("absent/invalid JSON became parameter-supplied body")
			}
			for _, field := range []string{"Stripe-Signature", "stripe_signature", "webhook_signature", "Paypal-Transmission-Sig", "paypal_transmission_sig"} {
				value, exists := data[field]
				if tc.signatures {
					want := "actual-stripe"
					if strings.Contains(strings.ToLower(field), "paypal") {
						want = "actual-paypal"
					}
					if value != want {
						t.Errorf("%s=%v, want actual header", field, value)
					}
				} else if exists {
					t.Errorf("absent genuine %s became parameter-supplied signature", field)
				}
			}
			for _, field := range []string{"STRIPE-SIGNATURE", "paypal_transmission_time", "paypal_auth_algo"} {
				if _, ok := data[field]; ok {
					t.Errorf("spoofed alias %s survived", field)
				}
			}
		})
	}
}

func TestHTTPTrigger_RawBodyAbsentByDefault(t *testing.T) {
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	if err := app.RegisterService("httpRouter", router); err != nil {
		t.Fatalf("RegisterService(httpRouter): %v", err)
	}
	engine := NewMockWorkflowEngine()
	if err := app.RegisterService("workflowEngine", engine); err != nil {
		t.Fatalf("RegisterService(workflowEngine): %v", err)
	}

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)

	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":     "/api/items",
				"method":   "POST",
				"workflow": "items",
				"action":   "execute",
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handler := router.routes["POST /api/items"]
	if handler == nil {
		t.Fatal("handler not registered")
	}
	req := httptest.NewRequest("POST", "/api/items", strings.NewReader(`{"name":"gift"}`))
	req.Header.Set("Stripe-Signature", "t=123,v1=sig")
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	if len(engine.triggeredWorkflows) != 1 {
		t.Fatalf("Expected 1 triggered workflow, got %d", len(engine.triggeredWorkflows))
	}
	data := engine.triggeredWorkflows[0].Data
	if _, ok := data["request_body"]; ok {
		t.Fatalf("request_body should be absent by default: %v", data)
	}
	if _, ok := data["stripe_signature"]; ok {
		t.Fatalf("stripe_signature should be absent by default: %v", data)
	}
	if _, ok := data["body"].(map[string]any); !ok {
		t.Fatalf("body should still be parsed by default: %v", data["body"])
	}
}

func TestHTTPTrigger_IncludeRawBodyPrecedesLegacyRawBody(t *testing.T) {
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	if err := app.RegisterService("httpRouter", router); err != nil {
		t.Fatalf("RegisterService(httpRouter): %v", err)
	}
	engine := NewMockWorkflowEngine()
	if err := app.RegisterService("workflowEngine", engine); err != nil {
		t.Fatalf("RegisterService(workflowEngine): %v", err)
	}

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)

	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":             "/webhooks/legacy",
				"method":           "POST",
				"workflow":         "legacy-webhook",
				"action":           "execute",
				"include_raw_body": false,
				"raw_body":         true,
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handler := router.routes["POST /webhooks/legacy"]
	if handler == nil {
		t.Fatal("handler not registered")
	}
	req := httptest.NewRequest("POST", "/webhooks/legacy", strings.NewReader(`{"id":"evt_test"}`))
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	if len(engine.triggeredWorkflows) != 1 {
		t.Fatalf("Expected 1 triggered workflow, got %d", len(engine.triggeredWorkflows))
	}
	if _, ok := engine.triggeredWorkflows[0].Data["request_body"]; ok {
		t.Fatalf("include_raw_body=false should override raw_body=true: %v", engine.triggeredWorkflows[0].Data)
	}
}

// MockHTTPRouter is a simple mock HTTP router for testing
type MockHTTPRouter struct {
	name   string
	routes map[string]HTTPHandler
}

// NewMockHTTPRouter creates a new mock HTTP router
func NewMockHTTPRouter(name string) *MockHTTPRouter {
	return &MockHTTPRouter{
		name:   name,
		routes: make(map[string]HTTPHandler),
	}
}

func (r *MockHTTPRouter) Name() string {
	return r.name
}

func (r *MockHTTPRouter) AddRoute(method, path string, handler HTTPHandler) {
	key := method + " " + path
	r.routes[key] = handler
}

func (r *MockHTTPRouter) Init(registry modular.ServiceRegistry) error {
	registry[r.name] = r
	return nil
}

func (r *MockHTTPRouter) Configure(app modular.Application, config map[string]any) error {
	return nil
}

func (r *MockHTTPRouter) Start(ctx context.Context) error {
	return nil
}

func (r *MockHTTPRouter) Stop(ctx context.Context) error {
	return nil
}

// responseWritingEngine is a mock WorkflowEngine that writes an HTTP response
// via the ResponseWriter injected into the context, simulating a pipeline
// that contains a step.json_response step.
type responseWritingEngine struct {
	statusCode int
	body       string
}

func (e *responseWritingEngine) TriggerWorkflow(ctx context.Context, workflowType, action string, data map[string]any) error {
	rw, ok := ctx.Value(HTTPResponseWriterContextKey).(http.ResponseWriter)
	if !ok {
		return nil
	}
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(e.statusCode)
	_, _ = rw.Write([]byte(e.body))
	return nil
}

// TestHTTPTrigger_ResponsePassthrough verifies that when a pipeline step writes
// an HTTP response via the injected ResponseWriter, the HTTP trigger does not
// overwrite it with the generic "workflow triggered" fallback.
func TestHTTPTrigger_ResponsePassthrough(t *testing.T) {
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	_ = app.RegisterService("httpRouter", router)

	engine := &responseWritingEngine{statusCode: 201, body: `{"id":"new-123"}`}
	_ = app.RegisterService("workflowEngine", engine)

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)

	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":     "/api/items",
				"method":   "POST",
				"workflow": "create-item",
				"action":   "execute",
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handler := router.routes["POST /api/items"]
	if handler == nil {
		t.Fatal("handler not registered")
	}

	req := httptest.NewRequest("POST", "/api/items", strings.NewReader(""))
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	resp := w.Result()
	if resp.StatusCode != 201 {
		t.Errorf("expected 201 from pipeline, got %d", resp.StatusCode)
	}
	if !strings.Contains(w.Body.String(), "new-123") {
		t.Errorf("expected pipeline body, got %q", w.Body.String())
	}
}

// TestHTTPTrigger_FallbackResponse verifies that when no pipeline step writes
// an HTTP response, the trigger falls back to the generic accepted response.
func TestHTTPTrigger_FallbackResponse(t *testing.T) {
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	_ = app.RegisterService("httpRouter", router)

	// Standard mock engine — does not write to the response writer.
	engine := NewMockWorkflowEngine()
	_ = app.RegisterService("workflowEngine", engine)

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)

	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":     "/api/items",
				"method":   "POST",
				"workflow": "fire-and-forget",
				"action":   "execute",
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handler := router.routes["POST /api/items"]
	req := httptest.NewRequest("POST", "/api/items", strings.NewReader(""))
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	resp := w.Result()
	if resp.StatusCode != 202 {
		t.Errorf("expected fallback 202, got %d", resp.StatusCode)
	}
	if !strings.Contains(w.Body.String(), "workflow triggered") {
		t.Errorf("expected fallback body, got %q", w.Body.String())
	}
}

// TestHTTPTrigger_ResponseWriterInContext verifies that the HTTP response writer
// is correctly threaded through the Go context to the workflow engine.
func TestHTTPTrigger_ResponseWriterInContext(t *testing.T) {
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	_ = app.RegisterService("httpRouter", router)

	var capturedCtx context.Context
	captureEngine := &captureContextEngine{capture: &capturedCtx}
	_ = app.RegisterService("workflowEngine", captureEngine)

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)

	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":     "/test",
				"method":   "GET",
				"workflow": "test-wf",
				"action":   "execute",
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handler := router.routes["GET /test"]
	req := httptest.NewRequest("GET", "/test", nil)
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	if capturedCtx == nil {
		t.Fatal("context was not captured by engine")
	}
	if capturedCtx.Value(HTTPResponseWriterContextKey) == nil {
		t.Error("HTTPResponseWriterContextKey not present in context passed to TriggerWorkflow")
	}
}

// captureContextEngine captures the context passed to TriggerWorkflow for inspection.
type captureContextEngine struct {
	capture *context.Context
}

func (e *captureContextEngine) TriggerWorkflow(ctx context.Context, _ string, _ string, _ map[string]any) error {
	*e.capture = ctx
	return nil
}

// pipelineContextResultEngine is a mock WorkflowEngine that simulates a pipeline
// setting response_status/response_body/response_headers in result.Current
// without writing directly to the HTTP response writer. It populates the
// PipelineResultHolder stored in the context, the way the real engine does.
type pipelineContextResultEngine struct {
	result map[string]any
}

func (e *pipelineContextResultEngine) TriggerWorkflow(ctx context.Context, _ string, _ string, _ map[string]any) error {
	if holder, ok := ctx.Value(PipelineResultContextKey).(*PipelineResultHolder); ok && holder != nil {
		holder.Set(e.result)
	}
	return nil
}

// TestHTTPTrigger_PipelineContextResponse verifies that when a pipeline step
// sets response_status/response_body/response_headers in result.Current without
// writing to the HTTP response writer, the trigger uses those values instead of
// the generic 202 fallback.
func TestHTTPTrigger_PipelineContextResponse(t *testing.T) {
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	_ = app.RegisterService("httpRouter", router)

	engine := &pipelineContextResultEngine{result: map[string]any{
		"response_status": 403,
		"response_body":   `{"error":"forbidden"}`,
		"response_headers": map[string]any{
			"Content-Type": "application/json",
		},
	}}
	_ = app.RegisterService("workflowEngine", engine)

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)

	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":     "/api/secure",
				"method":   "GET",
				"workflow": "secure-workflow",
				"action":   "execute",
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handler := router.routes["GET /api/secure"]
	if handler == nil {
		t.Fatal("handler not registered")
	}

	req := httptest.NewRequest("GET", "/api/secure", nil)
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	resp := w.Result()
	if resp.StatusCode != 403 {
		t.Errorf("expected 403 from pipeline context, got %d", resp.StatusCode)
	}
	if w.Body.String() != `{"error":"forbidden"}` {
		t.Errorf("expected pipeline body, got %q", w.Body.String())
	}
	if w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("expected Content-Type header, got %q", w.Header().Get("Content-Type"))
	}
}

// TestHTTPTrigger_PipelineContextResponse_NoStatus verifies that when
// response_status is absent from the pipeline result, the trigger still
// falls back to the generic 202 accepted response.
func TestHTTPTrigger_PipelineContextResponse_NoStatus(t *testing.T) {
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	_ = app.RegisterService("httpRouter", router)

	engine := &pipelineContextResultEngine{result: map[string]any{
		"some_internal_data": "secret",
	}}
	_ = app.RegisterService("workflowEngine", engine)

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)

	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":     "/api/noisy",
				"method":   "GET",
				"workflow": "noisy-workflow",
				"action":   "execute",
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handler := router.routes["GET /api/noisy"]
	req := httptest.NewRequest("GET", "/api/noisy", nil)
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	resp := w.Result()
	if resp.StatusCode != 202 {
		t.Errorf("expected fallback 202, got %d", resp.StatusCode)
	}
	if !strings.Contains(w.Body.String(), "workflow triggered") {
		t.Errorf("expected fallback body, got %q", w.Body.String())
	}
}

// TestCoercePipelineStatus verifies that coercePipelineStatus handles all
// common numeric and string types that pipeline steps may emit.
func TestCoercePipelineStatus(t *testing.T) {
	tests := []struct {
		name   string
		input  any
		want   int
		wantOK bool
	}{
		{"int", 403, 403, true},
		{"int64", int64(201), 201, true},
		{"float64 whole", float64(200), 200, true},
		{"float64 fractional", float64(200.5), 0, false},
		{"json.Number int", json.Number("404"), 404, true},
		{"json.Number float", json.Number("404.5"), 0, false},
		{"string numeric", "500", 500, true},
		{"string with spaces", " 403 ", 403, true},
		{"string non-numeric", "ok", 0, false},
		{"nil", nil, 0, false},
		{"bool", true, 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := coercePipelineStatus(tt.input)
			if ok != tt.wantOK {
				t.Errorf("coercePipelineStatus(%v): ok=%v, want %v", tt.input, ok, tt.wantOK)
			}
			if ok && got != tt.want {
				t.Errorf("coercePipelineStatus(%v): got %d, want %d", tt.input, got, tt.want)
			}
		})
	}
}

// TestHTTPTrigger_PipelineContextResponse_Float64Status verifies that a
// response_status emitted as float64 (common after generic JSON decoding) is
// correctly coerced into an HTTP status code.
func TestHTTPTrigger_PipelineContextResponse_Float64Status(t *testing.T) {
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	_ = app.RegisterService("httpRouter", router)

	engine := &pipelineContextResultEngine{result: map[string]any{
		"response_status": float64(422),
		"response_body":   `{"error":"unprocessable"}`,
	}}
	_ = app.RegisterService("workflowEngine", engine)

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)

	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":     "/api/validate",
				"method":   "POST",
				"workflow": "validate-wf",
				"action":   "execute",
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handler := router.routes["POST /api/validate"]
	req := httptest.NewRequest("POST", "/api/validate", nil)
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	if w.Result().StatusCode != 422 {
		t.Errorf("expected 422 from float64 status, got %d", w.Result().StatusCode)
	}
}

// TestHTTPTrigger_PipelineContextResponse_MapStringStringHeaders verifies that
// response_headers emitted as map[string]string are applied correctly.
func TestHTTPTrigger_PipelineContextResponse_MapStringStringHeaders(t *testing.T) {
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	_ = app.RegisterService("httpRouter", router)

	engine := &pipelineContextResultEngine{result: map[string]any{
		"response_status":  200,
		"response_body":    `ok`,
		"response_headers": map[string]string{"X-Custom": "value"},
	}}
	_ = app.RegisterService("workflowEngine", engine)

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)

	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":     "/api/hdr",
				"method":   "GET",
				"workflow": "hdr-wf",
				"action":   "execute",
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handler := router.routes["GET /api/hdr"]
	req := httptest.NewRequest("GET", "/api/hdr", nil)
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	if w.Result().StatusCode != 200 {
		t.Errorf("expected 200, got %d", w.Result().StatusCode)
	}
	if w.Header().Get("X-Custom") != "value" {
		t.Errorf("expected X-Custom header, got %q", w.Header().Get("X-Custom"))
	}
}

// TestHTTPTrigger_PipelineOutput verifies that when a pipeline sets _pipeline_output
// in the result holder, the HTTP trigger writes it as JSON with status 200 instead
// of falling back to the generic 202 accepted response.
func TestHTTPTrigger_PipelineOutput(t *testing.T) {
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	_ = app.RegisterService("httpRouter", router)

	engine := &pipelineContextResultEngine{result: map[string]any{
		"_pipeline_output": map[string]any{
			"gameId": "test-123",
			"status": "active",
		},
	}}
	_ = app.RegisterService("workflowEngine", engine)

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)

	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":     "/api/game",
				"method":   "GET",
				"workflow": "game-workflow",
				"action":   "execute",
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handler := router.routes["GET /api/game"]
	if handler == nil {
		t.Fatal("handler not registered")
	}

	req := httptest.NewRequest("GET", "/api/game", nil)
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	resp := w.Result()
	if resp.StatusCode != 200 {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("expected Content-Type=application/json, got %q", ct)
	}
	var body map[string]any
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatalf("failed to decode response body: %v", err)
	}
	if body["gameId"] != "test-123" {
		t.Errorf("expected gameId=test-123, got %v", body["gameId"])
	}
	if body["status"] != "active" {
		t.Errorf("expected status=active, got %v", body["status"])
	}
}

// errorEngine is a test engine that always returns a configured error.
type errorEngine struct {
	err error
}

func (e *errorEngine) TriggerWorkflow(_ context.Context, _, _ string, _ map[string]any) error {
	return e.err
}

// setupErrorEngineRoute is a helper that registers an errorEngine with the
// HTTP trigger and returns the handler for the registered route.
func setupErrorEngineRoute(t *testing.T, eng WorkflowEngine) HTTPHandler {
	t.Helper()
	app := NewMockApplication()
	router := NewMockHTTPRouter("test-router")
	_ = app.RegisterService("httpRouter", router)
	_ = app.RegisterService("workflowEngine", eng)

	trigger := NewHTTPTrigger()
	app.RegisterModule(trigger)
	cfg := map[string]any{
		"routes": []any{
			map[string]any{
				"path":     "/api/validate",
				"method":   "POST",
				"workflow": "test-wf",
				"action":   "execute",
			},
		},
	}
	if err := trigger.Configure(app, cfg); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := trigger.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	h, ok := router.routes["POST /api/validate"]
	if !ok {
		t.Fatal("handler not registered")
	}
	return h
}

// TestHTTPHandler_ValidationError_Returns400 verifies that when a workflow step
// returns a ValidationError with status 400, the HTTP trigger responds with 400
// and a JSON body containing the error message, not 500.
func TestHTTPHandler_ValidationError_Returns400(t *testing.T) {
	valErr := interfaces.NewValidationError("invalid move: card doesn't match", 400)
	eng := &errorEngine{err: valErr}
	handler := setupErrorEngineRoute(t, eng)

	req := httptest.NewRequest("POST", "/api/validate", nil)
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	resp := w.Result()
	if resp.StatusCode != 400 {
		t.Errorf("expected 400, got %d", resp.StatusCode)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("expected Content-Type application/json, got %q", ct)
	}
	var body map[string]any
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatalf("failed to decode response body: %v", err)
	}
	if body["error"] != "invalid move: card doesn't match" {
		t.Errorf("unexpected error message: %v", body["error"])
	}
}

// TestHTTPHandler_ValidationError_Returns422 verifies that a ValidationError
// with status 422 causes the HTTP trigger to respond with 422.
func TestHTTPHandler_ValidationError_Returns422(t *testing.T) {
	valErr := interfaces.NewValidationError("unprocessable input", 422)
	eng := &errorEngine{err: valErr}
	handler := setupErrorEngineRoute(t, eng)

	req := httptest.NewRequest("POST", "/api/validate", nil)
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	if w.Result().StatusCode != 422 {
		t.Errorf("expected 422, got %d", w.Result().StatusCode)
	}
}

// TestHTTPHandler_InfraError_Returns500 verifies that a non-ValidationError
// still results in a 500 Internal Server Error response.
func TestHTTPHandler_InfraError_Returns500(t *testing.T) {
	eng := &errorEngine{err: fmt.Errorf("database connection failed")}
	handler := setupErrorEngineRoute(t, eng)

	req := httptest.NewRequest("POST", "/api/validate", nil)
	w := httptest.NewRecorder()
	handler.Handle(w, req)

	if w.Result().StatusCode != 500 {
		t.Errorf("expected 500, got %d", w.Result().StatusCode)
	}
}

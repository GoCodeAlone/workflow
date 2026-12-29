package sdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"github.com/GoCodeAlone/workflow/plugin/external/recordsession"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Deliberately the exact same text as the SDK's unknown-handle response.
// Classification must depend on actual SDK invocation origin, not messages.
const recordApplicationFixtureError = "unknown step handle: synthetic-missing"

type recordApplicationFixture struct {
	mu            sync.Mutex
	calls         []string
	producers     *RecordProducers
	started       chan struct{}
	release       chan struct{}
	done          chan struct{}
	asyncLaunched atomic.Bool
}

func (*recordApplicationFixture) Manifest() PluginManifest {
	return PluginManifest{Name: "record-application-fixture"}
}
func (*recordApplicationFixture) StepTypes() []string {
	return []string{"step.record.application", "step.record.typed"}
}
func (p *recordApplicationFixture) BindRecordProducers(_ context.Context, producers *RecordProducers) error {
	p.producers = producers
	return nil
}
func (p *recordApplicationFixture) CreateStep(kind, name string, _ map[string]any) (StepInstance, error) {
	switch kind {
	case "step.record.application":
		return recordApplicationStep{p: p, name: name}, nil
	case "step.record.typed":
		return NewTypedStepInstance(wrapperspb.String(""), wrapperspb.String(""), func(ctx context.Context, req TypedStepRequest[*wrapperspb.StringValue, *wrapperspb.StringValue]) (*TypedStepResult[*wrapperspb.StringValue], error) {
			action := req.Input.Value
			if err := p.execute(ctx, name, action); err != nil {
				return nil, err
			}
			value := action
			if action == "encode" {
				value = string([]byte{0xff})
			}
			return &TypedStepResult[*wrapperspb.StringValue]{Output: wrapperspb.String(value)}, nil
		}), nil
	default:
		return nil, errors.New("unknown synthetic step type")
	}
}

type recordApplicationStep struct {
	p    *recordApplicationFixture
	name string
}

func (s recordApplicationStep) Execute(ctx context.Context, _ map[string]any, _ map[string]map[string]any, _ map[string]any, _ map[string]any, config map[string]any) (*StepResult, error) {
	action, _ := config["action"].(string)
	if err := s.p.execute(ctx, s.name, action); err != nil {
		return nil, err
	}
	if action == "encode" {
		return &StepResult{Output: map[string]any{"bad": make(chan int)}}, nil
	}
	return &StepResult{Output: map[string]any{"action": action}}, nil
}

func (p *recordApplicationFixture) execute(ctx context.Context, name, action string) error {
	if recordStepOutcomeFromContext(ctx) != nil {
		return errors.New("private SDK outcome witness leaked to provider")
	}
	p.mu.Lock()
	p.calls = append(p.calls, name+":"+action)
	p.mu.Unlock()
	switch action {
	case "fail":
		return errors.New(recordApplicationFixtureError)
	case "cancel-error":
		return fmt.Errorf("application wrapped cancellation: %w", context.Canceled)
	case "deadline-error":
		return fmt.Errorf("application wrapped deadline: %w", context.DeadlineExceeded)
	case "cancel-status":
		return status.Error(codes.Canceled, "fixture cancelled")
	case "deadline-status":
		return status.Error(codes.DeadlineExceeded, "fixture deadline")
	case "transport-status":
		return status.Error(codes.Unavailable, "fixture transport status")
	case "sink-short-write":
		return fmt.Errorf("fixture sink: %w", io.ErrShortWrite)
	case "sink-closed-pipe":
		return io.ErrClosedPipe
	case "cancel-live":
		close(p.started)
		<-ctx.Done()
		return errors.New(recordApplicationFixtureError)
	case "async-failure", "async-app", "async-app-failure":
		if err := p.producers.Go("owned", func() error {
			defer close(p.done)
			close(p.started)
			<-p.release
			if action == "async-app" {
				return nil
			}
			return errors.New(recordApplicationFixtureError)
		}); err != nil {
			return err
		}
		p.asyncLaunched.Store(true)
		if action != "async-failure" {
			return errors.New(recordApplicationFixtureError)
		}
	}
	return nil
}

func (p *recordApplicationFixture) assertCalls(t *testing.T, want []string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !reflect.DeepEqual(p.calls, want) {
		t.Fatalf("actual registered SDK calls changed: got %v want %v", p.calls, want)
	}
}

type recordApplicationHarness struct {
	ctx       context.Context
	provider  *recordApplicationFixture
	client    pb.PluginServiceClient
	host      *recordsession.Client
	session   *recordSession
	delivered atomic.Int32
	release   sync.Once
}

func newRecordApplicationHarness(t *testing.T) *recordApplicationHarness {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	h := &recordApplicationHarness{ctx: ctx, provider: &recordApplicationFixture{started: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{})}}
	srv := newGRPCServer(h.provider)
	WithRecordProducerLifecycle()(srv)
	transport := srv.transportServer(nil)
	if err := (&servePlugin{server: srv}).GRPCServer(nil, transport); err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(64 * 1024)
	served := make(chan struct{})
	go func() { defer close(served); _ = transport.Serve(listener) }()
	t.Cleanup(func() {
		transport.Stop()
		_ = listener.Close()
		select {
		case <-served:
		case <-time.After(5 * time.Second):
			t.Error("owned registered server did not stop")
		}
	})
	conn, err := grpc.NewClient("passthrough:///owned-application-fixture", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	h.client = pb.NewPluginServiceClient(conn)
	h.host, err = recordsession.Open(ctx, conn, strings.Repeat("a", 32), func(context.Context) error { h.delivered.Add(1); return nil })
	if err != nil {
		t.Fatal(err)
	}
	srv.recording.mu.Lock()
	h.session = srv.recording.session
	srv.recording.mu.Unlock()
	t.Cleanup(func() {
		h.release.Do(func() { close(h.provider.release) })
		if h.provider.asyncLaunched.Load() {
			select {
			case <-h.provider.done:
			case <-time.After(5 * time.Second):
				t.Error("owned fixture producer did not join")
			}
		}
	})
	return h
}

func (h *recordApplicationHarness) create(t *testing.T, name string, typed bool) string {
	t.Helper()
	kind := "step.record.application"
	if typed {
		kind = "step.record.typed"
	}
	resp, err := h.client.CreateStep(h.ctx, &pb.CreateStepRequest{Type: kind, Name: name})
	if err != nil || resp.GetError() != "" || resp.GetHandleId() == "" {
		t.Fatalf("real SDK create refused: %v / %v", resp, err)
	}
	return resp.HandleId
}

func recordApplicationRequest(t *testing.T, handle, action string, typed bool) *pb.ExecuteStepRequest {
	t.Helper()
	req := &pb.ExecuteStepRequest{HandleId: handle}
	var err error
	if typed {
		req.TypedInput, err = anypb.New(wrapperspb.String(action))
	} else {
		req.Config, err = structpb.NewStruct(map[string]any{"action": action})
	}
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func (h *recordApplicationHarness) execute(t *testing.T, handle, action string, typed, applicationError bool) {
	t.Helper()
	resp, err := h.client.ExecuteStep(h.ctx, recordApplicationRequest(t, handle, action, typed))
	if err != nil {
		t.Fatalf("registered ExecuteStep transport failed: %v", err)
	}
	if applicationError {
		if resp.GetError() != recordApplicationFixtureError || resp.GetOutput() != nil || resp.GetTypedOutput() != nil {
			t.Fatalf("application error wire changed: %v", resp)
		}
	} else if resp.GetError() != "" {
		t.Fatalf("normal registered execution refused: %v", resp)
	} else if typed {
		var value wrapperspb.StringValue
		if resp.GetTypedOutput() == nil || resp.TypedOutput.UnmarshalTo(&value) != nil || value.Value != action {
			t.Fatalf("typed result changed: %v", resp)
		}
	} else if resp.GetOutput().GetFields()["action"].GetStringValue() != action {
		t.Fatalf("map result changed: %v", resp)
	}
}

func (h *recordApplicationHarness) assertOpen(t *testing.T) {
	t.Helper()
	h.session.mu.Lock()
	defer h.session.mu.Unlock()
	if h.session.sealed || h.session.terminal || h.session.pending != 0 || h.session.failure != nil {
		t.Fatalf("normally returned application response poisoned producer custody: sealed=%t terminal=%t pending=%d failure=%v", h.session.sealed, h.session.terminal, h.session.pending, h.session.failure)
	}
}

func (h *recordApplicationHarness) assertStickyFailure(t *testing.T) {
	t.Helper()
	for {
		h.session.mu.Lock()
		terminal, sealed, failure, changed := h.session.terminal, h.session.sealed, h.session.failure, h.session.changed
		h.session.mu.Unlock()
		if terminal {
			if !sealed || failure == nil {
				t.Fatal("invalid SDK outcome did not retain failure")
			}
			break
		}
		select {
		case <-changed:
		case <-h.ctx.Done():
			t.Fatal("invalid SDK outcome did not seal")
		}
	}
	if _, err := h.client.CreateStep(h.ctx, &pb.CreateStepRequest{Type: "step.record.application", Name: "after-failure"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("sticky failure admitted a later RPC: %v", err)
	}
	if err := h.host.Finish(h.ctx); err == nil || h.delivered.Load() != 0 {
		t.Fatal("failed producer session issued a delivery acknowledgement")
	}
}

func TestRecordLifecycleRegisteredApplicationOutcome(t *testing.T) {
	for _, typed := range []bool{false, true} {
		kind := "map"
		if typed {
			kind = "typed"
		}
		for _, name := range []string{"retry-sequence", "fallback-sequence", "compensation-sequence"} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				h := newRecordApplicationHarness(t)
				primary := h.create(t, "primary", typed)
				if name == "compensation-sequence" {
					h.execute(t, primary, "forward", typed, false)
				}
				h.execute(t, primary, "fail", typed, true)
				h.assertOpen(t)
				want := []string{"primary:fail"}
				switch name {
				case "retry-sequence":
					h.execute(t, primary, "retry", typed, false)
					want = append(want, "primary:retry")
				case "fallback-sequence":
					fallback := h.create(t, "fallback", typed)
					h.execute(t, fallback, "fallback", typed, false)
					want = append(want, "fallback:fallback")
				case "compensation-sequence":
					undo := h.create(t, "undo", typed)
					h.execute(t, undo, "last", typed, false)
					h.execute(t, undo, "first", typed, false)
					want = []string{"primary:forward", "primary:fail", "undo:last", "undo:first"}
				}
				h.provider.assertCalls(t, want)
				if err := h.host.Finish(h.ctx); err != nil || h.delivered.Load() != 1 {
					t.Fatalf("completed SDK RPC ownership did not seal: %v", err)
				}
				if err := h.host.Finish(h.ctx); err != nil || h.delivered.Load() != 1 {
					t.Fatal("completed seal replay repeated delivery")
				}
				if _, err := h.client.ExecuteStep(h.ctx, recordApplicationRequest(t, primary, "after-finish", typed)); status.Code(err) != codes.FailedPrecondition {
					t.Fatalf("completed session admitted later RPC: %v", err)
				}
				h.provider.assertCalls(t, want)
			})
		}
	}
}

func TestRecordLifecycleRegisteredNonApplicationFailure(t *testing.T) {
	for _, name := range []string{"unknown-handle", "destroy-unknown", "map-encode", "typed-input", "typed-config", "typed-encode", "map-cancel-error", "typed-cancel-error", "map-deadline-status", "typed-deadline-status", "map-deadline-error", "typed-deadline-error", "map-cancel-status", "typed-cancel-status", "map-transport-status", "typed-transport-status", "map-sink-short-write", "typed-sink-short-write", "map-sink-closed-pipe", "typed-sink-closed-pipe", "live-cancel", "async-failure"} {
		t.Run(name, func(t *testing.T) {
			h := newRecordApplicationHarness(t)
			typed := strings.HasPrefix(name, "typed-")
			handle := h.create(t, "known", typed)
			var want []string
			switch name {
			case "unknown-handle":
				resp, err := h.client.ExecuteStep(h.ctx, recordApplicationRequest(t, "synthetic-missing", "unused", false))
				if err != nil || resp.GetError() != recordApplicationFixtureError {
					t.Fatalf("unknown-handle oracle: %v / %v", resp, err)
				}
			case "destroy-unknown":
				resp, err := h.client.DestroyStep(h.ctx, &pb.HandleRequest{HandleId: "synthetic-missing"})
				if err != nil || resp.GetError() != recordApplicationFixtureError {
					t.Fatalf("unknown DestroyStep oracle: %v / %v", resp, err)
				}
			case "typed-input", "typed-config":
				req := recordApplicationRequest(t, handle, "unused", true)
				malformed, err := anypb.New(wrapperspb.Int64(7))
				if err != nil {
					t.Fatal(err)
				}
				if name == "typed-input" {
					req.TypedInput = malformed
				} else {
					req.TypedConfig = malformed
				}
				resp, err := h.client.ExecuteStep(h.ctx, req)
				if err != nil || !strings.Contains(resp.GetError(), strings.ReplaceAll(name, "-", " ")) {
					t.Fatalf("typed decode oracle: %v / %v", resp, err)
				}
			case "live-cancel":
				ctx, cancel := context.WithCancel(h.ctx)
				defer cancel()
				req := recordApplicationRequest(t, handle, "cancel-live", false)
				ended := make(chan error, 1)
				go func() { _, err := h.client.ExecuteStep(ctx, req); ended <- err }()
				select {
				case <-h.provider.started:
				case <-h.ctx.Done():
					t.Fatal("real call did not enter")
				}
				cancel()
				select {
				case err := <-ended:
					if status.Code(err) != codes.Canceled {
						t.Fatalf("canceled RPC: %v", err)
					}
				case <-h.ctx.Done():
					t.Fatal("canceled RPC did not return")
				}
				want = []string{"known:cancel-live"}
			case "async-failure":
				h.execute(t, handle, "async-failure", false, false)
				select {
				case <-h.provider.started:
				case <-h.ctx.Done():
					t.Fatal("producer never started")
				}
				h.release.Do(func() { close(h.provider.release) })
				select {
				case <-h.provider.done:
				case <-h.ctx.Done():
					t.Fatal("producer never returned")
				}
				want = []string{"known:async-failure"}
			default:
				action := strings.TrimPrefix(strings.TrimPrefix(name, "typed-"), "map-")
				resp, err := h.client.ExecuteStep(h.ctx, recordApplicationRequest(t, handle, action, typed))
				if err != nil || resp.GetError() == "" {
					t.Fatalf("invalid result oracle: %v / %v", resp, err)
				}
				want = []string{"known:" + action}
			}
			h.assertStickyFailure(t)
			h.provider.assertCalls(t, want)
		})
	}
}

func TestRecordLifecycleApplicationErrorRetainsLiveProducer(t *testing.T) {
	for _, action := range []string{"async-app", "async-app-failure"} {
		t.Run(action, func(t *testing.T) {
			h := newRecordApplicationHarness(t)
			handle := h.create(t, "known", false)
			h.execute(t, handle, action, false, true)
			select {
			case <-h.provider.started:
			case <-h.ctx.Done():
				t.Fatal("live producer not admitted")
			}
			h.session.mu.Lock()
			sealed, pending, changed := h.session.sealed, h.session.pending, h.session.changed
			h.session.mu.Unlock()
			if sealed || pending != 1 {
				t.Fatalf("application error lost live producer ownership: sealed=%t pending=%d", sealed, pending)
			}
			finished := make(chan error, 1)
			go func() { finished <- h.host.Finish(h.ctx) }()
			select {
			case <-changed:
			case <-h.ctx.Done():
				t.Fatal("Finish did not seal admission")
			}
			h.session.mu.Lock()
			sealed, pending = h.session.sealed, h.session.pending
			h.session.mu.Unlock()
			if !sealed || pending != 1 {
				t.Fatalf("Finish lost live producer ownership: sealed=%t pending=%d", sealed, pending)
			}
			select {
			case err := <-finished:
				t.Fatalf("Finish returned before live producer: %v", err)
			default:
			}
			if h.delivered.Load() != 0 {
				t.Fatal("delivery started before producer joined")
			}
			h.release.Do(func() { close(h.provider.release) })
			select {
			case <-h.provider.done:
			case <-h.ctx.Done():
				t.Fatal("owned producer did not return")
			}
			select {
			case err := <-finished:
				if action == "async-app" {
					if err != nil || h.delivered.Load() != 1 {
						t.Fatalf("completed producer lost its seal: %v", err)
					}
				} else if err == nil || h.delivered.Load() != 0 {
					t.Fatal("application error classification masked independent producer failure")
				}
			case <-h.ctx.Done():
				t.Fatal("Finish did not complete after producer returned")
			}
			h.provider.assertCalls(t, []string{"known:" + action})
		})
	}
}

func TestRecordLifecycleUnmarkedApplicationLikeResponseStaysFailure(t *testing.T) {
	session := newRecordSession()
	lifecycle := &recordProducerLifecycle{session: session, ready: true}
	response, err := lifecycle.intercept(t.Context(), &pb.ExecuteStepRequest{HandleId: "synthetic"}, &grpc.UnaryServerInfo{FullMethod: pb.PluginService_ExecuteStep_FullMethodName},
		func(context.Context, any) (any, error) {
			return &pb.ExecuteStepResponse{Error: recordApplicationFixtureError}, nil
		})
	if err != nil || response.(*pb.ExecuteStepResponse).GetError() != recordApplicationFixtureError {
		t.Fatalf("unmarked response wire changed: %v / %v", response, err)
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if !session.sealed || !session.terminal || session.failure == nil {
		t.Fatal("typed response alone forged SDK invocation classification")
	}
}

func TestRecordLifecycleOtherMethodApplicationLikeResponseStaysFailure(t *testing.T) {
	session := newRecordSession()
	lifecycle := &recordProducerLifecycle{session: session, ready: true}
	response, err := lifecycle.intercept(t.Context(), &pb.HandleRequest{HandleId: "synthetic"}, &grpc.UnaryServerInfo{FullMethod: pb.PluginService_DestroyStep_FullMethodName},
		func(context.Context, any) (any, error) {
			return &pb.ErrorResponse{Error: recordApplicationFixtureError}, nil
		})
	if err != nil || response.(*pb.ErrorResponse).GetError() != recordApplicationFixtureError {
		t.Fatalf("other method response wire changed: %v / %v", response, err)
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if !session.sealed || !session.terminal || session.failure == nil {
		t.Fatal("other method application-like response forged SDK invocation classification")
	}
}

func TestRecordStepOutcomeWitnessIdentityAndLifetime(t *testing.T) {
	for _, name := range []string{"exact", "foreign-request", "foreign-response", "duplicate-same", "duplicate-different", "response-mutated", "empty-response", "stale-mark", "stale-finish", "canceled", "unmarked"} {
		t.Run(name, func(t *testing.T) {
			request := &pb.ExecuteStepRequest{HandleId: "fixture"}
			response := &pb.ExecuteStepResponse{Error: recordApplicationFixtureError}
			appErr := errors.New(recordApplicationFixtureError)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			outcome := &recordStepOutcome{request: request}
			ctx = context.WithValue(ctx, recordStepOutcomeKey{}, outcome)
			providerCtx := recordProviderContext(ctx)
			if recordStepOutcomeFromContext(providerCtx) != nil || recordStepOutcomeFromContext(ctx) != outcome {
				t.Fatal("provider context exposed or destroyed private witness")
			}
			if name == "unmarked" {
				if marked, invalid := outcome.finish(ctx, request, response); marked || invalid {
					t.Fatal("unmarked response unexpectedly classified")
				}
				return
			}
			switch name {
			case "foreign-request":
				outcome.mark(ctx, &pb.ExecuteStepRequest{HandleId: request.HandleId}, response, appErr)
			case "empty-response":
				outcome.mark(ctx, request, &pb.ExecuteStepResponse{}, appErr)
			default:
				outcome.mark(ctx, request, response, appErr)
			}
			switch name {
			case "foreign-response":
				response = &pb.ExecuteStepResponse{Error: recordApplicationFixtureError}
			case "duplicate-same":
				outcome.mark(ctx, request, response, appErr)
			case "duplicate-different":
				outcome.mark(ctx, request, &pb.ExecuteStepResponse{Error: recordApplicationFixtureError}, appErr)
			case "response-mutated":
				response.Error = "changed"
			case "stale-mark", "stale-finish":
				if marked, invalid := outcome.finish(ctx, request, response); !marked || invalid {
					t.Fatal("valid first consume refused")
				}
				if name == "stale-mark" {
					outcome.mark(ctx, request, response, appErr)
				}
			case "canceled":
				cancel()
				if !errors.Is(providerCtx.Err(), context.Canceled) {
					t.Fatal("stripped provider context lost cancellation")
				}
			}
			marked, invalid := outcome.finish(ctx, request, response)
			if name == "exact" {
				if !marked || invalid {
					t.Fatal("exact request/response witness refused")
				}
			} else if marked || !invalid {
				t.Fatalf("conflicting/stale witness admitted: marked=%t invalid=%t", marked, invalid)
			}
		})
	}
}

func TestRecordStepOutcomeConflictStickyThroughInterceptor(t *testing.T) {
	for _, name := range []string{"foreign-request", "foreign-response", "duplicate", "cancellation-after-mark", "stale-context"} {
		t.Run(name, func(t *testing.T) {
			session := newRecordSession()
			lifecycle := &recordProducerLifecycle{session: session, ready: true}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			request := &pb.ExecuteStepRequest{HandleId: "fixture"}
			old := &recordStepOutcome{request: request}
			oldCtx := context.WithValue(ctx, recordStepOutcomeKey{}, old)
			oldResponse := recordStepApplicationError(oldCtx, request, errors.New(recordApplicationFixtureError))
			if marked, invalid := old.finish(oldCtx, request, oldResponse); !marked || invalid {
				t.Fatal("old witness setup failed")
			}
			resp, err := lifecycle.intercept(oldCtx, request, &grpc.UnaryServerInfo{FullMethod: pb.PluginService_ExecuteStep_FullMethodName},
				func(invocation context.Context, _ any) (any, error) {
					if name == "stale-context" {
						return oldResponse, nil
					}
					req := request
					if name == "foreign-request" {
						req = &pb.ExecuteStepRequest{HandleId: request.HandleId}
					}
					response := recordStepApplicationError(invocation, req, errors.New(recordApplicationFixtureError))
					switch name {
					case "foreign-response":
						return &pb.ExecuteStepResponse{Error: response.Error}, nil
					case "duplicate":
						_ = recordStepApplicationError(invocation, request, errors.New(recordApplicationFixtureError))
					case "cancellation-after-mark":
						cancel()
					}
					return response, nil
				})
			if err != nil || resp.(*pb.ExecuteStepResponse).GetError() != recordApplicationFixtureError {
				t.Fatalf("application wire result changed: %v / %v", resp, err)
			}
			session.mu.Lock()
			defer session.mu.Unlock()
			if !session.sealed || !session.terminal || session.failure == nil || session.pending != 0 {
				t.Fatal("conflicting witness did not retain sticky failure")
			}
		})
	}
}

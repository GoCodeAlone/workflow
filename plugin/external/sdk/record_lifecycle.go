package sdk

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"

	goplugin "github.com/GoCodeAlone/go-plugin"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"github.com/GoCodeAlone/workflow/plugin/external/recordsession"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

var errRecordProducerPanic = errors.New("record-session producer panicked")
var errRecordProducerExit = errors.New("record-session producer did not return normally")

// RecordProducerProvider explicitly adopts the producer contract for a fresh
// plugin process. It must route every asynchronous recorded task through Go,
// return every sink failure, and start no unowned producer before/during/after
// the session. Arbitrary goroutines and legacy stdio are not auto-discovered.
// Bind must honor ctx and must not wait for the full recording to finish.
type RecordProducerProvider interface {
	BindRecordProducers(context.Context, *RecordProducers) error
}

// RecordProducers owns work independently of live SDK handles.
type RecordProducers struct{ session *recordSession }

// Go admits before starting work and accounts for ownership when its worker exits.
// Success requires an observed normal return. Work must not spawn unadmitted
// descendants or return before its writes and owned tasks finish. Panic or
// abnormal exit fails without emitting a seal.
func (p *RecordProducers) Go(id string, work func() error) error {
	if p == nil || p.session == nil {
		return errors.New("record producer session is required")
	}
	if work == nil {
		return errors.New("record producer work is required")
	}
	if id == "" {
		return errRecordSessionOwner
	}
	owner, err := p.session.admit("provider/" + id)
	if err != nil {
		return err
	}
	go func() {
		var failure error
		returned := false
		defer func() {
			if !returned {
				failure = errRecordProducerExit
			}
			if recover() != nil {
				failure = errRecordProducerPanic
			}
			_ = owner.finish(failure)
		}()
		failure = work()
		returned = true
	}()
	return nil
}

// Retire revokes addressability; it never releases unfinished ownership.
func (p *RecordProducers) Retire(id string) error {
	if p == nil || p.session == nil {
		return errors.New("record producer session is required")
	}
	return p.session.retire("provider/" + id)
}

// WithRecordProducerLifecycle is default-off. It requires a matched host to call
// recordsession.Open before PluginService calls. Old plugins keep all defaults.
// The option alone does not make the provider implementation lifecycle-safe.
func WithRecordProducerLifecycle() ServeOption {
	return func(s *grpcServer) {
		s.recording = &recordProducerLifecycle{provider: s.provider}
	}
}

type recordProducerLifecycle struct {
	mu       sync.Mutex
	provider PluginProvider
	session  *recordSession
	binding  string
	ready    bool
	next     uint64
}

func (r *recordProducerLifecycle) Begin(ctx context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
	value := req.GetValue()
	binding := strings.TrimPrefix(value, recordsession.Capability+":")
	if value != recordsession.Request(binding) || recordsession.Binding(binding) != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid record-session request")
	}
	r.mu.Lock()
	if r.session != nil {
		r.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "record session already started")
	}
	session := newRecordSession()
	r.session, r.binding = session, binding
	r.mu.Unlock()
	fail := func(err error) (*wrapperspb.StringValue, error) {
		session.mu.Lock()
		session.failLocked(err)
		session.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "record producer initialization failed")
	}
	provider, ok := r.provider.(RecordProducerProvider)
	if !ok {
		return fail(errors.New("provider did not adopt record producers"))
	}
	if err := provider.BindRecordProducers(ctx, &RecordProducers{session: session}); err != nil {
		return fail(err)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	r.mu.Lock()
	r.ready = true
	r.mu.Unlock()
	return wrapperspb.String(recordsession.Request(binding)), nil
}

func (r *recordProducerLifecycle) Finish(ctx context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
	r.mu.Lock()
	session, binding, ready := r.session, r.binding, r.ready
	r.mu.Unlock()
	if !ready || session == nil || req.GetValue() != recordsession.Request(binding) {
		return nil, status.Error(codes.FailedPrecondition, "record session is absent or mismatched")
	}
	session.seal()
	if err := session.join(ctx); err != nil {
		return nil, status.Error(codes.FailedPrecondition, "record producers did not complete")
	}
	return wrapperspb.String(recordsession.Seal(binding)), nil
}

// recordStepOutcomeKey is process-private. One witness belongs to one admitted
// ExecuteStep RPC, never to a plugin, handle, session, or error string.
type recordStepOutcomeKey struct{}

type recordStepOutcome struct {
	mu       sync.Mutex
	request  *pb.ExecuteStepRequest
	response *pb.ExecuteStepResponse
	text     string
	invalid  bool
	closed   bool
}

func recordStepOutcomeFromContext(ctx context.Context) *recordStepOutcome {
	outcome, _ := ctx.Value(recordStepOutcomeKey{}).(*recordStepOutcome)
	return outcome
}

// Hide the witness from provider callbacks while retaining the deadline,
// cancellation and all unrelated context values. Default (non-recorded) calls
// keep their original context.
func recordProviderContext(ctx context.Context) context.Context {
	if recordStepOutcomeFromContext(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, recordStepOutcomeKey{}, (*recordStepOutcome)(nil))
}

// The only entrypoint to attest an ordinary application outcome is the SDK
// branch immediately after a validated, synchronous provider invocation has
// normally returned an error. Lookup/decode/encode/transport errors do not use
// this helper. A nonempty wire error remains an application error to the host.
func recordStepApplicationError(ctx context.Context, request *pb.ExecuteStepRequest, err error) *pb.ExecuteStepResponse {
	response := &pb.ExecuteStepResponse{Error: err.Error()}
	if outcome := recordStepOutcomeFromContext(ctx); outcome != nil {
		outcome.mark(ctx, request, response, err)
	}
	return response
}

func (o *recordStepOutcome) mark(ctx context.Context, request *pb.ExecuteStepRequest, response *pb.ExecuteStepResponse, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.invalid || o.response != nil || request == nil || request != o.request ||
		response == nil || response.Error == "" || err == nil {
		o.invalid = true
		return
	}
	// Cancellation, gRPC status errors and known incomplete I/O remain
	// fail-closed even when the provider returned normally.
	_, grpcStatus := status.FromError(err)
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		grpcStatus || errors.Is(err, io.ErrShortWrite) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		o.invalid = true
		return
	}
	o.response, o.text = response, response.Error
}

// finish consumes the witness exactly once on every interceptor exit. A
// marker for another invocation/response, a duplicate, or changed response
// cannot be used to release foreground ownership as ordinary completion.
// An unmarked invocation still follows the old fail-closed response logic.
func (o *recordStepOutcome) finish(ctx context.Context, request any, response any) (ordinary, invalid bool) {
	if o == nil {
		return false, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	req, _ := request.(*pb.ExecuteStepRequest)
	resp, _ := response.(*pb.ExecuteStepResponse)
	if o.closed || o.invalid || req == nil || req != o.request {
		o.invalid = true
	}
	if o.response != nil {
		if resp != o.response || resp.Error != o.text || ctx.Err() != nil {
			o.invalid = true
		} else if !o.invalid {
			ordinary = true
		}
	}
	o.closed = true
	o.response = nil
	o.text = ""
	return ordinary && !o.invalid, o.invalid
}

// Foreground SDK calls participate in the same ownership ledger. ExecuteStep
// never waits for session shutdown or process exit. The separate Finish RPC
// closes future admission and joins all foreground/provider work, even when
// DestroyStep/DestroyModule has already removed its handle.
func (r *recordProducerLifecycle) intercept(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (response any, failure error) {
	if !strings.HasPrefix(info.FullMethod, "/workflow.plugin.v1.") {
		return handler(ctx, req)
	}
	r.mu.Lock()
	if !r.ready || r.session == nil || r.next == ^uint64(0) {
		r.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "record session is not open")
	}
	r.next++
	owner, err := r.session.admit("rpc/" + strconv.FormatUint(r.next, 10))
	r.mu.Unlock()
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, "record session is sealed")
	}
	var outcome *recordStepOutcome
	if info.FullMethod == pb.PluginService_ExecuteStep_FullMethodName {
		if request, ok := req.(*pb.ExecuteStepRequest); ok && request != nil {
			outcome = &recordStepOutcome{request: request}
			ctx = context.WithValue(ctx, recordStepOutcomeKey{}, outcome)
		}
	}
	returned := false
	defer func() {
		value := recover()
		ordinary, invalid := outcome.finish(ctx, req, response)
		if value != nil {
			_ = owner.finish(errRecordProducerPanic)
			panic(value)
		}
		terminal := failure
		if !returned {
			terminal = errRecordProducerExit
		}
		if terminal == nil {
			terminal = ctx.Err()
		}
		if terminal == nil {
			if result, ok := response.(interface{ GetError() string }); ok && result.GetError() != "" && !ordinary {
				terminal = errors.New("SDK call reported application failure")
			}
			if terminal == nil && invalid {
				terminal = errors.New("SDK application outcome witness is invalid")
			}
		}
		_ = owner.finish(terminal)
	}()
	response, failure = handler(ctx, req)
	returned = true
	return
}

func (s *grpcServer) transportServer(opts []grpc.ServerOption) *grpc.Server {
	if s.recording == nil {
		return goplugin.DefaultGRPCServer(opts)
	}
	options := append([]grpc.ServerOption(nil), opts...)
	options = append(options, grpc.ChainUnaryInterceptor(s.recording.intercept))
	return grpc.NewServer(options...)
}

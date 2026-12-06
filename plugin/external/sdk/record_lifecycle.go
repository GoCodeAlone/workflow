package sdk

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"

	goplugin "github.com/GoCodeAlone/go-plugin"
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
	returned := false
	defer func() {
		if value := recover(); value != nil {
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
			if result, ok := response.(interface{ GetError() string }); ok && result.GetError() != "" {
				terminal = errors.New("SDK call reported application failure")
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

// Package recordsession defines an opt-in producer-completion exchange.
// It does not certify legacy stdio, process exit, provenance, or recording success.
package recordsession

import (
	"context"
	"errors"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const ServiceName = "workflow.plugin.record.v1.ProducerSession"
const Capability = "workflow.sdk.record-producers/v1"

var (
	ErrBinding    = errors.New("invalid record-session binding")
	ErrCapability = errors.New("record-session capability mismatch")
	ErrSeal       = errors.New("record-session seal is absent or mismatched")
	ErrDelivery   = errors.New("record-session delivery check is required")
)

// Binding is a host-generated correlation value, not authentication. The
// existing plugin connection owns peer authentication and transport security.
func Binding(value string) error {
	if len(value) != 32 || strings.Trim(value, "0123456789abcdef") != "" {
		return ErrBinding
	}
	return nil
}

func Request(binding string) string { return Capability + ":" + binding }
func Seal(binding string) string    { return Capability + ":sealed:" + binding }

// Server is intentionally separate from the installed PluginService. Registration
// is explicit and default-off. Messages use the standard StringValue descriptor;
// neither legacy messages nor a generic metadata carrier are repurposed.
type Server interface {
	Begin(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error)
	Finish(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error)
}

func Register(registrar grpc.ServiceRegistrar, server Server) {
	registrar.RegisterService(&grpc.ServiceDesc{
		ServiceName: ServiceName,
		HandlerType: (*Server)(nil),
		Methods: []grpc.MethodDesc{
			{MethodName: "Begin", Handler: beginHandler},
			{MethodName: "Finish", Handler: finishHandler},
		},
	}, server)
}

func beginHandler(server any, ctx context.Context, decode func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	in := new(wrapperspb.StringValue)
	if err := decode(in); err != nil {
		return nil, err
	}
	if interceptor == nil {
		return server.(Server).Begin(ctx, in)
	}
	info := &grpc.UnaryServerInfo{Server: server, FullMethod: "/" + ServiceName + "/Begin"}
	return interceptor(ctx, in, info, func(ctx context.Context, request any) (any, error) {
		return server.(Server).Begin(ctx, request.(*wrapperspb.StringValue))
	})
}

func finishHandler(server any, ctx context.Context, decode func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	in := new(wrapperspb.StringValue)
	if err := decode(in); err != nil {
		return nil, err
	}
	if interceptor == nil {
		return server.(Server).Finish(ctx, in)
	}
	info := &grpc.UnaryServerInfo{Server: server, FullMethod: "/" + ServiceName + "/Finish"}
	return interceptor(ctx, in, info, func(ctx context.Context, request any) (any, error) {
		return server.(Server).Finish(ctx, request.(*wrapperspb.StringValue))
	})
}

// Client must be opened before any recorded PluginService calls. It is an
// unhooked host seam: existing recorder behavior does not invoke it.
type Client struct {
	mu         sync.Mutex
	connection grpc.ClientConnInterface
	binding    string
	delivery   func(context.Context) error
	finished   bool
	failure    error
}

func boundedContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("record-session context is required")
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("record-session deadline is required")
	}
	return ctx.Err()
}

func Open(ctx context.Context, connection grpc.ClientConnInterface, binding string, delivery func(context.Context) error) (*Client, error) {
	if err := boundedContext(ctx); err != nil {
		return nil, err
	}
	if err := Binding(binding); err != nil {
		return nil, err
	}
	if delivery == nil {
		return nil, ErrDelivery
	}
	if connection == nil {
		return nil, errors.New("record-session connection is required")
	}
	var response wrapperspb.StringValue
	if err := connection.Invoke(ctx, "/"+ServiceName+"/Begin", wrapperspb.String(Request(binding)), &response); err != nil {
		return nil, err
	}
	if response.Value != Request(binding) {
		return nil, ErrCapability
	}
	return &Client{connection: connection, binding: binding, delivery: delivery}, nil
}

// Finish is a producer gate, not a recording verdict. The mandatory host-owned
// delivery check must account for its actual sink/intake; returning nil here
// cannot establish that an unjoined legacy gRPC stdio reader has completed.
// The first result is sticky and repeated calls do not repeat the remote RPC.
func (c *Client) Finish(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished {
		return c.failure
	}
	c.finished = true
	if err := boundedContext(ctx); err != nil {
		c.failure = err
		return err
	}
	var response wrapperspb.StringValue
	c.failure = c.connection.Invoke(ctx, "/"+ServiceName+"/Finish", wrapperspb.String(Request(c.binding)), &response)
	if c.failure == nil && response.Value != Seal(c.binding) {
		c.failure = ErrSeal
	}
	if c.failure == nil {
		c.failure = c.delivery(ctx)
	}
	if c.failure == nil {
		c.failure = ctx.Err()
	}
	return c.failure
}

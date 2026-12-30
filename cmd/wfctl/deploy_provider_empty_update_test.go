package main

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	emptyUpdateName   = "fixture-app"
	emptyUpdateType   = "infra.container_service"
	emptyUpdateImage  = "fixture/app:v2"
	emptyUpdateReadID = "fixture-read-714"
)

type deployUpdateFixture struct {
	pb.UnimplementedIaCProviderRequiredServer
	pb.UnimplementedResourceDriverServer

	output *interfaces.ResourceOutput
	deny   bool

	mu        sync.Mutex
	methods   []string
	reads     int
	updates   int
	mutations int
	emptyWire bool
}

var _ interfaces.ResourceStateUpdater = (*deployUpdateFixture)(nil)

func (p *deployUpdateFixture) Read(_ context.Context, req *pb.ResourceReadRequest) (*pb.ResourceReadResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	ref := req.GetRef()
	if req.GetResourceType() != emptyUpdateType || ref.GetType() != emptyUpdateType ||
		ref.GetName() != emptyUpdateName || ref.GetProviderId() != "" {
		return nil, status.Error(codes.InvalidArgument, "expected read by name")
	}
	return &pb.ResourceReadResponse{Output: &pb.ResourceOutput{
		Name: emptyUpdateName, Type: emptyUpdateType, ProviderId: emptyUpdateReadID,
	}}, nil
}

func (p *deployUpdateFixture) UpdateWithState(_ context.Context, ref interfaces.ResourceRef, spec interfaces.ResourceSpec, prior *interfaces.ResourceState) (*interfaces.ResourceOutput, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.updates++
	if prior != nil || ref.ProviderID != emptyUpdateReadID || ref.Name != emptyUpdateName || ref.Type != emptyUpdateType ||
		spec.Name != emptyUpdateName || spec.Type != emptyUpdateType || spec.Config["image"] != emptyUpdateImage {
		return nil, status.Error(codes.InvalidArgument, "wrong update target, image or prior state")
	}
	if p.deny {
		return nil, status.Error(codes.PermissionDenied, "fixture update denied")
	}
	p.mutations++
	return p.output, nil
}

// Record every RPC, including unexpected Create, health or repeat calls.
func (p *deployUpdateFixture) trace(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	p.mu.Lock()
	p.methods = append(p.methods, method)
	p.mu.Unlock()
	err := invoke(ctx, method, req, reply, cc, opts...)
	if response, ok := reply.(*pb.ResourceUpdateResponse); ok && err == nil {
		p.mu.Lock()
		p.emptyWire = response.GetOutput() == nil
		p.mu.Unlock()
	}
	return err
}

func TestPluginDeployProviderTypedUpdateReceipt(t *testing.T) {
	const staleID = "fixture-previous-success"
	const updatedID = "fixture-updated-916"
	for _, tc := range []struct {
		name      string
		output    *interfaces.ResourceOutput
		deny      bool
		mutations int
	}{
		{name: "empty-after-mutation", mutations: 1},
		{name: "valid", mutations: 1, output: &interfaces.ResourceOutput{
			Name: emptyUpdateName, Type: emptyUpdateType, ProviderID: updatedID,
		}},
		{name: "permanent-denial", deny: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &deployUpdateFixture{output: tc.output, deny: tc.deny}
			// This helper uses sdk.RegisterAllIaCProviderServices and the SDK's
			// advertised contracts over bufconn. It owns all transport cleanup.
			conn, services := typedSensitiveInputConnection(t, server, grpc.WithUnaryInterceptor(server.trace))
			if !services[iacServiceResourceDriver] {
				t.Fatal("SDK did not advertise ResourceDriver")
			}
			deploy := &pluginDeployProvider{
				provider:     newTypedIaCAdapter(conn, services),
				resourceName: emptyUpdateName,
				resourceType: emptyUpdateType,
			}
			empty := tc.output == nil && !tc.deny
			if empty {
				deploy.lastProviderID = staleID
			}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var panicked any
			stdout, err := captureStdout(t, func() error {
				// Recover inside the callback so captureStdout closes its pipe.
				defer func() { panicked = recover() }()
				return deploy.Deploy(ctx, DeployConfig{AppName: emptyUpdateName, ImageTag: emptyUpdateImage})
			})
			if ctx.Err() != nil {
				t.Fatalf("deploy context: %v", ctx.Err())
			}
			server.mu.Lock()
			defer server.mu.Unlock()
			want := []string{pb.ResourceDriver_Read_FullMethodName, pb.ResourceDriver_Update_FullMethodName}
			if !slices.Equal(server.methods, want) || server.reads != 1 || server.updates != 1 ||
				server.mutations != tc.mutations || server.emptyWire != empty {
				t.Errorf("RPCs=%v reads=%d updates=%d mutations=%d empty response=%t",
					server.methods, server.reads, server.updates, server.mutations, server.emptyWire)
			}
			if panicked != nil {
				t.Errorf("Deploy panicked: %v", panicked)
			}
			if tc.output != nil {
				if err != nil || deploy.lastProviderID != updatedID || !strings.Contains(stdout, "updated") ||
					!strings.Contains(stdout, updatedID) || !strings.Contains(stdout, emptyUpdateImage) {
					t.Errorf("valid receipt: err=%v last ID=%q stdout=%q", err, deploy.lastProviderID, stdout)
				}
				return
			}
			if stdout != "" || deploy.lastProviderID != "" {
				t.Errorf("unconfirmed deploy: stdout=%q last success ID=%q", stdout, deploy.lastProviderID)
			}
			if err == nil || errors.Is(err, interfaces.ErrTransient) || errors.Is(err, interfaces.ErrRateLimited) ||
				interfaces.IsErrResourceNotFound(err) || errors.Is(err, interfaces.ErrResourceAlreadyExists) {
				t.Fatalf("expected a permanent or unknown error without retry or fallback, got %v", err)
			}
			if tc.deny {
				if status.Code(err) != codes.PermissionDenied {
					t.Errorf("lost permanent denial: %v", err)
				}
				return
			}
			// The read ID is needed for reconciliation, never as evidence of success.
			msg := strings.ToLower(err.Error())
			id := regexp.MustCompile(`(^|[^[:alnum:]_-])` + regexp.QuoteMeta(emptyUpdateReadID) + `($|[^[:alnum:]_-])`)
			if !strings.Contains(msg, "unknown") || !strings.Contains(msg, "update") ||
				!id.MatchString(err.Error()) || strings.Contains(msg, staleID) {
				t.Errorf("want explicit unknown update outcome with the exact read ID: %v", err)
			}
		})
	}
}

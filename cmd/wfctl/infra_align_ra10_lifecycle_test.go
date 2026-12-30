package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type ra10LifecycleValidator509 struct {
	*lifecycleProvider509
	pb.UnimplementedIaCProviderValidatorServer
	calls    atomic.Int32
	request  atomic.Pointer[pb.ValidatePlanRequest]
	fail     bool
	cancel   context.CancelFunc
	canceled chan error
}

var _ pb.IaCProviderValidatorServer = (*ra10LifecycleValidator509)(nil)

func (v *ra10LifecycleValidator509) ValidatePlan(ctx context.Context, req *pb.ValidatePlanRequest) (*pb.ValidatePlanResponse, error) {
	v.calls.Add(1)
	v.request.Store(proto.Clone(req).(*pb.ValidatePlanRequest))
	if v.cancel != nil {
		// Cancel the caller only after the registered validator has the request.
		v.cancel()
		select {
		case <-ctx.Done():
			v.canceled <- ctx.Err()
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			v.canceled <- context.DeadlineExceeded
			return nil, context.DeadlineExceeded
		}
	}
	if v.fail {
		return nil, status.Error(codes.Unavailable, "fixture unavailable")
	}
	return &pb.ValidatePlanResponse{Diagnostics: []*pb.PlanDiagnostic{{
		Severity: pb.PlanDiagnosticSeverity_PLAN_DIAGNOSTIC_WARNING,
		Resource: "fixture", Message: "remote warning",
	}}}, nil
}

func TestCheckRA10_ResourceLifecycle509(t *testing.T) {
	for _, mode := range []string{"unsupported", "invalid", "supported", "legacy", "missing_validator", "nil_plan", "transport", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			peer := &ra10LifecycleValidator509{lifecycleProvider509: new(lifecycleProvider509), fail: mode == "transport"}
			if mode == "canceled" {
				peer.cancel, peer.canceled = cancel, make(chan error, 1)
			}
			var registered any = peer
			if mode == "missing_validator" {
				registered = peer.lifecycleProvider509
			}
			var calls, names atomic.Int32
			trace := func(call context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				calls.Add(1)
				switch method {
				case pb.IaCProviderRequired_Name_FullMethodName:
					names.Add(1)
				case pb.IaCProviderValidator_ValidatePlan_FullMethodName:
					if d, ok := call.Deadline(); !ok || d.After(deadline) {
						t.Error("ValidatePlan lost the caller deadline")
					}
				default:
					t.Error("unexpected RPC during R-A10")
				}
				return invoke(call, method, req, reply, cc, opts...)
			}
			omit := mode == "unsupported" || mode == "legacy" || mode == "missing_validator"
			provider := lifecycleAdapter509(t, "wfctl", registered, omit, grpc.WithUnaryInterceptor(trace))
			adapter, ok := provider.(*typedIaCAdapter)
			if !ok || (adapter.Validator() == nil) != (mode == "missing_validator") {
				t.Fatal("unexpected typed validator registration")
			}

			const generation = "private-ra10-generation"
			current := lifecycleState509(generation)
			if mode == "invalid" || mode == "unsupported" {
				current.Lifecycle.Secrets[0].Subject = "private-ra10-subject"
			}
			switch mode {
			case "invalid":
				current.Lifecycle.Phase = "private-ra10-phase"
			case "legacy":
				current.Lifecycle = nil
			}
			// The first action alone does not require lifecycle support.
			plan := &interfaces.IaCPlan{Actions: []interfaces.PlanAction{
				{Action: "create", Resource: interfaces.ResourceSpec{Name: "first", Type: current.Type}},
				{Action: "update", Resource: interfaces.ResourceSpec{Name: current.Name, Type: current.Type}, Current: current},
			}}
			if mode == "nil_plan" {
				plan = nil
			}
			got := checkRA10_provider_validate_plan(ctx, []interfaces.IaCProvider{provider}, plan)
			normal, strict := alignExitCode(got, false), alignExitCode(got, true)
			switch mode {
			case "unsupported", "invalid":
				if calls.Load() != 0 || peer.calls.Load() != 0 {
					t.Errorf("local refusal made %d RPCs (%d Name), validator handled %d", calls.Load(), names.Load(), peer.calls.Load())
				}
				message := "invalid resource lifecycle metadata"
				if mode == "unsupported" {
					message = interfaces.ErrValidation.Error() + ": provider lacks resource lifecycle support"
				}
				if len(got) != 1 || got[0].Rule != "R-A10" || got[0].Severity != "FAIL" ||
					got[0].Message != message || strings.TrimSpace(got[0].Resource) == "" ||
					strings.Contains(got[0].Resource, "private-ra10") || strings.ContainsAny(got[0].Resource, "\r\n\t") ||
					normal != 1 || strict != 1 {
					t.Errorf("expected one sanitized blocking R-A10 lifecycle finding (findings=%d exits=%d/%d)", len(got), normal, strict)
				}
				return
			case "missing_validator", "nil_plan":
				if len(got) != 0 || calls.Load() != 0 {
					t.Error("expected no finding and no RPC")
				}
				return
			}

			if calls.Load() != 1 || peer.calls.Load() != 1 {
				t.Fatal("expected only one registered ValidatePlan RPC")
			}
			actions := peer.request.Load().GetPlan().GetActions()
			if len(actions) != 2 || actions[0].GetAction() != "create" || actions[0].GetCurrent() != nil ||
				actions[1].GetAction() != "update" || actions[1].GetCurrent().GetProviderId() != "fixture-id" {
				t.Fatal("validator lost the plan actions or current state")
			}
			raw := actions[1].GetCurrent().GetLifecycleJson()
			var state interfaces.ResourceLifecycle
			if mode == "legacy" {
				if len(raw) != 0 {
					t.Error("legacy plan acquired lifecycle metadata")
				}
			} else if json.Unmarshal(raw, &state) != nil || !reflect.DeepEqual(&state, lifecycleState509(generation).Lifecycle) {
				t.Error("validator did not receive the complete lifecycle")
			}
			if mode == "canceled" {
				select {
				case err := <-peer.canceled:
					if !errors.Is(err, context.Canceled) || !errors.Is(ctx.Err(), context.Canceled) {
						t.Error("caller cancellation did not reach the validator")
					}
				case <-time.After(5 * time.Second):
					t.Fatal("validator did not observe cancellation")
				}
			}
			if mode == "transport" || mode == "canceled" {
				if len(got) != 0 {
					t.Error("optional validator RPC error should produce no finding")
				}
				return
			}
			want := AlignFinding{Rule: "R-A10", Severity: "WARN", Resource: "fixture", Message: "remote warning"}
			if len(got) != 1 || got[0] != want || normal != 0 || strict != 1 {
				t.Error("expected the provider warning to block only strict mode")
			}
		})
	}
}

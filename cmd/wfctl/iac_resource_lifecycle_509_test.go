package main

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/iac/providerclient"
	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type lifecycleProvider509 struct {
	pb.UnimplementedIaCProviderRequiredServer
	pb.UnimplementedResourceDriverServer

	mu       sync.Mutex
	planned  *pb.ResourceState
	prior    *interfaces.ResourceState
	ref      interfaces.ResourceRef
	spec     interfaces.ResourceSpec
	wire     int
	updates  int
	fallback int
}

// Return the actual Plan wire state through Import, without a test-side codec.
func (p *lifecycleProvider509) Plan(_ context.Context, req *pb.PlanRequest) (*pb.PlanResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(req.GetCurrent()) != 1 || req.GetCurrent()[0] == nil || len(req.GetDesired()) != 1 {
		return nil, interfaces.ErrValidation
	}
	p.planned = proto.Clone(req.GetCurrent()[0]).(*pb.ResourceState)
	action := &pb.PlanAction{Action: "update", Resource: req.GetDesired()[0], Current: p.planned}
	return &pb.PlanResponse{Plan: &pb.IaCPlan{Id: "plan-509", Actions: []*pb.PlanAction{action}}}, nil
}

func (p *lifecycleProvider509) Import(_ context.Context, req *pb.ImportRequest) (*pb.ImportResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.planned == nil || p.planned.GetProviderId() != req.GetProviderId() || p.planned.GetType() != req.GetResourceType() {
		return nil, interfaces.ErrValidation
	}
	return &pb.ImportResponse{State: proto.Clone(p.planned).(*pb.ResourceState)}, nil
}

func (p *lifecycleProvider509) Update(context.Context, *pb.ResourceUpdateRequest) (*pb.ResourceUpdateResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fallback++
	return nil, interfaces.ErrValidation
}

func (p *lifecycleProvider509) UpdateWithState(_ context.Context, ref interfaces.ResourceRef, spec interfaces.ResourceSpec, prior *interfaces.ResourceState) (*interfaces.ResourceOutput, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.updates++
	p.ref, p.spec, p.prior = ref, spec, prior
	return &interfaces.ResourceOutput{Name: ref.Name, Type: ref.Type, ProviderID: ref.ProviderID, Outputs: map[string]any{"result": "updated"}}, nil
}

func (p *lifecycleProvider509) countUpdates(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if _, ok := req.(*pb.ResourceUpdateRequest); ok {
		p.mu.Lock()
		p.wire++
		p.mu.Unlock()
	}
	return invoke(ctx, method, req, reply, cc, opts...)
}

func lifecycleState509(generation string) *interfaces.ResourceState {
	state := &interfaces.ResourceState{
		ID: "fixture", Name: "fixture", Type: "infra.fixture", ProviderID: "fixture-id",
		Provider: "fixture", ProviderRef: "instance", ConfigHash: "fixture-hash",
		AppliedConfigSource: "apply", AppliedConfig: map[string]any{"generation": "config"},
		Outputs: map[string]any{"generation": "output"}, Dependencies: []string{"dependency"},
	}
	if generation != "" {
		state.Lifecycle = &interfaces.ResourceLifecycle{
			Generation: generation, Phase: interfaces.ResourcePhaseSecretRoutingPending, RoutingCreated: true,
			Secrets: []interfaces.RoutedSecretReference{
				{Key: "first", Store: "primary", Provider: "file", Scope: "directory", Subject: "fixture-a", VerifiedAbsent: true},
				{Key: "second", Store: "secondary", Provider: "file", Scope: "directory", Subject: "fixture-b"},
			},
		}
	}
	return state
}

func requireStateBase509(t *testing.T, path string, got, want *interfaces.ResourceState) {
	t.Helper()
	if got == nil || want == nil {
		if got != want {
			t.Fatalf("%s state presence changed", path)
		}
		return
	}
	actual, expected := *got, *want
	actual.Lifecycle, expected.Lifecycle = nil, nil
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("%s changed non-lifecycle fields", path)
	}
}

func TestResourceStateLifecycle509(t *testing.T) {
	for _, client := range []string{"wfctl", "providerclient"} {
		for _, mode := range []string{"populated", "nil_lifecycle", "absent", "plan_import", "plan_import_legacy"} {
			t.Run(client+"/"+mode, func(t *testing.T) {
				p := new(lifecycleProvider509)
				conn, services := typedSensitiveInputConnection(t, p, grpc.WithUnaryInterceptor(p.countUpdates))
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				var adapter interfaces.IaCProvider
				if client == "wfctl" {
					adapter = newTypedIaCAdapter(conn, services)
				} else {
					adapter = providerclient.New(conn, services)
				}

				planGeneration := "planned"
				if mode == "plan_import_legacy" {
					planGeneration = ""
				}
				stale := lifecycleState509(planGeneration)
				ref := interfaces.ResourceRef{Name: stale.Name, Type: stale.Type, ProviderID: stale.ProviderID}
				spec := interfaces.ResourceSpec{Name: ref.Name, Type: ref.Type, Config: map[string]any{"generation": "desired"}}
				plan, err := adapter.Plan(ctx, []interfaces.ResourceSpec{spec}, []interfaces.ResourceState{*stale})
				if err != nil || plan == nil || plan.ID != "plan-509" || len(plan.Actions) != 1 {
					t.Fatal("Plan did not reach the registered provider")
				}
				if mode == "plan_import" || mode == "plan_import_legacy" {
					got, err := adapter.Import(ctx, ref.ProviderID, ref.Type)
					if err != nil {
						t.Fatal("Import RPC failed")
					}
					want := lifecycleState509(planGeneration)
					current := plan.Actions[0].Current
					requireStateBase509(t, "Plan", current, want)
					requireStateBase509(t, "Import", got, want)
					p.mu.Lock()
					defer p.mu.Unlock()
					if p.wire != 0 || p.updates != 0 || p.fallback != 0 {
						t.Fatal("read-only calls caused an update")
					}
					if !reflect.DeepEqual(current.Lifecycle, want.Lifecycle) {
						t.Errorf("Plan lifecycle mismatch (missing=%t)", current.Lifecycle == nil)
					}
					if !reflect.DeepEqual(got.Lifecycle, want.Lifecycle) {
						t.Errorf("Import lifecycle mismatch (missing=%t)", got.Lifecycle == nil)
					}
					return
				}

				driver, err := adapter.ResourceDriver(ref.Type)
				if err != nil {
					t.Fatal("resource driver unavailable")
				}
				updater, ok := driver.(interfaces.ResourceStateUpdater)
				if !ok {
					t.Fatal("state-aware driver unavailable")
				}
				var prior, want *interfaces.ResourceState
				var out *interfaces.ResourceOutput
				if mode == "absent" {
					out, err = driver.Update(ctx, ref, spec)
				} else {
					generation := "current"
					if mode == "nil_lifecycle" {
						generation = ""
					}
					prior, want = lifecycleState509(generation), lifecycleState509(generation)
					out, err = updater.UpdateWithState(ctx, ref, spec, prior)
				}
				p.mu.Lock()
				defer p.mu.Unlock()
				if err != nil || out == nil || p.wire != 1 || p.updates != 1 || p.fallback != 0 || p.ref != ref || !reflect.DeepEqual(p.spec, spec) {
					t.Fatal("expected exactly one intended SDK state update")
				}
				if out.Name != ref.Name || out.Type != ref.Type || out.ProviderID != ref.ProviderID || !reflect.DeepEqual(out.Outputs, map[string]any{"result": "updated"}) {
					t.Fatal("unexpected update result")
				}
				if !reflect.DeepEqual(prior, want) || !reflect.DeepEqual(stale, lifecycleState509("planned")) {
					t.Fatal("caller state changed")
				}
				requireStateBase509(t, "Update", p.prior, want)
				if want != nil && !reflect.DeepEqual(p.prior.Lifecycle, want.Lifecycle) {
					t.Fatalf("Update lifecycle mismatch (missing=%t)", p.prior.Lifecycle == nil)
				}
				if mode == "populated" {
					p.prior.Lifecycle.Generation = "changed"
					p.prior.Lifecycle.Secrets[1].Subject = "changed"
					if !reflect.DeepEqual(prior, want) {
						t.Fatal("SDK lifecycle shares nested storage with the caller")
					}
				}
			})
		}
	}
}

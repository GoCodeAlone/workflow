package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/iac/providerclient"
	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"google.golang.org/grpc"
)

func lifecycleAdapter509(t *testing.T, client string, peer any, omit bool, opts ...grpc.DialOption) interfaces.IaCProvider {
	t.Helper()
	conn, services := typedSensitiveInputConnection(t, peer, opts...)
	name := pb.ResourceLifecycleSupport_ServiceDesc.ServiceName
	if !services[name] {
		t.Fatal("SDK did not advertise lifecycle support")
	}
	if omit {
		delete(services, name)
	}
	if client == "wfctl" {
		return newTypedIaCAdapter(conn, services)
	}
	return providerclient.New(conn, services)
}

// Neither response depends on prior state sent by the client.
type lifecycleReplies509 struct {
	*lifecycleProvider509
	body    string
	plans   atomic.Int32
	imports atomic.Int32
}

func (p *lifecycleReplies509) state() *pb.ResourceState {
	return &pb.ResourceState{Name: "fixture", Type: "infra.fixture", ProviderId: "fixture-id", LifecycleJson: []byte(p.body)}
}

func (p *lifecycleReplies509) Plan(context.Context, *pb.PlanRequest) (*pb.PlanResponse, error) {
	p.plans.Add(1)
	action := &pb.PlanAction{Action: "update", Resource: &pb.ResourceSpec{Name: "fixture", Type: "infra.fixture"}, Current: p.state()}
	return &pb.PlanResponse{Plan: &pb.IaCPlan{Actions: []*pb.PlanAction{action}}}, nil
}

func (p *lifecycleReplies509) Import(context.Context, *pb.ImportRequest) (*pb.ImportResponse, error) {
	p.imports.Add(1)
	state := p.state()
	state.LifecycleJson = []byte(strings.Replace(p.body, `"wire"`, `"imported"`, 1))
	return &pb.ImportResponse{State: state}, nil
}

func TestResourceLifecycleInbound509(t *testing.T) {
	const valid = `{"generation":"wire","phase":"secret_routing_pending","routing_created":true,"secrets":[` +
		`{"key":"first","store":"primary","provider":"file","scope":"directory","subject":"fixture-a","verified_absent":true},` +
		`{"key":"second","store":"secondary","provider":"file","scope":"directory","subject":"fixture-b"}]}`
	for _, client := range []string{"wfctl", "providerclient"} {
		for _, tc := range []struct{ name, body string }{
			{"valid", valid},
			{"unknown", `{"generation":"wire","phase":"active","private-field-509":true}`},
			{"private", `{"generation":"wire","phase":"active","secrets":[{"key":"k","provider":"env","scope":"process","value":"private-509"}]}`},
			{"trailing", valid + ` {"extra":"private-509"}`},
			{"malformed", `{"generation":"private-509`},
		} {
			t.Run(client+"/"+tc.name, func(t *testing.T) {
				p := &lifecycleReplies509{lifecycleProvider509: new(lifecycleProvider509), body: tc.body}
				adapter := lifecycleAdapter509(t, client, p, false)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				spec := interfaces.ResourceSpec{Name: "fixture", Type: "infra.fixture"}
				plan, planErr := adapter.Plan(ctx, []interfaces.ResourceSpec{spec}, nil)
				state, importErr := adapter.Import(ctx, "fixture-id", spec.Type)
				if p.plans.Load() != 1 || p.imports.Load() != 1 {
					t.Fatal("expected one registered Plan and Import")
				}
				if tc.name == "valid" {
					want := lifecycleState509("wire").Lifecycle
					if planErr != nil || plan == nil || len(plan.Actions) != 1 || plan.Actions[0].Current == nil || !reflect.DeepEqual(plan.Actions[0].Current.Lifecycle, want) {
						t.Error("Plan lost lifecycle evidence")
					}
					if importErr != nil || state == nil || !reflect.DeepEqual(state.Lifecycle, lifecycleState509("imported").Lifecycle) {
						t.Error("Import lost lifecycle evidence")
					}
					return
				}
				safe := func(err error) bool {
					return errors.Is(err, interfaces.ErrValidation) && err.Error() == interfaces.ErrValidation.Error()+": invalid IaC state lifecycle metadata"
				}
				if plan != nil || !safe(planErr) {
					t.Error("Plan must return only a sanitized validation error")
				}
				if state != nil || !safe(importErr) {
					t.Error("Import must return only a sanitized validation error")
				}
			})
		}
	}
}

func TestResourceLifecycleCompatibility509(t *testing.T) {
	for _, client := range []string{"wfctl", "providerclient"} {
		t.Run(client, func(t *testing.T) {
			p := new(lifecycleProvider509)
			var calls atomic.Int32
			count := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				calls.Add(1)
				return invoke(ctx, method, req, reply, cc, opts...)
			}
			adapter := lifecycleAdapter509(t, client, p, true, grpc.WithUnaryInterceptor(count))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			prior := lifecycleState509("current")
			ref := interfaces.ResourceRef{Name: prior.Name, Type: prior.Type, ProviderID: prior.ProviderID}
			spec := interfaces.ResourceSpec{Name: ref.Name, Type: ref.Type, Config: map[string]any{"generation": "desired"}}
			driver, err := adapter.ResourceDriver(ref.Type)
			updater, ok := driver.(interfaces.ResourceStateUpdater)
			if err != nil || !ok {
				t.Fatal("missing state-aware driver")
			}
			refused := func(err error) bool {
				return errors.Is(err, interfaces.ErrProviderMethodUnimplemented) || errors.Is(err, interfaces.ErrValidation)
			}
			plan, err := adapter.Plan(ctx, []interfaces.ResourceSpec{spec}, []interfaces.ResourceState{*prior})
			if plan != nil || !refused(err) {
				t.Error("Plan did not reject unsupported lifecycle state")
			}
			out, err := updater.UpdateWithState(ctx, ref, spec, prior)
			if out != nil || !refused(err) {
				t.Error("Update did not reject unsupported lifecycle state")
			}
			p.mu.Lock()
			untouched := p.planned == nil && p.updates == 0 && p.fallback == 0
			p.mu.Unlock()
			if calls.Load() != 0 || !untouched || !reflect.DeepEqual(prior, lifecycleState509("current")) {
				t.Fatal("unsupported lifecycle reached the wire or changed caller state")
			}

			legacy := lifecycleState509("")
			plan, err = adapter.Plan(ctx, []interfaces.ResourceSpec{spec}, []interfaces.ResourceState{*legacy})
			if err != nil || plan == nil || len(plan.Actions) != 1 || !reflect.DeepEqual(plan.Actions[0].Current, legacy) {
				t.Fatal("legacy Plan lost state")
			}
			out, err = updater.UpdateWithState(ctx, ref, spec, legacy)
			p.mu.Lock()
			defer p.mu.Unlock()
			if err != nil || out == nil || calls.Load() != 2 || p.updates != 1 || p.fallback != 0 || !reflect.DeepEqual(p.prior, lifecycleState509("")) {
				t.Fatal("expected one legacy Plan and one SDK update preserving prior state")
			}
		})
	}
}

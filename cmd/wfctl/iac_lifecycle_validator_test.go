package main

import (
	"context"
	"encoding/json"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
)

type lifecycleValidator509 struct {
	*lifecycleProvider509
	pb.UnimplementedIaCProviderValidatorServer
	calls atomic.Int32
}

func (v *lifecycleValidator509) ValidatePlan(_ context.Context, req *pb.ValidatePlanRequest) (*pb.ValidatePlanResponse, error) {
	v.calls.Add(1)
	actions := req.GetPlan().GetActions()
	if len(actions) != 1 || actions[0].GetCurrent() == nil {
		return nil, interfaces.ErrValidation
	}
	raw := actions[0].GetCurrent().GetLifecycleJson()
	message := "absent"
	if len(raw) != 0 {
		var got interfaces.ResourceLifecycle
		if json.Unmarshal(raw, &got) != nil || !reflect.DeepEqual(&got, lifecycleState509("validated").Lifecycle) {
			return nil, interfaces.ErrValidation
		}
		message = "validated"
	}
	return &pb.ValidatePlanResponse{Diagnostics: []*pb.PlanDiagnostic{{Message: message}}}, nil
}

func TestResourceLifecycleValidator509(t *testing.T) {
	for _, mode := range []string{"validated", "absent", "unsupported", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			peer := &lifecycleValidator509{lifecycleProvider509: new(lifecycleProvider509)}
			omit := mode == "unsupported" || mode == "absent"
			validator, ok := lifecycleAdapter509(t, "wfctl", peer, omit).(interfaces.ProviderValidator)
			if !ok {
				t.Fatal("missing wfctl validator")
			}
			current := lifecycleState509("validated")
			switch mode {
			case "absent":
				current.Lifecycle = nil
			case "invalid":
				current.Lifecycle.Phase = "invalid-fixture-phase"
			}
			plan := &interfaces.IaCPlan{Actions: []interfaces.PlanAction{{
				Action: "update", Resource: interfaces.ResourceSpec{Name: current.Name, Type: current.Type}, Current: current,
			}}}
			diags := validator.ValidatePlan(plan)
			if len(diags) != 1 {
				t.Fatal("expected one validation diagnostic")
			}
			if mode == "invalid" || mode == "unsupported" {
				want := "invalid resource lifecycle metadata"
				if mode == "unsupported" {
					want = interfaces.ErrValidation.Error() + ": provider lacks resource lifecycle support"
				}
				if peer.calls.Load() != 0 || diags[0].Severity != interfaces.PlanDiagnosticError || diags[0].Message != want {
					t.Fatal("expected local refusal with a sanitized diagnostic")
				}
			} else if peer.calls.Load() != 1 || diags[0].Message != mode {
				t.Fatal("expected validator to receive the complete current state")
			}
		})
	}
}

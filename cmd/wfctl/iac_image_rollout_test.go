package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type imageRolloutFixture struct {
	pb.UnimplementedIaCProviderImageRollouterServer
	updates, observations int
	request               *pb.ExistingImageRolloutRequest
	deployment            string
	fail                  bool
}

func (f *imageRolloutFixture) UpdateExistingImage(_ context.Context, req *pb.ExistingImageRolloutRequest) (*pb.ExistingImageRolloutResult, error) {
	f.updates++
	f.request = req
	if f.fail {
		return nil, status.Error(codes.Unavailable, "synthetic secret sentinel")
	}
	return &pb.ExistingImageRolloutResult{Status: pb.ExistingImageRolloutStatus_EXISTING_IMAGE_ROLLOUT_STATUS_SUBMITTED, PreviousDeploymentId: req.ExpectedActiveDeploymentId, DeploymentId: "new-deployment", ImageDigest: req.NewDigest}, nil
}
func (f *imageRolloutFixture) ObserveExistingImage(_ context.Context, req *pb.ExistingImageObservationRequest) (*pb.ExistingImageRolloutResult, error) {
	f.observations++
	f.request = req.Rollout
	f.deployment = req.DeploymentId
	return &pb.ExistingImageRolloutResult{Status: pb.ExistingImageRolloutStatus_EXISTING_IMAGE_ROLLOUT_STATUS_CONFIRMED, PreviousDeploymentId: req.Rollout.ExpectedActiveDeploymentId, DeploymentId: req.DeploymentId, ImageDigest: req.Rollout.NewDigest}, nil
}

func TestTypedExistingImageRollout(t *testing.T) {
	req := interfaces.ExistingImageRolloutRequest{
		Target:                     interfaces.ResourceRef{Name: "app", Type: "infra.container_service", ProviderID: "exact-app"},
		ExpectedActiveDeploymentID: "prior-deployment", ComponentKind: "service", ComponentName: "server",
		Repository: "ghcr.io/example/server", ExpectedTag: "prior-tag", ExpectedActiveDigest: "sha256:" + strings.Repeat("a", 64), NewDigest: "sha256:" + strings.Repeat("b", 64),
	}
	t.Run("missing", func(t *testing.T) {
		a := fixtureTypedAdapter{}.build(t)
		if _, err := a.UpdateExistingImage(t.Context(), req); !errors.Is(err, interfaces.ErrProviderMethodUnimplemented) {
			t.Fatalf("missing mutation capability: %v", err)
		}
		if _, err := a.ObserveExistingImage(t.Context(), interfaces.ExistingImageObservationRequest{Rollout: req}); !errors.Is(err, interfaces.ErrProviderMethodUnimplemented) {
			t.Fatalf("missing observation capability: %v", err)
		}
	})
	t.Run("roundtrip distinct methods", func(t *testing.T) {
		f := &imageRolloutFixture{}
		a := fixtureTypedAdapter{ImageRollouter: f}.build(t)
		bad := req
		bad.Target.ProviderID = ""
		if _, err := a.UpdateExistingImage(t.Context(), bad); !errors.Is(err, interfaces.ErrValidation) || f.updates != 0 {
			t.Fatalf("invalid request reached provider: %v", err)
		}
		got, err := a.UpdateExistingImage(t.Context(), req)
		if err != nil || got.Status != interfaces.ExistingImageRolloutSubmitted || f.updates != 1 || f.observations != 0 || f.request.GetTarget().GetProviderId() != req.Target.ProviderID || f.request.GetComponentName() != req.ComponentName || f.request.GetExpectedTag() != req.ExpectedTag || f.request.GetExpectedActiveDigest() != req.ExpectedActiveDigest || f.request.GetNewDigest() != req.NewDigest {
			t.Fatalf("update contract mismatch: %v, %+v", err, got)
		}
		got, err = a.ObserveExistingImage(t.Context(), interfaces.ExistingImageObservationRequest{Rollout: req, DeploymentID: got.DeploymentID})
		if err != nil || got.Status != interfaces.ExistingImageRolloutConfirmed || f.updates != 1 || f.observations != 1 || f.deployment != "new-deployment" {
			t.Fatalf("observation contract mismatch: %v, %+v", err, got)
		}
	})
	t.Run("mutation uncertainty", func(t *testing.T) {
		f := &imageRolloutFixture{fail: true}
		a := fixtureTypedAdapter{ImageRollouter: f}.build(t)
		got, err := a.UpdateExistingImage(t.Context(), req)
		if err == nil || strings.Contains(err.Error(), "secret sentinel") || got == nil || got.Status != interfaces.ExistingImageRolloutUncertain || f.updates != 1 || f.observations != 0 {
			t.Fatalf("uncertain request retried or leaked error: %v, %+v", err, got)
		}
	})
}

package main

import (
	"context"
	"errors"
	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
)

var _ interfaces.ProviderImageRollouter = (*typedIaCAdapter)(nil)

func existingImageRolloutToPB(req interfaces.ExistingImageRolloutRequest) *pb.ExistingImageRolloutRequest {
	return &pb.ExistingImageRolloutRequest{Target: refToPB(req.Target), ExpectedActiveDeploymentId: req.ExpectedActiveDeploymentID, ComponentKind: req.ComponentKind, ComponentName: req.ComponentName, Repository: req.Repository, ExpectedTag: req.ExpectedTag, ExpectedDigest: req.ExpectedDigest, ExpectedActiveDigest: req.ExpectedActiveDigest, NewDigest: req.NewDigest}
}

func existingImageRolloutFromPB(req interfaces.ExistingImageRolloutRequest, r *pb.ExistingImageRolloutResult) (*interfaces.ExistingImageRolloutResult, error) {
	if r == nil {
		return nil, interfaces.ErrValidation
	}
	out := &interfaces.ExistingImageRolloutResult{PreviousDeploymentID: r.PreviousDeploymentId, DeploymentID: r.DeploymentId, ImageDigest: r.ImageDigest}
	switch r.Status {
	case pb.ExistingImageRolloutStatus_EXISTING_IMAGE_ROLLOUT_STATUS_HELD:
		out.Status = interfaces.ExistingImageRolloutHeld
	case pb.ExistingImageRolloutStatus_EXISTING_IMAGE_ROLLOUT_STATUS_UNCHANGED:
		out.Status = interfaces.ExistingImageRolloutUnchanged
	case pb.ExistingImageRolloutStatus_EXISTING_IMAGE_ROLLOUT_STATUS_SUBMITTED:
		out.Status = interfaces.ExistingImageRolloutSubmitted
	case pb.ExistingImageRolloutStatus_EXISTING_IMAGE_ROLLOUT_STATUS_CONFIRMED:
		out.Status = interfaces.ExistingImageRolloutConfirmed
	case pb.ExistingImageRolloutStatus_EXISTING_IMAGE_ROLLOUT_STATUS_UNCERTAIN:
		out.Status = interfaces.ExistingImageRolloutUncertain
	}
	if err := out.ValidateFor(req); err != nil {
		return nil, err
	}
	return out, nil
}

func (a *typedIaCAdapter) UpdateExistingImage(ctx context.Context, req interfaces.ExistingImageRolloutRequest) (*interfaces.ExistingImageRolloutResult, error) {
	if a.imageRollouter == nil {
		return nil, unimplementedOptional(iacServiceImageRollouter)
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := a.imageRollouter.UpdateExistingImage(ctx, existingImageRolloutToPB(req))
	if err == nil {
		if out, decodeErr := existingImageRolloutFromPB(req, r); decodeErr == nil {
			return out, nil
		}
	}
	// An RPC error or invalid response after dispatch is ambiguous. Do not
	// relay provider text (which can contain spec/secret values) or retry.
	return &interfaces.ExistingImageRolloutResult{Status: interfaces.ExistingImageRolloutUncertain, PreviousDeploymentID: req.ExpectedActiveDeploymentID}, interfaces.ErrExistingImageRolloutUncertain
}

func (a *typedIaCAdapter) ObserveExistingImage(ctx context.Context, req interfaces.ExistingImageObservationRequest) (*interfaces.ExistingImageRolloutResult, error) {
	if a.imageRollouter == nil {
		return nil, unimplementedOptional(iacServiceImageRollouter)
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := a.imageRollouter.ObserveExistingImage(ctx, &pb.ExistingImageObservationRequest{Rollout: existingImageRolloutToPB(req.Rollout), DeploymentId: req.DeploymentID})
	if err != nil {
		return nil, errors.New("existing image observation unavailable")
	}
	out, err := existingImageRolloutFromPB(req.Rollout, r)
	if err != nil {
		return nil, err
	}
	if req.DeploymentID != "" && out.DeploymentID != "" && req.DeploymentID != out.DeploymentID {
		return nil, interfaces.ErrValidation
	}
	return out, nil
}

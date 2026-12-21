package interfaces

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

type ExistingImageRolloutStatus string

const (
	ExistingImageRolloutHeld      ExistingImageRolloutStatus = "held"
	ExistingImageRolloutUnchanged ExistingImageRolloutStatus = "unchanged"
	ExistingImageRolloutSubmitted ExistingImageRolloutStatus = "submitted"
	ExistingImageRolloutConfirmed ExistingImageRolloutStatus = "confirmed"
	ExistingImageRolloutUncertain ExistingImageRolloutStatus = "uncertain"
)

var ErrExistingImageRolloutUncertain = errors.New("existing image rollout outcome uncertain; observe before any further mutation")
var imageRolloutDigest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
var imageRolloutTag = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$")

// ExistingImageRolloutRequest targets an existing named component within an
// exact provider resource and deployment. The image repository never changes.
// The desired selector (tag or digest) and observed active digest are separate.
type ExistingImageRolloutRequest struct {
	Target                     ResourceRef
	ExpectedActiveDeploymentID string
	ComponentKind              string
	ComponentName              string
	Repository                 string
	ExpectedTag                string
	ExpectedDigest             string
	ExpectedActiveDigest       string
	NewDigest                  string
}

func imageRolloutToken(v string) bool {
	return len(v) > 0 && len(v) <= 1024 && strings.IndexFunc(v, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }) < 0
}

func (r ExistingImageRolloutRequest) Validate() error {
	for _, v := range []string{r.Target.Name, r.Target.Type, r.Target.ProviderID, r.ExpectedActiveDeploymentID, r.ComponentKind, r.ComponentName, r.Repository} {
		if !imageRolloutToken(v) {
			return fmt.Errorf("%w: incomplete image rollout identity", ErrValidation)
		}
	}
	// A repository may contain a registry port, never a selector in its
	// final path segment; selectors belong only in the dedicated fields.
	finalSegment := r.Repository[strings.LastIndexByte(r.Repository, '/')+1:]
	if strings.ContainsAny(r.Repository, "@?#\\") || strings.Contains(r.Repository, "://") ||
		finalSegment == "" || strings.Contains(finalSegment, ":") ||
		(r.ExpectedTag == "") == (r.ExpectedDigest == "") ||
		(r.ExpectedTag != "" && !imageRolloutTag.MatchString(r.ExpectedTag)) ||
		(r.ExpectedDigest != "" && !imageRolloutDigest.MatchString(r.ExpectedDigest)) ||
		!imageRolloutDigest.MatchString(r.ExpectedActiveDigest) || !imageRolloutDigest.MatchString(r.NewDigest) {
		return fmt.Errorf("%w: invalid image rollout selector", ErrValidation)
	}
	return nil
}

// ExistingImageObservationRequest never authorizes a mutation. DeploymentID
// is the known submitted deployment when available; absent on a lost response.
type ExistingImageObservationRequest struct {
	Rollout      ExistingImageRolloutRequest
	DeploymentID string
}

func (r ExistingImageObservationRequest) Validate() error {
	if err := r.Rollout.Validate(); err != nil {
		return err
	}
	if r.DeploymentID != "" && !imageRolloutToken(r.DeploymentID) {
		return fmt.Errorf("%w: invalid deployment identity", ErrValidation)
	}
	return nil
}

// ExistingImageRolloutResult contains only identifiers and typed status; no
// raw configuration, logs, credentials, or provider error text. Submitted
// identifies the target, confirmed attests it is active. Held/uncertain never
// authorize retry. Unchanged requires an already-active exact desired digest.
type ExistingImageRolloutResult struct {
	Status               ExistingImageRolloutStatus
	PreviousDeploymentID string
	DeploymentID         string
	ImageDigest          string
}

func (r ExistingImageRolloutResult) ValidateFor(req ExistingImageRolloutRequest) error {
	valid := r.PreviousDeploymentID == req.ExpectedActiveDeploymentID
	switch r.Status {
	case ExistingImageRolloutHeld, ExistingImageRolloutUncertain:
		valid = valid && (r.DeploymentID == "" || imageRolloutToken(r.DeploymentID)) && (r.ImageDigest == "" || r.ImageDigest == req.NewDigest)
	case ExistingImageRolloutSubmitted, ExistingImageRolloutConfirmed:
		valid = valid && imageRolloutToken(r.DeploymentID) && r.DeploymentID != r.PreviousDeploymentID && r.ImageDigest == req.NewDigest
	case ExistingImageRolloutUnchanged:
		valid = valid && r.DeploymentID == r.PreviousDeploymentID && r.ImageDigest == req.NewDigest && req.ExpectedActiveDigest == req.NewDigest && req.ExpectedDigest == req.NewDigest
	default:
		valid = false
	}
	if !valid {
		return fmt.Errorf("%w: invalid image rollout result", ErrValidation)
	}
	return nil
}

// ProviderImageRollouter is optional. Absence means unsupported; callers must
// never fall back to generic Update/Create. Implementations must serialize
// against their owned deployment writer, fail closed on pending or drift,
// preserve all non-target configuration and submit at most one mutation.
// Reconcile loss of a response through the read-only observation method;
// provider CAS can strengthen concurrency guarantees but is not assumed.
// Never log raw app specs, credentials or provider response bodies, including
// debug logging; receipts contain only the bounded typed result.
type ProviderImageRollouter interface {
	UpdateExistingImage(context.Context, ExistingImageRolloutRequest) (*ExistingImageRolloutResult, error)
	ObserveExistingImage(context.Context, ExistingImageObservationRequest) (*ExistingImageRolloutResult, error)
}

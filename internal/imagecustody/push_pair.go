package imagecustody

import (
	"context"
	"errors"
	"io"
	"sync/atomic"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/plugin/registry"
)

var ErrPairPushUnproved = errors.New("image pair guarded publication unproved")

// PairDestination is an independently approved deployment destination, not
// a tag inferred from an archive or a caller-provided registry override.
type PairDestination struct {
	Role, Container, Registry, Provider, RegistryPath, Tag string
}

// PairLocalImage carries facts from an independently held local image,
// materialized from the verified capture without rebuilding. The caller must
// establish this authority, including actual config digest and daemon image
// ID, before preparing a pair. These are distinct identities.
type PairLocalImage struct {
	Destination  PairDestination
	ConfigDigest string
	Request      registry.GuardedPushRequest
}

type pairPushJob struct {
	destination PairDestination
	config      registry.ProviderConfig
	provider    registry.GuardedPushPreflightProvider
	request     registry.GuardedPushRequest
}

// PreparedPairPush is inert until explicitly invoked by a trusted owner.
// It cannot authenticate CI Expected facts, materialize archives or authorize
// publication. The caller retains immutable artifact, local image and
// credential custody and must independently verify each remote manifest and
// qualified config before considering any deployment. No CLI selects this yet.
type PreparedPairPush struct {
	receipt                Receipt
	expectedArtifactDigest string
	expectedArtifactID     uint64
	expectedArtifactSize   int64
	jobs                   [2]pairPushJob
	used                   *atomic.Bool
}

type PairPushDisposition string

const (
	PairPushNotAttempted        PairPushDisposition = "not_attempted"
	PairPushRefusedBeforeEffect PairPushDisposition = "refused_before_effect"
	PairPushUnknown             PairPushDisposition = "unknown"
	PairPushReceiptUnverified   PairPushDisposition = "receipt_unverified"
)

type PairPushObservation struct {
	Role        string
	Disposition PairPushDisposition
	Receipt     *registry.GuardedPushReceipt
}

// A result deliberately has no success or deployable bit. Even two guarded
// receipts require separate registered-owner remote readback. A refusal or
// unknown after a preceding receipt is a partial observation, not rollback.
type PairPushResult struct {
	Source                    Source
	CaptureID, ArtifactDigest string
	ArtifactID                uint64
	ArtifactSize              int64
	Observations              [2]PairPushObservation
}

// PreparePairPush authenticates the bundle bytes against trusted expected
// facts and validates the entire exact two-role dispatch plan before a push.
// Independently approved destinations must not be derived from candidates.
// The owner must retain immutable local custody across this operation.
func PreparePairPush(artifact io.ReaderAt, expected Expected, limits Limits, ci *config.CIConfig, approved, selected []PairDestination, local []PairLocalImage) (*PreparedPairPush, error) {
	refuse := func() (*PreparedPairPush, error) { return nil, ErrPairPushUnproved }
	if artifact == nil || ci == nil || ci.Build == nil || len(approved) != 2 || len(selected) != 2 || len(local) != 2 {
		return refuse()
	}
	receipt, err := VerifyBundle(artifact, expected, limits)
	if err != nil {
		return refuse()
	}
	positions := map[string]int{"app": 0, "migrate": 1}
	var destinations [2]PairDestination
	var approvedRoles, selectedRoles, localRoles [2]bool
	for _, d := range approved {
		i, ok := positions[d.Role]
		if !ok || approvedRoles[i] || d.Container == "" || d.Registry == "" || d.Provider == "" || d.RegistryPath == "" || d.Tag == "" {
			return refuse()
		}
		approvedRoles[i], destinations[i] = true, d
	}
	if destinations[0].Container == destinations[1].Container {
		return refuse()
	}
	for _, d := range selected {
		i, ok := positions[d.Role]
		if !ok || selectedRoles[i] || destinations[i] != d {
			return refuse()
		}
		selectedRoles[i] = true
	}
	registries := make(map[string]config.CIRegistry, len(ci.Registries))
	for _, r := range ci.Registries {
		if _, exists := registries[r.Name]; exists || r.Name == "" {
			return refuse()
		}
		registries[r.Name] = r
	}
	containers := make(map[string]config.CIContainerTarget, len(ci.Build.Containers))
	for i := range ci.Build.Containers {
		target := &ci.Build.Containers[i]
		if _, exists := containers[target.Name]; exists || target.Name == "" {
			return refuse()
		}
		containers[target.Name] = *target
	}
	plan := &PreparedPairPush{receipt: receipt, expectedArtifactDigest: expected.ArtifactDigest, expectedArtifactID: expected.ArtifactID, expectedArtifactSize: expected.ArtifactSize, used: &atomic.Bool{}}
	configs := [2]string{receipt.App.Witness.Config, receipt.Migrate.Witness.Config}
	for j := range local {
		l := &local[j]
		d, request := l.Destination, l.Request
		i, ok := positions[d.Role]
		if !ok || localRoles[i] || destinations[i] != d || l.ConfigDigest != configs[i] {
			return refuse()
		}
		localRoles[i] = true
		target, ok := containers[d.Container]
		if !ok || target.External || target.Source != nil || target.Tag != d.Tag || len(target.PushTo) != 1 || target.PushTo[0] != d.Registry {
			return refuse()
		}
		reg, ok := registries[d.Registry]
		// The explicitly owned Docker ConfigDir is the only credential
		// route for this contract. No unapproved provider API override,
		// auth source or retention action can cross the approved target.
		if !ok || reg.Type != d.Provider || reg.Path != d.RegistryPath || reg.APIBaseURL != "" || reg.Auth != nil || reg.Retention != nil ||
			request.ImageRef != reg.Path+"/"+target.Name+":"+target.Tag || !registry.ValidGuardedPushRequest(request) {
			return refuse()
		}
		owner, ok := registry.Get(reg.Type)
		if !ok || owner.Name() != reg.Type {
			return refuse()
		}
		guarded, ok := owner.(registry.GuardedPushPreflightProvider)
		if !ok {
			return refuse()
		}
		// All optional pointer-bearing settings are refused above. The
		// retained value contains only the approved immutable strings.
		providerConfig := registry.ProviderConfig{Registry: reg}
		if guarded.ValidateGuardedPush(providerConfig, request) != nil {
			return refuse()
		}
		plan.jobs[i] = pairPushJob{destination: d, config: providerConfig, provider: guarded, request: request}
	}
	if plan.jobs[0].request.ImageRef == plan.jobs[1].request.ImageRef ||
		(plan.jobs[0].request.DaemonID == plan.jobs[1].request.DaemonID && plan.jobs[0].request.ImageID == plan.jobs[1].request.ImageID && configs[0] != configs[1]) {
		return refuse()
	}
	return plan, nil
}

// PushOnce consumes the exact prepared plan even if its first operation is
// refused. No absent owner, unknown response or partial result permits replay.
// The registered provider rechecks its current local custody before each push.
func (plan *PreparedPairPush) PushOnce(ctx context.Context) (PairPushResult, error) {
	result := PairPushResult{Observations: [2]PairPushObservation{
		{Role: "app", Disposition: PairPushNotAttempted},
		{Role: "migrate", Disposition: PairPushNotAttempted},
	}}
	if plan == nil || plan.used == nil || !plan.used.CompareAndSwap(false, true) || ctx == nil || ctx.Err() != nil {
		return result, ErrPairPushUnproved
	}
	result.Source, result.CaptureID = plan.receipt.Source, plan.receipt.CaptureID
	result.ArtifactDigest, result.ArtifactID, result.ArtifactSize = plan.expectedArtifactDigest, plan.expectedArtifactID, plan.expectedArtifactSize
	for i := range plan.jobs {
		job := &plan.jobs[i]
		if ctx.Err() != nil {
			return result, ErrPairPushUnproved
		}
		observed := &result.Observations[i]
		receipt, err := job.provider.PushGuarded(registry.NewContext(ctx, io.Discard, false), job.config, job.request)
		if err != nil {
			observed.Disposition = PairPushUnknown
			// Only a direct, exact typed refusal proves no push was
			// attempted. Joined or wrapped errors can carry conflicting
			// facts; any such response remains unknown.
			if refusal, ok := err.(registry.GuardedPushFailure); ok && refusal.Valid() && !refusal.Attempted {
				observed.Disposition = PairPushRefusedBeforeEffect
			}
			return result, ErrPairPushUnproved
		}
		if ctx.Err() != nil || !registry.ValidGuardedPushReceipt(receipt, job.request, job.destination.Provider) {
			observed.Disposition = PairPushUnknown
			return result, ErrPairPushUnproved
		}
		observed.Disposition, observed.Receipt = PairPushReceiptUnverified, &receipt
	}
	return result, nil
}

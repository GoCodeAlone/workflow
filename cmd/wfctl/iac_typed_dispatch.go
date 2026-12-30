package main

// Typed drift checks share the message conversions in iac_typed_adapter.go.
// Plan validation also needs the adapter's lifecycle capability check, so
// its callers use typedIaCAdapter.validatePlan directly.

import (
	"context"
	"fmt"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
)

// detectDriftConfigTyped invokes IaCProviderDriftConfigDetector.DetectDriftConfig
// via the supplied typed client and converts the response into the
// engine-side []interfaces.DriftResult shape callers consume.
//
// Used by `wfctl infra status drift` and `wfctl infra apply --refresh`
// as the typed replacement for the legacy
// `provider.(interfaces.DriftConfigDetector).DetectDriftWithSpecs(...)`
// dispatch.
func detectDriftConfigTyped(ctx context.Context, cli pb.IaCProviderDriftConfigDetectorClient, refs []interfaces.ResourceRef, specs map[string]interfaces.ResourceSpec) ([]interfaces.DriftResult, error) {
	pbSpecs := make(map[string]*pb.ResourceSpec, len(specs))
	for k, s := range specs {
		ps, err := specToPB(s)
		if err != nil {
			// Per code-review MINOR-2 (PR 618 round 4): name the offending
			// spec key so post-mortem debugging doesn't require crashing
			// through the marshalling helpers to find which entry in the
			// per-resource map blew up.
			return nil, fmt.Errorf("specToPB %q: %w", k, err)
		}
		pbSpecs[k] = ps
	}
	resp, err := cli.DetectDriftConfig(ctx, &pb.DetectDriftConfigRequest{
		Refs:  refsToPB(refs),
		Specs: pbSpecs,
	})
	if err != nil {
		// Per code-review IMPORTANT-1 (PR 618 round 4): translate
		// codes.Unimplemented at the wire boundary to
		// interfaces.ErrProviderMethodUnimplemented so callers using
		// errors.Is to detect "optional capability absent at runtime"
		// keep the signal. Without this, a plugin that registered the
		// IaCProviderDriftConfigDetector service but returns Unimplemented
		// at the RPC level (e.g., a provider whose DriftConfigDetector
		// is wired but the underlying driver doesn't support the
		// resource type) would surface as a generic gRPC error rather
		// than the iterate-and-skip sentinel. ADR-0028 §Migration's
		// "Strict-mode invariant translation" depends on this.
		return nil, translateRPCErr(err)
	}
	return driftsFromPB(resp.GetDrifts())
}

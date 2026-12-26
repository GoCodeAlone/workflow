package main

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

// Inert production reader adapter. No CLI registration, registry mutation,
// report publishing, or invocation authorization is provided by this phase.
// The first eligible role is the existing full GitHub provider plugin only.
type registrySyncPublicTemplateEvidence struct {
	Evidence                       registrySyncTemplateEvidence
	TreeSHA, BlobSHA, SourceDigest string
}
type registrySyncPublicMetadataRead func(context.Context, string, string) (plugincustody.PublicTemplateMetadata, error)

func registrySyncVerifyPublicTemplateRelease(ctx context.Context, repo, catalog, tag string, explicitTarget, fix, report, verifyCaps bool) (registrySyncPublicTemplateEvidence, error) {
	return registrySyncVerifyPublicTemplateWithReader(ctx, repo, catalog, tag, explicitTarget, fix, report, verifyCaps, plugincustody.ReadPublicTemplateMetadata, plugincustody.FetchPublicReleaseAsset)
}

// Private deterministic test seam; production always uses the fixed public
// readers above. Preserve v1 and the existing exact six-archive assembly.
// Two independently fetched views are evidence of observed equality, not an
// atomic GitHub snapshot or a guarantee of future immutability.
func registrySyncVerifyPublicTemplateWithReader(ctx context.Context, repo, catalog, tag string, explicitTarget, fix, report, verifyCaps bool, read registrySyncPublicMetadataRead, fetch registrySyncTemplateFetch) (registrySyncPublicTemplateEvidence, error) {
	var out registrySyncPublicTemplateEvidence
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if repo != "GoCodeAlone/workflow-plugin-github" || catalog != "github" || read == nil || fetch == nil {
		return out, fmt.Errorf("unsupported public template metadata role")
	}
	// Bound the whole operation, not only individual HTTP requests. At most
	// two 32MiB metadata views, two 1MiB checksum reads and six 64MiB archive
	// reads are possible through the production custody readers, sequentially.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	reads := 0
	var tree, blob, digest string
	adapter := func(ctx context.Context, actualRepo, actualTag, file string) (registrySyncTemplateMetadata, error) {
		var result registrySyncTemplateMetadata
		if actualRepo != repo || actualTag != tag || file != "plugin.json" || reads >= 2 {
			return result, fmt.Errorf("unexpected public template metadata scope")
		}
		reads++
		observed, err := read(ctx, actualRepo, actualTag)
		if err != nil {
			return result, err
		}
		if !registrySyncValidGitSHA(observed.TreeSHA) || !registrySyncValidGitSHA(observed.BlobSHA) || observed.SourceDigest != "sha256:"+registrySyncSHA256(observed.SourceManifest) {
			return result, fmt.Errorf("invalid public template source custody")
		}
		if reads == 1 {
			tree, blob, digest = observed.TreeSHA, observed.BlobSHA, observed.SourceDigest
		} else if observed.TreeSHA != tree || observed.BlobSHA != blob || observed.SourceDigest != digest {
			return result, fmt.Errorf("public template tree or blob changed")
		}
		r := observed.Release
		result.Release = githubReleaseMetadata{ID: r.ID, TagName: r.TagName, TargetCommitish: r.TargetCommitish, Draft: r.Draft, Prerelease: r.Prerelease, Immutable: r.Immutable}
		for _, a := range r.Assets {
			result.Release.Assets = append(result.Release.Assets, githubReleaseAsset{ID: a.ID, Name: a.Name, Size: a.Size, Digest: a.Digest, BrowserDownloadURL: a.BrowserDownloadURL})
		}
		result.SourceSHA = observed.SourceSHA
		result.SourceManifest = bytes.Clone(observed.SourceManifest)
		for _, obj := range observed.TagObjects {
			result.TagObjects = append(result.TagObjects, registrySyncGitObject{Type: obj.Type, SHA: obj.SHA})
		}
		return result, nil
	}
	evidence, err := registrySyncVerifyTemplateRelease(ctx, repo, catalog, tag, explicitTarget, fix, report, verifyCaps, adapter, fetch)
	if err != nil {
		return out, err
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if reads != 2 {
		return out, fmt.Errorf("incomplete public template metadata observations")
	}
	return registrySyncPublicTemplateEvidence{Evidence: evidence, TreeSHA: tree, BlobSHA: blob, SourceDigest: digest}, nil
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

// A template metadata reader must resolve the exact tag, immutable release and
// tagged source, without downloading any assets. This is a private integration
// seam; the production reader and CLI activation are a separate phase.
type registrySyncTemplateMetadata struct {
	Release        githubReleaseMetadata
	TagObjects     []registrySyncGitObject
	SourceSHA      string
	SourceManifest []byte
}
type registrySyncTemplateRead func(context.Context, string, string, string) (registrySyncTemplateMetadata, error)
type registrySyncTemplateFetch func(context.Context, plugincustody.PublicReleaseAsset) ([]byte, error)

type registrySyncTemplateSelection struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
	Size           string `json:"size"`
	ArchiveDigest  string `json:"archive_digest"`
	SourceDigest   string `json:"source_digest"`
	ManifestDigest string `json:"manifest_digest"`
}

// This is evidence for a future operation.v2 report, never a published report
// or permission to change the catalog. V1 report serialization is untouched.
type registrySyncTemplateEvidence struct {
	Snapshot     registrySyncReleaseSnapshot
	Artifact     string
	MetadataFile string
	Selected     []registrySyncTemplateSelection
}

func registrySyncTemplateAsset(repo, tag string, asset githubReleaseAsset) plugincustody.PublicReleaseAsset {
	return plugincustody.PublicReleaseAsset{Repository: repo, Version: strings.TrimPrefix(tag, "v"), Name: asset.Name, URL: asset.BrowserDownloadURL, Size: asset.Size, SHA256: asset.Digest}
}

func registrySyncTemplateMetadataSnapshot(ctx context.Context, repo, tag string, role registrySyncCatalogRole, read registrySyncTemplateRead, fetch registrySyncTemplateFetch) (registrySyncReleaseSnapshot, error) {
	var out registrySyncReleaseSnapshot
	in, err := read(ctx, repo, tag, role.metadataFile)
	if err != nil {
		return out, fmt.Errorf("read template release metadata: %w", err)
	}
	r := in.Release
	if r.ID <= 0 || r.TagName != tag || r.Draft || r.Prerelease || !r.Immutable || r.TargetCommitish == "" ||
		len(r.Assets) == 0 || len(r.Assets) > 512 || len(in.TagObjects) == 0 || len(in.TagObjects) > 9 || !registrySyncValidGitSHA(in.SourceSHA) {
		return out, fmt.Errorf("invalid template release metadata")
	}
	for i, object := range in.TagObjects {
		want := "tag"
		if i == len(in.TagObjects)-1 {
			want = "commit"
		}
		if object.Type != want || !registrySyncValidGitSHA(object.SHA) {
			return out, fmt.Errorf("invalid template tag chain")
		}
	}
	if in.TagObjects[len(in.TagObjects)-1].SHA != in.SourceSHA {
		return out, fmt.Errorf("template source/tag mismatch")
	}
	if err := plugincustody.ValidateTemplateSource(role.artifact, repo, strings.TrimPrefix(tag, "v"), in.SourceManifest); err != nil {
		return out, err
	}
	r.Assets = slices.Clone(r.Assets)
	slices.SortFunc(r.Assets, func(a, b githubReleaseAsset) int { return strings.Compare(a.Name, b.Name) })
	out.Release = &r
	out.TagObjects = slices.Clone(in.TagObjects)
	out.SourceSHA = in.SourceSHA
	out.PluginJSON = bytes.Clone(in.SourceManifest)
	seenNames, seenIDs := map[string]bool{}, map[int64]bool{}
	var checksum githubReleaseAsset
	var downloads []releaseAsset
	for _, asset := range r.Assets {
		if asset.ID <= 0 || seenIDs[asset.ID] || seenNames[asset.Name] || !validRegistryReportPlugin(asset.Name) || asset.Size < 0 || asset.BrowserDownloadURL == "" {
			return registrySyncReleaseSnapshot{}, fmt.Errorf("invalid or duplicate template release asset")
		}
		seenNames[asset.Name], seenIDs[asset.ID] = true, true
		if asset.Name == "checksums.txt" {
			checksum = asset
		}
		if goos, goarch, ok := releaseAssetPlatform(asset.Name); ok {
			downloads = append(downloads, releaseAsset{Name: asset.Name, OS: goos, Arch: goarch, URL: asset.BrowserDownloadURL})
		}
	}
	if checksum.ID == 0 || checksum.Size <= 0 || checksum.Size > 1<<20 || !registryReportDigest(checksum.Digest) {
		return registrySyncReleaseSnapshot{}, fmt.Errorf("template checksum asset lacks exact digest or size")
	}
	// Select the positively identified full-plugin role before downloading.
	selected, err := role.selectDownloads(downloads)
	if err != nil || len(selected) != 6 {
		return registrySyncReleaseSnapshot{}, fmt.Errorf("template full plugin requires six platform archives")
	}
	byName := map[string]githubReleaseAsset{}
	for _, asset := range r.Assets {
		byName[asset.Name] = asset
	}
	for _, asset := range selected {
		api := byName[asset.Name]
		if api.Size <= 0 || api.Size > 64<<20 || !registryReportDigest(api.Digest) ||
			api.BrowserDownloadURL != "https://github.com/"+repo+"/releases/download/"+tag+"/"+api.Name {
			return registrySyncReleaseSnapshot{}, fmt.Errorf("template full archive lacks exact public asset identity")
		}
	}
	if checksum.BrowserDownloadURL != "https://github.com/"+repo+"/releases/download/"+tag+"/checksums.txt" {
		return registrySyncReleaseSnapshot{}, fmt.Errorf("invalid template checksum URL")
	}
	raw, err := fetch(ctx, registrySyncTemplateAsset(repo, tag, checksum))
	if err != nil {
		return registrySyncReleaseSnapshot{}, err
	}
	if int64(len(raw)) != checksum.Size || "sha256:"+registrySyncSHA256(raw) != checksum.Digest {
		return registrySyncReleaseSnapshot{}, fmt.Errorf("template checksum asset mismatch")
	}
	out.ChecksumsSHA256 = registrySyncSHA256(raw)
	out.Checksums, err = registrySyncStrictChecksums(string(raw))
	if err != nil {
		return registrySyncReleaseSnapshot{}, err
	}
	// Preserve validation of all platform siblings from legacy snapshots.
	for _, asset := range downloads {
		actual := out.Checksums[asset.Name]
		api := byName[asset.Name]
		if actual == "" || (api.Digest != "" && api.Digest != "sha256:"+actual) {
			return registrySyncReleaseSnapshot{}, fmt.Errorf("template release platform checksum mismatch")
		}
	}
	for i := range selected {
		asset := &selected[i]
		asset.SHA256 = out.Checksums[asset.Name]
		if byName[asset.Name].Digest != "sha256:"+asset.SHA256 {
			return registrySyncReleaseSnapshot{}, fmt.Errorf("template selected archive checksum mismatch")
		}
	}
	out.Downloads = selected
	return out, nil
}

// Verify the entire exact six-archive set sequentially, then re-read the
// current tag/release/source/checksum bytes. No registry mutation or execution
// occurs. The booleans represent explicit command intent, not authorization.
func registrySyncVerifyTemplateRelease(ctx context.Context, repo, catalog, tag string, explicitTarget, fix, report, verifyCaps bool, read registrySyncTemplateRead, fetch registrySyncTemplateFetch) (registrySyncTemplateEvidence, error) {
	var out registrySyncTemplateEvidence
	if err := ctx.Err(); err != nil {
		return out, err
	}
	role := registrySyncRole(repo, catalog)
	stable, err := registrySyncStableTag(tag)
	if err != nil || stable != tag || !explicitTarget || !fix || !report || verifyCaps || role.artifact == "" || role.metadataFile != "plugin.json" || len(role.platformOS) != 3 || read == nil || fetch == nil {
		return out, fmt.Errorf("template sync requires explicit exact target, fix and report, selected full plugin role, and no capability execution")
	}
	first, err := registrySyncTemplateMetadataSnapshot(ctx, repo, tag, role, read, fetch)
	if err != nil {
		return out, err
	}
	proofs := make([]registrySyncTemplateSelection, 0, 6)
	byName := map[string]githubReleaseAsset{}
	for _, asset := range first.Release.Assets {
		byName[asset.Name] = asset
	}
	for _, asset := range first.Downloads {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		api := byName[asset.Name]
		raw, err := fetch(ctx, registrySyncTemplateAsset(repo, tag, api))
		if err != nil {
			return out, err
		}
		proof, err := plugincustody.VerifyTemplateArchive(ctx, plugincustody.TemplateArchive{PluginName: role.artifact, Repository: repo, Version: strings.TrimPrefix(tag, "v"), SourceManifest: first.PluginJSON, ArchiveBytes: api.Size, ArchiveSHA256: api.Digest}, bytes.NewReader(raw))
		if err != nil {
			return out, fmt.Errorf("verify selected full archive %s: %w", asset.Name, err)
		}
		proofs = append(proofs, registrySyncTemplateSelection{ID: strconv.FormatInt(api.ID, 10), Name: api.Name, OS: asset.OS, Arch: asset.Arch, Size: strconv.FormatInt(proof.ArchiveBytes, 10), ArchiveDigest: proof.ArchiveSHA256, SourceDigest: proof.SourceSHA256, ManifestDigest: proof.ManifestSHA256})
	}
	second, err := registrySyncTemplateMetadataSnapshot(ctx, repo, tag, role, read, fetch)
	if err != nil {
		return out, fmt.Errorf("template release second read failed: %w", err)
	}
	a, err := json.Marshal(first)
	if err != nil {
		return out, err
	}
	b, err := json.Marshal(second)
	if err != nil {
		return out, err
	}
	if !bytes.Equal(a, b) {
		return out, fmt.Errorf("template release metadata, source or checksums changed")
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	return registrySyncTemplateEvidence{Snapshot: first, Artifact: role.artifact, MetadataFile: role.metadataFile, Selected: proofs}, nil
}

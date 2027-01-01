package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

// The v2 route is explicitly selected by the caller. It never falls back to
// the v1 or floating reconciliation path, and does not execute an archive.
func runRegistrySyncTemplateV2(root, catalog, tag, report string) error {
	return registrySyncApplyTemplateV2(context.Background(), root, catalog, tag, report, plugincustody.ReadPublicTemplateMetadata, plugincustody.FetchPublicReleaseAsset)
}

// Only the read-only transport is injectable; the real Git/file custody and
// prospective tree/receipt checks remain in the exercised path.
func registrySyncApplyTemplateV2(ctx context.Context, root, catalog, tag, report string, read registrySyncPublicMetadataRead, fetch registrySyncTemplateFetch) error {
	role, registered := plugincustody.RegisteredTemplateOwnerForCatalog(catalog)
	stable, err := registrySyncStableTag(tag)
	if err != nil || tag != stable || tag == "v0.0.0" || !registered || report == "" || read == nil || fetch == nil {
		return fmt.Errorf("invalid exact public template operation")
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	g, err := captureRegistrySyncV2GitOwner(ctx, root, catalog)
	if err != nil {
		return err
	}
	c, err := captureRegistrySyncV2LocalFiles(ctx, root, catalog, report, g.observe)
	if err != nil {
		return err
	}
	return registrySyncApplyTemplateRole(ctx, role, tag, g, c, read, fetch, nil)
}

// Reuse the exact existing projection, report facts and local write custody for
// legacy and declared roles. The declared route supplies independent authority,
// never a role selected from caller input or an operation report.
type registrySyncDeclaredTemplateAuthority struct {
	binding registrySyncV3PolicyBinding
	refresh registrySyncTemplateBeforeWrite
}

type registrySyncCanonicalRoleRead func(context.Context, string, plugincustody.RegistryTemplateLocalBase) (plugincustody.VerifiedRegistryTemplateRole, error)

func runRegistrySyncTemplateV3(root, catalog, tag, report string) error {
	return registrySyncApplyTemplateV3(context.Background(), root, catalog, tag, report, plugincustody.ReadCanonicalRegistryTemplateRole, plugincustody.FetchPublicReleaseAsset)
}

func registrySyncApplyTemplateV3(ctx context.Context, root, catalog, tag, report string, readRole registrySyncCanonicalRoleRead, fetch registrySyncTemplateFetch) error {
	stable, err := registrySyncStableTag(tag)
	if err != nil || tag != stable || tag == "v0.0.0" || report == "" || readRole == nil || fetch == nil {
		return fmt.Errorf("invalid declared public template operation")
	}
	if _, legacy := plugincustody.RegisteredTemplateOwnerForCatalog(catalog); legacy {
		return fmt.Errorf("declared template route cannot override legacy role")
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	g, err := captureRegistrySyncV2GitOwner(ctx, root, catalog)
	if err != nil {
		return err
	}
	c, err := captureRegistrySyncTemplateLocalFiles(ctx, root, catalog, report, g.observe, true)
	if err != nil {
		return err
	}
	local, err := g.captureTemplatePolicyBase(ctx, nil)
	if err != nil {
		return err
	}
	verified, err := readRole(ctx, catalog, local)
	if err != nil {
		return err
	}
	role, binding, err := registrySyncBindingFromVerified(verified)
	if err != nil || role.Catalog != catalog || binding.BaseCommit != c.base.Head || binding.BaseTree != c.base.Tree ||
		binding.Blob != local.PolicyBlob || binding.PolicyDigest != "sha256:"+registrySyncSHA256(local.PolicyBytes) {
		return fmt.Errorf("authenticated declared role differs from captured Registry authority")
	}
	authority := &registrySyncDeclaredTemplateAuthority{binding: binding}
	authority.refresh = func(ctx context.Context, stages []registrySyncV2Staged) error {
		fresh, err := g.captureTemplatePolicyBase(ctx, stages)
		if err != nil {
			return err
		}
		again, err := readRole(ctx, catalog, fresh)
		if err != nil {
			return err
		}
		_, refreshed, err := registrySyncBindingFromVerified(again)
		if err != nil || refreshed != binding {
			return fmt.Errorf("authenticated Registry declaration changed before local proposal write")
		}
		return nil
	}
	return registrySyncApplyTemplateRole(ctx, role, tag, g, c, verified.ReadPublisherMetadata, fetch, authority)
}

func registrySyncApplyTemplateRole(ctx context.Context, role plugincustody.TemplateOwnerRole, tag string, g *registrySyncV2GitOwner, c *registrySyncV2LocalFiles, read registrySyncPublicMetadataRead, fetch registrySyncTemplateFetch, authority *registrySyncDeclaredTemplateAuthority) error {
	catalog, repo := role.Catalog, role.Repository
	if g == nil || c == nil {
		return fmt.Errorf("missing Registry template local custody")
	}
	if authority == nil {
		registered, ok := plugincustody.RegisteredTemplateOwner(repo)
		if !ok || role != registered {
			return fmt.Errorf("legacy role authority mismatch")
		}
	} else if authority.refresh == nil || c.report.info != nil || role.VersionedPolicy == nil || role.MemberPolicy == nil {
		return fmt.Errorf("missing authenticated declared role or fresh report")
	}
	manifest, err := plugincustody.DecodeRegistryManifest(c.manifest.data)
	if err != nil || !registrySyncV2ManifestIdentityKeysForProfile(manifest, role.CatalogProfile) {
		return fmt.Errorf("invalid registry v2 local manifest")
	}
	origin := "https://github.com/" + repo
	source, _ := manifest["repository"].(string)
	if source == "" {
		source, _ = manifest["source"].(string)
	}
	oldVersion, _ := manifest["version"].(string)
	oldTag, err := registrySyncStableTag(oldVersion)
	if err != nil || oldTag != "v"+oldVersion || source != origin || manifest["name"] != catalog || manifest["type"] != "external" {
		return fmt.Errorf("registry v2 manifest identity or previous version invalid")
	}
	for _, key := range []string{"repository", "source"} {
		if raw, exists := manifest[key]; exists {
			value, ok := raw.(string)
			actual, err := registrySyncRepository(value)
			if !ok || err != nil || actual != repo {
				return fmt.Errorf("registry v2 manifest source mismatch")
			}
		}
	}
	observed, err := registrySyncVerifyPublicTemplateWithRole(ctx, role, tag, true, true, true, false, read, fetch)
	if err != nil {
		return err
	}
	e := observed.Evidence
	s := e.Snapshot
	var pluginJSON map[string]any
	if err := registrySyncDecodeJSON(s.PluginJSON, &pluginJSON); err != nil {
		return err
	}
	if pluginJSON["version"] != "0.0.0" || observed.SourceDigest != "sha256:"+registrySyncSHA256(s.PluginJSON) {
		return fmt.Errorf("registry v2 template source mismatch")
	}
	if authority != nil {
		for key := range pluginJSON {
			switch strings.ToLower(key) {
			case "type", "private":
				if key != strings.ToLower(key) {
					return fmt.Errorf("declared public source metadata alias")
				}
			}
		}
		private, exists := pluginJSON["private"]
		if pluginJSON["type"] != "external" || (exists && private != false) {
			return fmt.Errorf("declared public source metadata mismatch")
		}
	}
	if role.CatalogProfile == plugincustody.PrivatePublicSourceCatalogProfile {
		license, ok := manifest["license"].(string)
		if !ok || license == "" || pluginJSON["private"] != true || pluginJSON["license"] != license {
			return fmt.Errorf("registry v2 private source metadata mismatch")
		}
	}
	before, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	target := strings.TrimPrefix(tag, "v")
	after, err := registrySyncProjectTargetManifestWithProfile(manifest, &s, pluginJSON, target, before, role.CatalogProfile)
	if err != nil {
		return err
	}
	if after == nil {
		after = c.manifest.data
	}
	plan, err := g.plannedTree(ctx, after)
	if err != nil {
		return err
	}
	common := registrySyncOperation{
		Schema: registrySyncOperationSchemaV2, Plugin: catalog, Repository: repo, Source: source,
		OldVersion: oldVersion, NewVersion: target, Tag: tag, TagObjects: s.TagObjects, SourceSHA: s.SourceSHA, SourceDigest: observed.SourceDigest,
		Release:         registrySyncReportRelease{ID: strconv.FormatInt(s.Release.ID, 10), TagName: s.Release.TagName, TargetCommitish: s.Release.TargetCommitish, Immutable: s.Release.Immutable},
		ChecksumsDigest: "sha256:" + s.ChecksumsSHA256, ChangedPaths: plan.ChangedPaths, BaseTree: c.base.Tree, ResultTree: plan.ResultTree, DiffDigest: plan.DiffDigest,
	}
	for _, asset := range s.Release.Assets {
		common.Assets = append(common.Assets, registrySyncReportAsset{ID: strconv.FormatInt(asset.ID, 10), Name: asset.Name, Size: strconv.FormatInt(asset.Size, 10), URL: asset.BrowserDownloadURL, Digest: asset.Digest})
	}
	names := make([]string, 0, len(s.Checksums))
	for name := range s.Checksums {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		common.Checksums = append(common.Checksums, registrySyncReportChecksum{Name: name, SHA256: s.Checksums[name]})
	}
	op := registrySyncOperationV2{registrySyncOperation: common, Artifact: e.Artifact, MetadataFile: e.MetadataFile, Selected: e.Selected, CatalogProfile: role.CatalogProfile, ManifestDigest: "sha256:" + registrySyncSHA256(after)}
	if authority != nil {
		v3 := registrySyncOperationV3{registrySyncOperationV2: op, RegistryPolicy: authority.binding}
		v3.Schema = registrySyncOperationSchemaV3
		if err := validateRegistrySyncOperationV3Manifest(v3, after, role, authority.binding); err != nil {
			return err
		}
		receipt, err := encodeRegistrySyncOperationV3(v3)
		if err != nil {
			return err
		}
		decode := func(data []byte) (registrySyncTemplateDecodedReport, error) {
			report, err := decodeRegistrySyncOperationV3(data, role, authority.binding)
			if err != nil {
				return registrySyncTemplateDecodedReport{}, err
			}
			return registrySyncTemplateDecodedReport{
				operation: report.registrySyncOperation,
				validateManifest: func(manifest []byte) error {
					return validateRegistrySyncOperationV3Manifest(report, manifest, role, authority.binding)
				},
			}, nil
		}
		if err := c.commitTemplate(ctx, after, receipt, os.Rename, decode, authority.refresh); err != nil {
			return err
		}
		fmt.Printf("  VERIFIED  %s — %s (local declared v3 proposal evidence)\n", catalog, target)
		return nil
	}
	if err := validateRegistrySyncOperationV2Manifest(op, after); err != nil {
		return err
	}
	receipt, err := encodeRegistrySyncOperationV2(op)
	if err != nil {
		return err
	}
	if err := c.commit(ctx, after, receipt, os.Rename); err != nil {
		return err
	}
	fmt.Printf("  VERIFIED  %s — %s (local v2 custody receipt)\n", catalog, target)
	return nil
}

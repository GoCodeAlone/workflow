package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

// Exercise the actual existing six archive assembly with the new metadata
// adapter. TLS transport/strict Git object checks have their own local tests.
func TestRegistryPublicTemplateMetadataAdapter(t *testing.T) {
	for _, name := range []string{"exact", "tree drift", "blob drift", "source digest invalid", "metadata failure", "unsupported role"} {
		t.Run(name, func(t *testing.T) {
			m, bodies := templateFixtureMetadata(t)
			reads, fetches := 0, 0
			read := func(_ context.Context, repo, tag string) (plugincustody.PublicTemplateMetadata, error) {
				reads++
				if repo != fixtureTemplateRepo || tag != fixtureTemplateTag {
					t.Fatal("wrong metadata identity")
				}
				if name == "metadata failure" {
					return plugincustody.PublicTemplateMetadata{}, errors.New("synthetic unavailable")
				}
				got := plugincustody.PublicTemplateMetadata{SourceSHA: m.SourceSHA, TreeSHA: strings.Repeat("b", 40), BlobSHA: strings.Repeat("c", 40), SourceDigest: "sha256:" + registrySyncSHA256(m.SourceManifest), SourceManifest: slices.Clone(m.SourceManifest)}
				for _, obj := range m.TagObjects {
					got.TagObjects = append(got.TagObjects, plugincustody.PublicTemplateGitObject{Type: obj.Type, SHA: obj.SHA})
				}
				r := m.Release
				got.Release = plugincustody.PublicTemplateRelease{ID: r.ID, TagName: r.TagName, TargetCommitish: r.TargetCommitish, Draft: r.Draft, Prerelease: r.Prerelease, Immutable: r.Immutable}
				for _, a := range r.Assets {
					got.Release.Assets = append(got.Release.Assets, plugincustody.PublicTemplateReleaseAsset{ID: a.ID, Name: a.Name, Size: a.Size, Digest: a.Digest, BrowserDownloadURL: a.BrowserDownloadURL})
				}
				if name == "source digest invalid" {
					got.SourceDigest = "sha256:" + strings.Repeat("f", 64)
				}
				if reads == 2 {
					if name == "tree drift" {
						got.TreeSHA = strings.Repeat("d", 40)
					}
					if name == "blob drift" {
						got.BlobSHA = strings.Repeat("e", 40)
					}
				}
				return got, nil
			}
			fetch := func(_ context.Context, a plugincustody.PublicReleaseAsset) ([]byte, error) {
				fetches++
				return slices.Clone(bodies[a.Name]), nil
			}
			repo, catalog := fixtureTemplateRepo, fixtureTemplateCatalog
			if name == "unsupported role" {
				repo = "GoCodeAlone/workflow-plugin-migrations"
				catalog = "workflow-plugin-migrations"
			}
			got, err := registrySyncVerifyPublicTemplateWithReader(t.Context(), repo, catalog, fixtureTemplateTag, true, true, true, false, read, fetch)
			switch name {
			case "exact":
				if err != nil || reads != 2 || fetches != 8 || len(got.Evidence.Selected) != 6 || got.TreeSHA != strings.Repeat("b", 40) || got.BlobSHA != strings.Repeat("c", 40) {
					t.Fatalf("valid assembly failed: %v reads=%d fetches=%d", err, reads, fetches)
				}
			case "tree drift", "blob drift":
				if err == nil || reads != 2 || fetches != 7 || got.Evidence.Selected != nil {
					t.Fatalf("drift accepted: %v reads=%d fetches=%d", err, reads, fetches)
				}
			case "unsupported role":
				if err == nil || reads != 0 || fetches != 0 || got.Evidence.Selected != nil {
					t.Fatal("unsupported role reached remote seam")
				}
			default:
				if err == nil || reads != 1 || fetches != 0 || got.Evidence.Selected != nil {
					t.Fatal("invalid metadata reached asset seam")
				}
			}
		})
	}
}

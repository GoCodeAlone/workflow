package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

func registryTemplateCFixture(t *testing.T) (registrySyncPublicMetadataRead, registrySyncTemplateFetch) {
	t.Helper()
	m, bodies := templateFixtureMetadata(t)
	read := func(_ context.Context, repo, tag string) (plugincustody.PublicTemplateMetadata, error) {
		if repo != fixtureTemplateRepo || tag != fixtureTemplateTag {
			t.Fatal("unexpected metadata scope")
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
		return got, nil
	}
	fetch := func(_ context.Context, a plugincustody.PublicReleaseAsset) ([]byte, error) {
		if a.Name != "checksums.txt" && !strings.HasPrefix(a.Name, "workflow-plugin-github-") {
			t.Fatal("unexpected sibling archive fetch")
		}
		b := bodies[a.Name]
		if a.Repository != fixtureTemplateRepo || a.Version != "1.2.3" || a.Size != int64(len(b)) || a.SHA256 != "sha256:"+registrySyncSHA256(b) {
			t.Fatal("unexpected selected asset identity")
		}
		return slices.Clone(b), nil
	}
	return read, fetch
}

func TestRegistryTemplateCActivationExactLocalReceipt(t *testing.T) {
	f := registryV2LocalFixtureNew(t, false, false)
	f.before = append([]byte(`{"name":"github","type":"external","repository":"https://github.com/GoCodeAlone/workflow-plugin-github","source":"github.com/GoCodeAlone/workflow-plugin-github","version":"1.2.2","description":"preserved","opaque_counter":9007199254740993}`), '\n')
	registryV2FixtureWrite(t, f.manifestPath, f.before)
	registryV2CommitGitFixture(t, f)
	base := strings.TrimSpace(string(registryReportGit(t, f.root, "rev-parse", "HEAD^{tree}")))
	head := strings.TrimSpace(string(registryReportGit(t, f.root, "rev-parse", "HEAD")))
	indexBefore, err := os.ReadFile(filepath.Join(f.root, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	read, fetch := registryTemplateCFixture(t)
	reads, fetches := 0, 0
	err = registrySyncApplyTemplateV2(t.Context(), f.root, "github", fixtureTemplateTag, f.reportPath, func(ctx context.Context, repo, tag string) (plugincustody.PublicTemplateMetadata, error) {
		reads++
		return read(ctx, repo, tag)
	}, func(ctx context.Context, a plugincustody.PublicReleaseAsset) ([]byte, error) {
		fetches++
		return fetch(ctx, a)
	})
	if err != nil || reads != 2 || fetches != 8 {
		t.Fatalf("actual v2 activation failed: %v reads=%d fetches=%d", err, reads, fetches)
	}
	after, err := os.ReadFile(f.manifestPath)
	if err != nil || !bytes.Contains(after, []byte(`"description": "preserved"`)) || !bytes.Contains(after, []byte(`"opaque_counter": 9007199254740993`)) {
		t.Fatal("unrelated registry fields changed")
	}
	receipt, err := os.ReadFile(f.reportPath)
	if err != nil {
		t.Fatal(err)
	}
	op, err := decodeRegistrySyncOperationV2(receipt)
	if err != nil || op.BaseTree != base || op.OldVersion != "1.2.2" || op.NewVersion != "1.2.3" || len(op.Selected) != 6 || op.SourceDigest != "sha256:"+registrySyncSHA256([]byte(fixtureTemplateSource)) {
		t.Fatalf("incorrect v2 receipt binding: %v", err)
	}
	if err := validateRegistrySyncOperationV2Manifest(op, after); err != nil {
		t.Fatal(err)
	}
	idx := filepath.Join(t.TempDir(), "index")
	registryV2GitWithIndex(t, f.root, idx, "read-tree", "HEAD")
	registryV2GitWithIndex(t, f.root, idx, "add", "--", "plugins/github/manifest.json")
	actual := strings.TrimSpace(string(registryV2GitWithIndex(t, f.root, idx, "write-tree")))
	if actual != op.ResultTree {
		t.Fatal("independent result tree mismatch")
	}
	diff := registryReportGit(t, f.root, "diff-tree", "--no-commit-id", "-r", "-p", "--binary", "--full-index", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", base, actual, "--")
	indexAfter, err := os.ReadFile(filepath.Join(f.root, ".git", "index"))
	if err != nil || !bytes.Equal(indexBefore, indexAfter) || head != strings.TrimSpace(string(registryReportGit(t, f.root, "rev-parse", "HEAD"))) || op.DiffDigest != "sha256:"+registrySyncSHA256(diff) {
		t.Fatal("real Git authority or receipt diff changed")
	}
	f.assertFiles(t, after, receipt)
}

func TestRegistryTemplateCActivationRefusesWithoutWrites(t *testing.T) {
	for _, name := range []string{"mutable release", "tampered archive", "second source drift", "dirty unrelated", "foreign repo", "wrong catalog", "metadata refusal", "duplicate nested unrelated", "duplicate repository", "private alias"} {
		t.Run(name, func(t *testing.T) {
			f := registryV2LocalFixtureNew(t, false, false)
			if name == "foreign repo" {
				f.before = bytes.ReplaceAll(f.before, []byte(fixtureTemplateRepo), []byte("other/repo"))
				registryV2FixtureWrite(t, f.manifestPath, f.before)
			}
			switch name {
			case "duplicate nested unrelated":
				f.before = append(bytes.TrimSuffix(f.before, []byte("}\n")), []byte(",\"opaque\":{\"counter\":1,\"counter\":2}}\n")...)
			case "duplicate repository":
				f.before = append([]byte(`{"repository":"https://github.com/other/repo",`), bytes.TrimPrefix(f.before, []byte("{"))...)
			case "private alias":
				f.before = append(bytes.TrimSuffix(f.before, []byte("}\n")), []byte(",\"Private\":true}\n")...)
			}
			if name == "duplicate nested unrelated" || name == "duplicate repository" || name == "private alias" {
				registryV2FixtureWrite(t, f.manifestPath, f.before)
			}
			registryV2CommitGitFixture(t, f)
			if name == "dirty unrelated" {
				registryV2FixtureWrite(t, filepath.Join(f.root, "README.md"), []byte("changed README\n"))
			}
			read, fetch := registryTemplateCFixture(t)
			reads, fetches := 0, 0
			catalog := "github"
			if name == "wrong catalog" {
				catalog = "other"
			}
			err := registrySyncApplyTemplateV2(t.Context(), f.root, catalog, fixtureTemplateTag, f.reportPath, func(ctx context.Context, repo, tag string) (plugincustody.PublicTemplateMetadata, error) {
				reads++
				if name == "metadata refusal" {
					return plugincustody.PublicTemplateMetadata{}, errors.New("synthetic metadata refusal")
				}
				m, err := read(ctx, repo, tag)
				if name == "mutable release" {
					m.Release.Immutable = false
				}
				if name == "second source drift" && reads == 2 {
					m.TreeSHA = strings.Repeat("d", 40)
				}
				return m, err
			}, func(ctx context.Context, a plugincustody.PublicReleaseAsset) ([]byte, error) {
				fetches++
				b, err := fetch(ctx, a)
				if name == "tampered archive" && a.Name != "checksums.txt" {
					b[0] ^= 1
				}
				return b, err
			})
			if err == nil {
				t.Fatal("refusal unexpectedly succeeded")
			}
			wantReads, wantFetches := 0, 0
			switch name {
			case "mutable release", "metadata refusal":
				wantReads = 1
			case "tampered archive":
				wantReads, wantFetches = 1, 2
			case "second source drift":
				wantReads, wantFetches = 2, 7
			}
			if reads != wantReads || fetches != wantFetches {
				t.Fatalf("unexpected refusal boundary: reads=%d fetches=%d", reads, fetches)
			}
			f.assertFiles(t, f.before, nil)
		})
	}
}

func TestRegistryTemplateCExplicitFlagFailsClosed(t *testing.T) {
	for _, args := range [][]string{
		{"--template-source-v2"},
		{"--template-source-v2", "--plugin", "other", "--fix", "--target-version", "v1.2.3", "--report", "out"},
		{"--template-source-v2", "--plugin", "github", "--target-version", "v1.2.3", "--report", "out"},
		{"--template-source-v2", "--plugin", "github", "--fix", "--target-version", "v1.2.3", "--report", "out", "--verify-capabilities"},
		{"--template-source-v2", "--plugin", "github", "--fix", "--target-version", "v1.2.3"},
	} {
		if err := runPluginRegistrySync(args); err == nil || !strings.Contains(err.Error(), "--template-source-v2 requires") {
			t.Fatalf("explicit v2 invalid intent not confined: %v", err)
		}
	}
}

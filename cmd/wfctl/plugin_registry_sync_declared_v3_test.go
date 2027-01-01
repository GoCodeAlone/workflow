package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

func registryDeclaredV3GitFixture(t *testing.T, priorReport bool) (*registryV2LocalFixture, plugincustody.TemplateOwnerRole) {
	t.Helper()
	f := registryV2LocalFixtureNew(t, priorReport, false)
	role := declaredTemplateRole()
	next := filepath.Join(f.root, "plugins", role.Catalog)
	if err := os.Rename(filepath.Dir(f.manifestPath), next); err != nil {
		t.Fatal(err)
	}
	f.manifestPath = filepath.Join(next, "manifest.json")
	f.before = []byte(`{"name":"fixture","type":"external","repository":"https://github.com/example/workflow-plugin-fixture","version":"1.2.2","description":"preserved"}` + "\n")
	registryV2FixtureWrite(t, f.manifestPath, f.before)
	registryV2CommitGitFixture(t, f)
	// These synthetic policy bytes only exercise clean tracked local custody
	// and the private role-aware path. They authorize no remote Registry role.
	registryV2GitFixtureEditCommit(t, f, plugincustody.RegistryTemplatePolicyPath, []byte("synthetic tracked policy\n"))
	return f, role
}

func registryDeclaredV3MetadataFixture(t *testing.T, role plugincustody.TemplateOwnerRole) (registrySyncPublicMetadataRead, registrySyncTemplateFetch) {
	t.Helper()
	m, bodies := declaredTemplateFixture(t, role, "exact")
	read := func(_ context.Context, repository, tag string) (plugincustody.PublicTemplateMetadata, error) {
		if repository != role.Repository || tag != "v1.2.3" {
			t.Fatal("unexpected metadata scope")
		}
		out := plugincustody.PublicTemplateMetadata{SourceSHA: m.SourceSHA, TreeSHA: strings.Repeat("b", 40), BlobSHA: strings.Repeat("c", 40), SourceDigest: "sha256:" + registrySyncSHA256(m.SourceManifest), SourceManifest: bytes.Clone(m.SourceManifest)}
		for _, obj := range m.TagObjects {
			out.TagObjects = append(out.TagObjects, plugincustody.PublicTemplateGitObject{Type: obj.Type, SHA: obj.SHA})
		}
		r := m.Release
		out.Release = plugincustody.PublicTemplateRelease{ID: r.ID, TagName: r.TagName, TargetCommitish: r.TargetCommitish, Draft: r.Draft, Prerelease: r.Prerelease, Immutable: r.Immutable}
		for _, a := range r.Assets {
			out.Release.Assets = append(out.Release.Assets, plugincustody.PublicTemplateReleaseAsset{ID: a.ID, Name: a.Name, Size: a.Size, Digest: a.Digest, BrowserDownloadURL: a.BrowserDownloadURL})
		}
		return out, nil
	}
	fetch := func(_ context.Context, a plugincustody.PublicReleaseAsset) ([]byte, error) {
		if a.Repository != role.Repository || strings.Contains(a.Name, "fixture-tool") {
			t.Fatal("unexpected public asset scope")
		}
		return bytes.Clone(bodies[a.Name]), nil
	}
	return read, fetch
}

func TestRegistryDeclaredV3FreshReportAndUnverifiedRoleRefusal(t *testing.T) {
	for _, existing := range []bool{true, false} {
		f, role := registryDeclaredV3GitFixture(t, existing)
		reads, fetches := 0, 0
		err := registrySyncApplyTemplateV3(t.Context(), f.root, role.Catalog, "v1.2.3", f.reportPath,
			func(_ context.Context, catalog string, local plugincustody.RegistryTemplateLocalBase) (plugincustody.VerifiedRegistryTemplateRole, error) {
				reads++
				if catalog != role.Catalog || !bytes.Equal(local.PolicyBytes, []byte("synthetic tracked policy\n")) ||
					local.PolicyBlob != registrySyncV2GitRawSHA(local.PolicyBytes) {
					t.Fatal("wrong local captured policy")
				}
				return plugincustody.VerifiedRegistryTemplateRole{}, nil
			},
			func(context.Context, plugincustody.PublicReleaseAsset) ([]byte, error) {
				fetches++
				return nil, errors.New("unexpected fetch")
			})
		wantReads := 1
		if existing {
			wantReads = 0
		}
		if err == nil || reads != wantReads || fetches != 0 {
			t.Fatalf("fresh report/authority gate failed: reads=%d fetches=%d err=%v", reads, fetches, err)
		}
		f.assertFiles(t, f.before, f.prior)
	}
}

func TestRegistryDeclaredV3PrivateAssemblyAndLocalCustody(t *testing.T) {
	for _, name := range []string{"proposal", "authority_changed", "foreign_report_race", "link_unsupported"} {
		t.Run(name, func(t *testing.T) {
			f, role := registryDeclaredV3GitFixture(t, false)
			g, err := captureRegistrySyncV2GitOwner(t.Context(), f.root, role.Catalog)
			if err != nil {
				t.Fatal(err)
			}
			c, err := captureRegistrySyncTemplateLocalFiles(t.Context(), f.root, role.Catalog, f.reportPath, g.observe, true)
			if err != nil {
				t.Fatal(err)
			}
			local, err := g.captureTemplatePolicyBase(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			binding := registrySyncV3PolicyBinding{
				RegistryRepository: "GoCodeAlone/workflow-registry", RegistryRepositoryID: "1163950497", RegistryOwnerID: "66024440", RegistryRef: "refs/heads/main",
				BaseCommit: local.Commit, BaseTree: local.Tree, Path: plugincustody.RegistryTemplatePolicyPath, Blob: local.PolicyBlob,
				PolicyDigest: "sha256:" + registrySyncSHA256(local.PolicyBytes), RoleDigest: "sha256:" + registrySyncSHA256([]byte("synthetic reviewed role")),
				PublisherRepositoryID: "101", PublisherOwnerID: "45",
			}
			refreshes := 0
			authority := &registrySyncDeclaredTemplateAuthority{binding: binding, refresh: func(ctx context.Context, stages []registrySyncV2Staged) error {
				refreshes++
				again, err := g.captureTemplatePolicyBase(ctx, stages)
				if err != nil || again.Commit != local.Commit || again.Tree != local.Tree || !bytes.Equal(again.PolicyBytes, local.PolicyBytes) {
					t.Fatalf("local tracked authority during staged prewrite: %v", err)
				}
				if name == "authority_changed" {
					return errors.New("synthetic remote signed-main change")
				}
				return nil
			}}
			foreign := []byte("foreign report must survive\n")
			var foreignInfo os.FileInfo
			linkCalls := 0
			if name == "foreign_report_race" || name == "link_unsupported" {
				c.linkReport = func(stage, destination string) error {
					linkCalls++
					if destination != f.reportPath || filepath.Dir(stage) != filepath.Dir(destination) {
						t.Fatal("wrong report publication scope")
					}
					if _, err := os.Lstat(destination); !os.IsNotExist(err) {
						t.Fatal("report was not absent at publication boundary")
					}
					if name == "link_unsupported" {
						return errors.New("synthetic unavailable hard-link operation")
					}
					file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := file.Write(foreign); err != nil {
						_ = file.Close()
						t.Fatal(err)
					}
					if err := file.Close(); err != nil {
						t.Fatal(err)
					}
					foreignInfo, err = os.Lstat(destination)
					if err != nil {
						t.Fatal(err)
					}
					// Actual no-replace primitive against a destination
					// created after every pre-publication absence check.
					return os.Link(stage, destination)
				}
			}
			read, fetch := registryDeclaredV3MetadataFixture(t, role)
			err = registrySyncApplyTemplateRole(t.Context(), role, "v1.2.3", g, c, read, fetch, authority)
			if name == "authority_changed" {
				if err == nil || refreshes != 1 {
					t.Fatalf("changed authority admitted: %v", err)
				}
				f.assertFiles(t, f.before, nil)
				return
			}
			if name == "foreign_report_race" {
				if !errors.Is(err, errRegistrySyncV2CustodyHold) || linkCalls != 1 || refreshes != 1 {
					t.Fatalf("foreign report race not held: %v", err)
				}
				after, readErr := os.ReadFile(f.manifestPath)
				if readErr != nil || !bytes.Contains(after, []byte(`"version": "1.2.3"`)) || bytes.Equal(after, f.before) {
					t.Fatal("unknown report must not authorize destructive rollback")
				}
				info, statErr := os.Lstat(f.reportPath)
				if statErr != nil || !os.SameFile(info, foreignInfo) {
					t.Fatal("foreign report identity replaced")
				}
				f.assertFiles(t, after, foreign)
				return
			}
			if name == "link_unsupported" {
				if err == nil || !strings.Contains(err.Error(), "prior bytes verified") || linkCalls != 1 || refreshes != 1 {
					t.Fatalf("unsupported publication did not fail closed: %v", err)
				}
				f.assertFiles(t, f.before, nil)
				return
			}
			if err != nil || refreshes != 1 {
				t.Fatalf("declared private assembler/local custody: %v", err)
			}
			after, err := os.ReadFile(f.manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(f.reportPath)
			if err != nil {
				t.Fatal(err)
			}
			op, err := decodeRegistrySyncOperationV3(raw, role, binding)
			if err != nil || len(op.Selected) != 4 || op.RegistryPolicy != binding || op.OldVersion != "1.2.2" || op.NewVersion != "1.2.3" ||
				!bytes.Contains(after, []byte(`"description": "preserved"`)) {
				t.Fatalf("wrong declared proposal: %v", err)
			}
			if err := validateRegistrySyncOperationV3Manifest(op, after, role, binding); err != nil {
				t.Fatal(err)
			}
			if _, err := decodeRegistrySyncOperationV2(raw); err == nil {
				t.Fatal("legacy report decoder accepted declared v3")
			}
			for _, change := range []func(*registrySyncV3PolicyBinding){
				func(b *registrySyncV3PolicyBinding) { b.BaseCommit = strings.Repeat("f", 40) },
				func(b *registrySyncV3PolicyBinding) { b.PolicyDigest = "sha256:" + strings.Repeat("f", 64) },
				func(b *registrySyncV3PolicyBinding) { b.RoleDigest = "sha256:" + strings.Repeat("f", 64) },
				func(b *registrySyncV3PolicyBinding) { b.PublisherOwnerID = "999" },
			} {
				wrong := binding
				change(&wrong)
				if _, err := decodeRegistrySyncOperationV3(raw, role, wrong); err == nil {
					t.Fatal("report replayed under changed independently expected binding")
				}
			}
			bad := op
			bad.RegistryPolicy.PolicyDigest = "sha256:" + strings.Repeat("f", 64)
			forged, err := encodeRegistrySyncOperationV3(bad)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeRegistrySyncOperationV3(forged, role, binding); err == nil {
				t.Fatal("caller report changed authenticated policy evidence")
			}
			if _, err := decodeRegistrySyncOperationV3(append([]byte(" "), raw...), role, binding); err == nil {
				t.Fatal("noncanonical report accepted")
			}
			if !g.authorityMatches() || strings.TrimSpace(string(registryReportGit(t, f.root, "rev-parse", "HEAD"))) != local.Commit {
				t.Fatal("Git owner or HEAD changed")
			}
			f.assertFiles(t, after, raw)
		})
	}
}

func TestRegistryDeclaredV3MalformedIntentNeverFallsBack(t *testing.T) {
	f, role := registryDeclaredV3GitFixture(t, false)
	common := []string{"--registry-dir", f.root, "--plugin", role.Catalog, "--fix", "--target-version", "v1.2.3", "--report", f.reportPath}
	for _, tc := range []struct {
		name           string
		prefix, suffix []string
	}{
		{"positional first", []string{"ignored"}, []string{"--template-source-v3"}},
		{"positional before intent", nil, []string{"ignored", "--template-source-v3"}},
		{"terminator before intent", nil, []string{"--", "--template-source-v3"}},
		{"terminator after intent", nil, []string{"--template-source-v3", "--"}},
		{"core submode", []string{"core"}, []string{"--template-source-v3"}},
		{"readme submode", []string{"readme"}, []string{"--template-source-v3"}},
		{"explicit false", nil, []string{"--template-source-v3=false"}},
		{"duplicate true false", nil, []string{"--template-source-v3", "--template-source-v3=false"}},
		{"duplicate true", nil, []string{"--template-source-v3", "-template-source-v3=true"}},
		{"malformed value", nil, []string{"--template-source-v3=invalid"}},
		{"malformed dash", nil, []string{"---template-source-v3"}},
		{"trailing positional", nil, []string{"--template-source-v3", "ignored"}},
		{"other template mode", nil, []string{"--template-source-v3", "--template-source-v2"}},
		{"other template mode false", nil, []string{"--template-source-v3", "--template-source-v2=false"}},
		{"intent swallowed as value", nil, []string{"--plugin", "--template-source-v3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(append(append([]string{}, tc.prefix...), common...), tc.suffix...)
			err := runPluginRegistrySync(args)
			if err == nil || !strings.Contains(err.Error(), "invalid --template-source-v3 intent") {
				t.Fatalf("malformed declared intent entered an ordinary route: %v", err)
			}
			f.assertFiles(t, f.before, nil)
		})
	}
	for _, arg := range []string{"--template-source-v3", "-template-source-v3", "--template-source-v3=true", "-template-source-v3=true"} {
		if yes, err := registrySyncDeclaredTemplateIntent([]string{arg}); err != nil || !yes {
			t.Fatalf("valid explicit intent refused: %v", err)
		}
	}
	if yes, err := registrySyncDeclaredTemplateIntent([]string{"core", "--", "historical"}); err != nil || yes {
		t.Fatal("genuinely non-V3 historical intent changed")
	}
}

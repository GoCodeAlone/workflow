package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
	engineplugin "github.com/GoCodeAlone/workflow/plugin"
)

func TestLockedRegistryPreservesVerifiedRuntimeMetadata(t *testing.T) {
	const name = "workflow-plugin-runtime-metadata"
	const release = "1.0.0"
	archiveManifest := []byte(`{
		"name":"workflow-plugin-runtime-metadata","version":"1.0.0","author":"test","description":"archive description","type":"external",
		"minEngineVersion":"0.86.1","iacServices":["workflow.plugin.external.iac.IaCStateBackend"],
		"iacProvider":{"computePlanVersion":"v2"},
		"capabilities":{"moduleTypes":["iac.provider"],"iacStateBackends":["fixture-store"],
			"iacProvider":{"name":"fixture","resourceTypes":["infra.fixture"],"configSchema":{"integer":9007199254740993}}},
		"moduleInfraRequirements":{"fixture.module":{"requires":[{"type":"storage","name":"fixture-store"}]}},
		"required_secrets":[{"name":"FIXTURE_TOKEN","sensitive":true}]
	}`)
	archive := buildPluginTarGz(t, name, []byte("#!/bin/sh\nexit 0\n"), archiveManifest)
	catalog := RegistryManifest{Name: name, Version: release, Author: "test", Description: "catalog description", Type: "external",
		MinEngineVersion: "0.86.0", Capabilities: &RegistryCapabilities{
			ModuleTypes: []string{"iac.provider"},
			IaCProvider: &RegistryIaCProvider{Name: "fixture", ResourceTypes: []string{"infra.fixture"}},
			CLICommands: []RegistryCLICommand{{Name: "fixture-doctor"}},
			BuildHooks:  []RegistryBuildHook{{Event: "pre_build", Priority: 10}},
		},
		RequiredSecrets: []PluginRequiredSecret{{Name: "FIXTURE_TOKEN", Sensitive: true}},
		RequiredConfig:  []PluginRequiredConfig{{Name: "fixture_account"}},
	}
	testLockedRegistryRuntimeMetadata(t, archive, catalog, func(t *testing.T, got []byte, dir string) {
		if !bytes.Contains(got, []byte("9007199254740993")) || !bytes.Contains(got, []byte("moduleInfraRequirements")) {
			t.Error("archive runtime metadata or exact integer was lost")
		}
		manifest, err := engineplugin.LoadManifest(filepath.Join(dir, "plugin.json"))
		if err != nil {
			t.Fatal(err)
		}
		if manifest.MinEngineVersion != "0.86.1" || len(manifest.IaCStateBackends) != 1 || manifest.IaCStateBackends[0] != "fixture-store" || len(manifest.IaCServices) != 1 {
			t.Error("archive engine floor, services or state backend was lost")
		}
		commands, err := BuildCLIRegistry(filepath.Dir(dir))
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := commands["fixture-doctor"]; !ok {
			t.Error("catalog-only existing CLI command lost")
		}
		manifests, err := LoadPluginManifests(filepath.Dir(dir))
		if err != nil {
			t.Fatal(err)
		}
		m := manifests[name]
		if m == nil || len(m.Capabilities.BuildHooks) != 1 || len(m.ModuleInfraRequirements) != 1 {
			t.Error("installed build hook or archive requirements lost")
		}
		if !bytes.Contains(got, []byte("fixture_account")) {
			t.Error("catalog-only config lost")
		}
	})
}

func testLockedRegistryRuntimeMetadata(t *testing.T, archive []byte, catalog RegistryManifest, check func(*testing.T, []byte, string)) {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	name := catalog.Name
	mux := http.NewServeMux()
	mux.HandleFunc("/plugins/"+name+"/manifest.json", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(catalog) })
	mux.HandleFunc("/archive", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) })
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	catalog.Downloads = []PluginDownload{{OS: runtime.GOOS, Arch: runtime.GOARCH, URL: server.URL + "/archive", SHA256: sha256Hex(archive)}}
	if err := os.WriteFile(".wfctl.yaml", []byte(fmt.Sprintf("registries:\n  - name: fixture\n    type: static\n    url: %s\n    priority: 0\n", server.URL)), 0600); err != nil {
		t.Fatal(err)
	}
	manifest := &config.WfctlManifest{Version: 1, Plugins: []config.WfctlPluginEntry{{Name: name, Version: catalog.Version, Source: "github.com/fixture/" + name}}}
	lf := &config.WfctlLockfile{Version: 1, Plugins: map[string]config.WfctlLockPluginEntry{name: {Version: catalog.Version, Source: manifest.Plugins[0].Source}}}
	if err := config.PopulateWfctlLockfileProvenance(manifest, lf); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveWfctlManifest(wfctlManifestPath, manifest); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveWfctlLockfile(wfctlLockPath, lf); err != nil {
		t.Fatal(err)
	}
	beforeManifest, _ := os.ReadFile(wfctlManifestPath)
	beforeLock, _ := os.ReadFile(wfctlLockPath)
	plugins := filepath.Join(root, "plugins")
	for _, phase := range []string{"cold", "warm"} {
		t.Run(phase, func(t *testing.T) {
			if err := runPluginInstall([]string{"--locked", "--plugin-dir", plugins}); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(plugins, normalizePluginName(name))
			got, err := os.ReadFile(filepath.Join(dir, "plugin.json"))
			if err != nil {
				t.Fatal(err)
			}
			check(t, got, dir)
			afterManifest, _ := os.ReadFile(wfctlManifestPath)
			afterLock, _ := os.ReadFile(wfctlLockPath)
			if !bytes.Equal(beforeManifest, afterManifest) || !bytes.Equal(beforeLock, afterLock) {
				t.Error("locked install modified manifest or lock")
			}
		})
	}
}

func TestVerifiedRegistryMetadataConflictsPreserveExistingInstall(t *testing.T) {
	const name = "fixture"
	cases := []struct {
		title, archive string
		editCatalog    func(*RegistryManifest)
	}{
		{"wrong-name", `{"name":"wrong","version":"1.0.0","author":"x","description":"fixture"}`, nil},
		{"wrong-version", `{"name":"fixture","version":"2.0.0","author":"x","description":"fixture"}`, nil},
		{"duplicate-name-alias", `{"name":"wrong","Name":"fixture","version":"1.0.0","author":"x","description":"fixture"}`, nil},
		{"different-hook", `{"name":"fixture","version":"1.0.0","author":"x","description":"fixture","capabilities":{"buildHooks":[{"event":"post_build"}]}}`, func(m *RegistryManifest) {
			m.Capabilities = &RegistryCapabilities{BuildHooks: []RegistryBuildHook{{Event: "pre_build"}}}
		}},
		{"different-secret-sensitivity", `{"name":"fixture","version":"1.0.0","author":"x","description":"fixture","required_secrets":[{"name":"FIXTURE","sensitive":true}]}`, func(m *RegistryManifest) {
			m.RequiredSecrets = []PluginRequiredSecret{{Name: "FIXTURE", Sensitive: false}}
		}},
		{"different-config-target-scope", `{"name":"fixture","version":"1.0.0","author":"x","description":"fixture","config_targets":[{"provider":"github","scopes":["environment"]}]}`, func(m *RegistryManifest) {
			m.ConfigTargets = []PluginConfigTarget{{Provider: "github", Scopes: []string{"organization"}}}
		}},
		{"duplicate-target-alias", `{"name":"fixture","version":"1.0.0","author":"x","description":"fixture","secret_targets":[{"provider":"github-actions"},{"provider":"github","scopes":["env"]}]}`, nil},
		{"conflicting-iac-alias", `{"name":"fixture","version":"1.0.0","author":"x","description":"fixture","iacProvider":{"name":"other"},"capabilities":{"iacProvider":{"name":"fixture"}}}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.title, func(t *testing.T) {
			archive := buildPluginTarGz(t, name, []byte("#!/bin/sh\necho new\n"), []byte(tc.archive))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
			t.Cleanup(srv.Close)
			m := makeTestManifest(name, srv.URL+"/archive", sha256Hex(archive))
			if tc.editCatalog != nil {
				tc.editCatalog(m)
			}
			root := t.TempDir()
			dst := filepath.Join(root, name)
			if err := os.Mkdir(dst, 0700); err != nil {
				t.Fatal(err)
			}
			retained := []byte("retained prior installation")
			if err := os.WriteFile(filepath.Join(dst, "retained"), retained, 0600); err != nil {
				t.Fatal(err)
			}
			if err := installPluginFromManifest(root, name, m, nil, false); err == nil {
				t.Fatal("conflicting verified archive accepted")
			}
			got, err := os.ReadFile(filepath.Join(dst, "retained"))
			if err != nil || !bytes.Equal(got, retained) {
				t.Fatal("prior installation replaced on refusal")
			}
		})
	}
}

func TestVerifiedRegistryMetadataHistoricalVersionExcludesLatest(t *testing.T) {
	const name = "fixture"
	archive := buildPluginTarGz(t, name, []byte("#!/bin/sh\nexit 0\n"), []byte(`{"name":"fixture","version":"1.0.0","author":"x","description":"old archive","minEngineVersion":"0.86.1","iacServices":["old-service"],"capabilities":{"stepTypes":["old-step"]}}`))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	t.Cleanup(srv.Close)
	latest := makeTestManifestVersioned(name, "2.0.0", srv.URL+"/latest", sha256Hex([]byte("not latest archive")))
	latest.MinEngineVersion = "0.99.0"
	latest.Capabilities = &RegistryCapabilities{StepTypes: []string{"new-step"}, CLICommands: []RegistryCLICommand{{Name: "new-only"}}}
	selected := manifestForCompatibilityVersion(latest, &PluginVersionIndex{Versions: []PluginVersionRecord{{Version: "1.0.0", MinEngineVersion: "0.86.2", Downloads: []PluginDownload{{OS: runtime.GOOS, Arch: runtime.GOARCH, URL: srv.URL + "/old", SHA256: sha256Hex(archive)}}}}}, "1.0.0")
	root := t.TempDir()
	if err := installPluginFromManifest(root, name, selected, nil, false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, name, "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"old-step", "old-service", "0.86.2"} {
		if !bytes.Contains(got, []byte(word)) {
			t.Errorf("missing exact release metadata %s", word)
		}
	}
	for _, word := range []string{"new-step", "new-only", "0.99.0"} {
		if bytes.Contains(got, []byte(word)) {
			t.Errorf("latest release metadata inherited: %s", word)
		}
	}
}

func TestVerifiedRegistryMetadataAcceptsEquivalentTargetAliases(t *testing.T) {
	const name = "fixture"
	archive := buildPluginTarGz(t, name, []byte("#!/bin/sh\nexit 0\n"), []byte(`{"name":"fixture","version":"1.0.0","author":"x","description":"fixture","secret_targets":[{"provider":"aws-sm","scopes":["region"]}]}`))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	t.Cleanup(srv.Close)
	m := makeTestManifest(name, srv.URL+"/archive", sha256Hex(archive))
	m.SecretTargets = []PluginSecretTarget{{Provider: "aws", Scopes: []string{"REGION"}}}
	root := t.TempDir()
	if err := installPluginFromManifest(root, name, m, nil, false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, name, "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var installed installedPluginJSON
	if err = json.Unmarshal(got, &installed); err != nil {
		t.Fatal(err)
	}
	if len(installed.SecretTargets) != 1 || installed.SecretTargets[0].Provider != "aws-sm" || len(installed.SecretTargets[0].Scopes) != 1 || installed.SecretTargets[0].Scopes[0] != "region" {
		t.Fatal("archive target scope or spelling changed")
	}
}

func TestVerifiedRegistryMetadataLegacyNoManifest(t *testing.T) {
	const name = "fixture"
	archive := buildTarGz(t, map[string][]byte{name + "/fixture": []byte("#!/bin/sh\nexit 0\n")}, 0755)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	t.Cleanup(srv.Close)
	m := makeTestManifest(name, srv.URL+"/archive", sha256Hex(archive))
	m.MinEngineVersion = "0.86.1"
	root := t.TempDir()
	if err := installPluginFromManifest(root, name, m, nil, false); err != nil {
		t.Fatal(err)
	}
	loaded, err := engineplugin.LoadManifest(filepath.Join(root, name, "plugin.json"))
	if err != nil || loaded.Version != "1.0.0" || loaded.MinEngineVersion != "0.86.1" {
		t.Fatalf("legacy exact-release catalog fallback: %v", err)
	}
	latest := makeTestManifestVersioned(name, "2.0.0", srv.URL+"/latest", sha256Hex([]byte("latest")))
	historical := manifestForCompatibilityVersion(latest, &PluginVersionIndex{Versions: []PluginVersionRecord{{Version: "1.0.0", Downloads: m.Downloads}}}, "1.0.0")
	if err := installPluginFromManifest(root, name, historical, nil, false); err == nil {
		t.Fatal("historical manifest-less package acquired unrelated metadata")
	}
}

func TestVerifiedRegistryMetadataPreservesDeclarationArray(t *testing.T) {
	const name = "fixture"
	raw := []byte(`{"name":"fixture","version":"1.0.0","author":"test","description":"test","capabilities":[{"name":"fixture-capability","role":"provider","priority":4}]}`)
	archive := buildPluginTarGz(t, name, []byte("#!/bin/sh\nexit 0\n"), raw)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	t.Cleanup(srv.Close)
	m := makeTestManifest(name, srv.URL+"/archive", sha256Hex(archive))
	root := t.TempDir()
	if err := installPluginFromManifest(root, name, m, nil, false); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, name)
	loaded, err := engineplugin.LoadManifest(filepath.Join(dir, "plugin.json"))
	if err != nil || len(loaded.Capabilities) != 1 || loaded.Capabilities[0].Name != "fixture-capability" || loaded.Capabilities[0].Priority != 4 || readInstalledVersion(dir) != "1.0.0" {
		t.Fatalf("declared capability array lost: %v", err)
	}
	// There is no equivalent object shape for a relationship declaration.
	// Do not silently replace it with an unrelated catalog capability grant.
	m.Capabilities = &RegistryCapabilities{CLICommands: []RegistryCLICommand{{Name: "other-command"}}}
	if err := installPluginFromManifest(root, name, m, nil, false); err == nil {
		t.Fatal("incompatible catalog capability shape accepted")
	}
}

// An exact release's licensing/signature tier and a syntactically valid
// engine floor are authority metadata, not cosmetic prose. Neither the
// verified archive nor the catalog may silently contradict the other.
func TestVerifiedRegistryMetadataTierAndFloorAuthority(t *testing.T) {
	cases := []struct {
		name, archiveTier, catalogTier, archiveFloor, catalogFloor string
		legacy, wantReject                                         bool
		wantTier, wantFloor                                        string
	}{
		{name: "explicit-tier-downgrade", archiveTier: "core", catalogTier: "premium", archiveFloor: "0.86.1", catalogFloor: "0.86.1", wantReject: true},
		{name: "unknown-archive-tier", archiveTier: "unrecognized", wantReject: true},
		{name: "unknown-catalog-tier", catalogTier: "unrecognized", wantReject: true},
		{name: "invalid-archive-floor-no-catalog", archiveTier: "community", catalogTier: "community", archiveFloor: "not-semver", wantReject: true},
		{name: "archive-floor-whitespace", archiveFloor: " 0.86.1 ", wantReject: true},
		{name: "archive-floor-component-overflow", archiveFloor: "999999999999999999999999999.0.0", wantReject: true},
		{name: "legacy-catalog-floor-whitespace", legacy: true, catalogFloor: " 0.86.1 ", wantReject: true},
		{name: "invalid-catalog-floor-legacy", legacy: true, catalogTier: "community", catalogFloor: "not-semver", wantReject: true},
		{name: "unknown-catalog-tier-legacy", legacy: true, catalogTier: "unrecognized", wantReject: true},
		{name: "higher-valid-archive-floor", archiveTier: "community", catalogTier: "community", archiveFloor: "0.99.0", catalogFloor: "0.86.1", wantTier: "community", wantFloor: "0.99.0"},
		{name: "higher-valid-catalog-floor", archiveTier: "premium", catalogTier: "premium", archiveFloor: "0.86.1", catalogFloor: "0.99.0", wantTier: "premium", wantFloor: "0.99.0"},
		{name: "archive-only-valid-declarations", archiveTier: "premium", archiveFloor: "0.86.1", wantTier: "premium", wantFloor: "0.86.1"},
		{name: "catalog-only-valid-declarations", catalogTier: "premium", catalogFloor: "0.86.1", wantTier: "premium", wantFloor: "0.86.1"},
		{name: "legacy-valid-declarations", legacy: true, catalogTier: "community", catalogFloor: "0.86.1", wantTier: "community", wantFloor: "0.86.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const name = "fixture"
			raw := map[string]string{"name": name, "version": "1.0.0", "author": "test", "description": "test"}
			if tc.archiveTier != "" {
				raw["tier"] = tc.archiveTier
			}
			if tc.archiveFloor != "" {
				raw["minEngineVersion"] = tc.archiveFloor
			}
			encoded, err := json.Marshal(raw)
			if err != nil {
				t.Fatal(err)
			}
			archive := buildPluginTarGz(t, name, []byte("#!/bin/sh\nexit 0\n"), encoded)
			if tc.legacy {
				archive = buildTarGz(t, map[string][]byte{name + "/fixture": []byte("#!/bin/sh\nexit 0\n")}, 0755)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
			t.Cleanup(srv.Close)
			m := makeTestManifest(name, srv.URL+"/archive", sha256Hex(archive))
			m.Tier = tc.catalogTier
			m.MinEngineVersion = tc.catalogFloor
			root := t.TempDir()
			oldDir := filepath.Join(root, name)
			if err = os.MkdirAll(oldDir, 0700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(oldDir, "old-install")
			if err = os.WriteFile(marker, []byte("retain"), 0600); err != nil {
				t.Fatal(err)
			}
			err = installPluginFromManifest(root, name, m, nil, false)
			if tc.wantReject {
				if err == nil {
					loaded, loadErr := engineplugin.LoadManifest(filepath.Join(oldDir, "plugin.json"))
					if loadErr != nil {
						t.Fatal(loadErr)
					}
					t.Fatalf("accepted explicit conflicting/invalid authority: installed tier=%q floor=%q", loaded.Tier, loaded.MinEngineVersion)
				}
				if got, readErr := os.ReadFile(marker); readErr != nil || string(got) != "retain" {
					t.Fatal("rejected metadata changed prior installation")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := engineplugin.LoadManifest(filepath.Join(oldDir, "plugin.json"))
			if err != nil || string(loaded.Tier) != tc.wantTier || loaded.MinEngineVersion != tc.wantFloor {
				t.Fatalf("tier or floor lost: %v %v", loaded, err)
			}
		})
	}
}

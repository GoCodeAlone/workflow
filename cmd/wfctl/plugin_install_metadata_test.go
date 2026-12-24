package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
	engineplugin "github.com/GoCodeAlone/workflow/plugin"
)

func buildPluginArchiveWithRawManifest(t *testing.T, pluginName string, manifestBytes []byte, binaryContent []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	topDir := pluginName + "-" + runtime.GOOS + "-" + runtime.GOARCH
	binaryName := pluginName + "-" + runtime.GOOS + "-" + runtime.GOARCH
	if manifestBytes != nil {
		addTestTarFile(t, tw, topDir+"/plugin.json", 0o640, manifestBytes)
	}
	addTestTarFile(t, tw, topDir+"/"+binaryName, 0o755, binaryContent)

	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:])
}

func digitalOceanV220ArchiveManifestJSON() []byte {
	return []byte(`{
  "name": "workflow-plugin-digitalocean",
  "version": "2.2.0",
  "description": "DigitalOcean IaC provider with Spaces state backend",
  "author": "GoCodeAlone",
  "license": "MIT",
  "type": "external",
  "tier": "community",
  "minEngineVersion": "0.86.1",
  "iacServices": [
    "workflow.plugin.external.iac.IaCProviderRequired",
    "workflow.plugin.external.iac.IaCProviderEnumerator",
    "workflow.plugin.external.iac.IaCProviderDriftDetector",
    "workflow.plugin.external.iac.IaCProviderCredentialRevoker",
    "workflow.plugin.external.iac.IaCProviderMigrationRepairer",
    "workflow.plugin.external.iac.IaCProviderValidator",
    "workflow.plugin.external.iac.IaCProviderDriftConfigDetector",
    "workflow.plugin.external.iac.IaCProviderLogCapture",
    "workflow.plugin.external.iac.IaCProviderRequirementMapper",
    "workflow.plugin.external.iac.IaCProviderRegionLister",
    "workflow.plugin.external.iac.IaCProviderOwnership",
    "workflow.plugin.external.iac.IaCProviderFinalizer",
    "workflow.plugin.external.iac.IaCProviderCostEstimator",
    "workflow.plugin.external.iac.IaCProviderDestroyPlanner",
    "workflow.plugin.external.iac.IaCProviderImportSupport",
    "workflow.plugin.external.iac.ResourceDriver",
    "workflow.plugin.external.iac.IaCStateBackend"
  ],
  "iacProvider": {
    "computePlanVersion": "v2"
  },
  "capabilities": {
    "configProvider": false,
    "moduleTypes": ["iac.provider"],
    "stepTypes": ["step.iac_logs", "step.iac_scale"],
    "triggerTypes": [],
    "iacStateBackends": ["spaces"],
    "iacProvider": {
      "name": "digitalocean",
      "resourceTypes": ["infra.container_service", "infra.storage", "infra.dns"],
      "configSchema": {
        "infra.container_service": {
          "expose": {"type": "string", "default": "public"}
        }
      }
    }
  },
  "moduleInfraRequirementsV2": {
    "iac.provider": {
      "requires": [
        {"key": "do-region", "kind": "provider", "source": "digitalocean"}
      ]
    }
  }
}`)
}

func TestInstallPluginFromManifest_PreservesArchiveRuntimeMetadataAndReconcilesCatalogHooks(t *testing.T) {
	binaryBytes := []byte("#!/bin/sh\necho do-v2.2.0\n")
	archiveData, archiveSHA := buildPluginArchiveWithRawManifest(t, "workflow-plugin-digitalocean", digitalOceanV220ArchiveManifestJSON(), binaryBytes)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archiveData)
	}))
	t.Cleanup(srv.Close)

	// Compact catalog manifest: omits iacServices, iacStateBackends, minEngineVersion,
	// configSchema, and moduleInfraRequirementsV2, while supplying catalog-only
	// cliCommands, buildHooks, required_secrets, and required_config.
	catalog := &RegistryManifest{
		Name:        "workflow-plugin-digitalocean",
		Version:     "v2.2.0",
		Author:      "GoCodeAlone",
		Description: "DigitalOcean IaC provider (catalog summary)",
		Type:        "external",
		Tier:        "community",
		License:     "MIT",
		Repository:  "https://github.com/GoCodeAlone/workflow-plugin-digitalocean",
		Keywords:    []string{"digitalocean", "iac"},
		Capabilities: &RegistryCapabilities{
			ModuleTypes: []string{"iac.provider"},
			StepTypes:   []string{"step.iac_logs", "step.iac_scale"},
			IaCProvider: &RegistryIaCProvider{
				Name:          "digitalocean",
				ResourceTypes: []string{"infra.container_service", "infra.storage", "infra.dns"},
			},
			CLICommands: []RegistryCLICommand{
				{Name: "do-spaces", Description: "Manage DigitalOcean Spaces state"},
			},
			BuildHooks: []RegistryBuildHook{
				{Event: "pre_deploy", Priority: 20},
			},
		},
		RequiredSecrets: []PluginRequiredSecret{
			{Name: "DIGITALOCEAN_TOKEN", Sensitive: true, Description: "DO API token"},
		},
		SecretTargets: []PluginSecretTarget{
			{Provider: "github", Scopes: []string{"repo", "env"}},
		},
		RequiredConfig: []PluginRequiredConfig{
			{Name: "DO_REGION", Key: "region", Description: "Default DO region"},
		},
		ConfigTargets: []PluginConfigTarget{
			{Provider: "github", Scopes: []string{"repo"}},
		},
		Downloads: []PluginDownload{{
			OS:     runtime.GOOS,
			Arch:   runtime.GOARCH,
			URL:    srv.URL + "/workflow-plugin-digitalocean.tar.gz",
			SHA256: archiveSHA,
		}},
	}

	regPluginDir := t.TempDir()
	if err := installPluginFromManifest(regPluginDir, "digitalocean", catalog, nil, false); err != nil {
		t.Fatalf("installPluginFromManifest: %v", err)
	}

	urlPluginDir := t.TempDir()
	prevSkip := installSkipLockfileUpdate
	installSkipLockfileUpdate = true
	t.Cleanup(func() { installSkipLockfileUpdate = prevSkip })
	if err := installFromURL(srv.URL+"/workflow-plugin-digitalocean.tar.gz", urlPluginDir, archiveSHA, false); err != nil {
		t.Fatalf("installFromURL: %v", err)
	}

	// Binary bytes must match identically between direct URL and registry install.
	regBin, err := os.ReadFile(filepath.Join(regPluginDir, "digitalocean", "digitalocean"))
	if err != nil {
		t.Fatalf("read registry installed binary: %v", err)
	}
	urlBin, err := os.ReadFile(filepath.Join(urlPluginDir, "digitalocean", "digitalocean"))
	if err != nil {
		t.Fatalf("read url installed binary: %v", err)
	}
	if !bytes.Equal(regBin, urlBin) || !bytes.Equal(regBin, binaryBytes) {
		t.Fatalf("installed binary bytes differ between install paths")
	}

	// Load both manifests via the engine's canonical PluginManifest loader.
	regManifest, err := engineplugin.LoadManifest(filepath.Join(regPluginDir, "digitalocean", "plugin.json"))
	if err != nil {
		t.Fatalf("LoadManifest(registry): %v", err)
	}
	if err := regManifest.Validate(); err != nil {
		t.Fatalf("Validate(registry): %v", err)
	}
	urlManifest, err := engineplugin.LoadManifest(filepath.Join(urlPluginDir, "digitalocean", "plugin.json"))
	if err != nil {
		t.Fatalf("LoadManifest(url): %v", err)
	}

	// Validated runtime metadata from archive MUST be preserved identically.
	if len(regManifest.IaCServices) != 17 {
		t.Fatalf("IaCServices count = %d, want 17 (got %v)", len(regManifest.IaCServices), regManifest.IaCServices)
	}
	if !reflect.DeepEqual(regManifest.IaCServices, urlManifest.IaCServices) {
		t.Fatalf("IaCServices mismatch: registry=%v url=%v", regManifest.IaCServices, urlManifest.IaCServices)
	}
	if !reflect.DeepEqual(regManifest.IaCStateBackends, []string{"spaces"}) {
		t.Fatalf("IaCStateBackends = %v, want [spaces]", regManifest.IaCStateBackends)
	}
	if !reflect.DeepEqual(regManifest.IaCStateBackends, urlManifest.IaCStateBackends) {
		t.Fatalf("IaCStateBackends mismatch: registry=%v url=%v", regManifest.IaCStateBackends, urlManifest.IaCStateBackends)
	}
	if regManifest.MinEngineVersion != "0.86.1" {
		t.Fatalf("MinEngineVersion = %q, want 0.86.1", regManifest.MinEngineVersion)
	}
	if regManifest.MinEngineVersion != urlManifest.MinEngineVersion {
		t.Fatalf("MinEngineVersion mismatch: registry=%q url=%q", regManifest.MinEngineVersion, urlManifest.MinEngineVersion)
	}
	if regManifest.IaCProvider.Name != "digitalocean" || regManifest.IaCProvider.ComputePlanVersion != "v2" {
		t.Fatalf("IaCProvider = %+v, want name=digitalocean computePlanVersion=v2", regManifest.IaCProvider)
	}

	// Runtime provider discovery (findIaCPluginDir) must discover digitalocean + v2.
	foundDir, foundCPV, hasBin, err := findIaCPluginDir(regPluginDir, "digitalocean")
	if err != nil || foundDir != "digitalocean" || foundCPV != "v2" || !hasBin {
		t.Fatalf("findIaCPluginDir = (%q, %q, %v, %v), want (digitalocean, v2, true, nil)", foundDir, foundCPV, hasBin, err)
	}

	// Catalog-only metadata (CLI commands, build hooks, secrets, config) must be reconciled.
	manifests, err := LoadPluginManifests(regPluginDir)
	if err != nil {
		t.Fatalf("LoadPluginManifests: %v", err)
	}
	pm := manifests["workflow-plugin-digitalocean"]
	if pm == nil {
		t.Fatalf("LoadPluginManifests missing workflow-plugin-digitalocean (got keys: %v)", manifests)
	}
	if len(pm.Capabilities.CLICommands) != 1 || pm.Capabilities.CLICommands[0].Name != "do-spaces" {
		t.Fatalf("reconciled CLICommands = %+v, want [do-spaces]", pm.Capabilities.CLICommands)
	}
	if len(pm.Capabilities.BuildHooks) != 1 || pm.Capabilities.BuildHooks[0].Event != "pre_deploy" {
		t.Fatalf("reconciled BuildHooks = %+v, want [pre_deploy]", pm.Capabilities.BuildHooks)
	}
	if len(pm.ModuleInfraRequirementsV2["iac.provider"].Requires) != 1 {
		t.Fatalf("archive moduleInfraRequirementsV2 lost: %+v", pm.ModuleInfraRequirementsV2)
	}

	rawBytes, err := os.ReadFile(filepath.Join(regPluginDir, "digitalocean", "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(rawBytes, &rawMap); err != nil {
		t.Fatal(err)
	}
	capsMap, _ := rawMap["capabilities"].(map[string]any)
	iacProvMap, _ := capsMap["iacProvider"].(map[string]any)
	if _, ok := iacProvMap["configSchema"]; !ok {
		t.Fatalf("archive capabilities.iacProvider.configSchema lost in installed plugin.json:\n%s", string(rawBytes))
	}
	var pj installedPluginJSON
	if err := json.Unmarshal(rawBytes, &pj); err != nil {
		t.Fatal(err)
	}
	if len(pj.RequiredSecrets) != 1 || pj.RequiredSecrets[0].Name != "DIGITALOCEAN_TOKEN" {
		t.Fatalf("reconciled RequiredSecrets = %+v, want DIGITALOCEAN_TOKEN", pj.RequiredSecrets)
	}
	if len(pj.RequiredConfig) != 1 || pj.RequiredConfig[0].Name != "DO_REGION" {
		t.Fatalf("reconciled RequiredConfig = %+v, want DO_REGION", pj.RequiredConfig)
	}
}

func TestLockedInstallFallbackAndDirectURL_RuntimeMetadataParity(t *testing.T) {
	binaryBytes := []byte("#!/bin/sh\necho do-locked\n")
	archiveData, archiveSHA := buildPluginArchiveWithRawManifest(t, "workflow-plugin-digitalocean", digitalOceanV220ArchiveManifestJSON(), binaryBytes)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/do-v2.2.0.tar.gz":
			_, _ = w.Write(archiveData)
		case "/plugins/workflow-plugin-digitalocean/manifest.json", "/plugins/digitalocean/manifest.json":
			rm := &RegistryManifest{
				Name:        "workflow-plugin-digitalocean",
				Version:     "v2.2.0",
				Author:      "GoCodeAlone",
				Description: "DigitalOcean catalog entry",
				Type:        "external",
				Tier:        "community",
				License:     "MIT",
				Capabilities: &RegistryCapabilities{
					ModuleTypes: []string{"iac.provider"},
					IaCProvider: &RegistryIaCProvider{Name: "digitalocean"},
					CLICommands: []RegistryCLICommand{{Name: "do-locked-cmd"}},
				},
				Downloads: []PluginDownload{{
					OS:     runtime.GOOS,
					Arch:   runtime.GOARCH,
					URL:    srvURL + "/downloads/do-v2.2.0.tar.gz",
					SHA256: archiveSHA,
				}},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(rm)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	srvURL = srv.URL

	// 1. Locked install WITH platforms URL+SHA (direct archive path).
	platPluginDir := t.TempDir()
	platLock := &config.WfctlLockfile{
		Version: 1,
		Plugins: map[string]config.WfctlLockPluginEntry{
			"workflow-plugin-digitalocean": {
				Version: "v2.2.0",
				Source:  "github.com/GoCodeAlone/workflow-plugin-digitalocean",
				Platforms: map[string]config.WfctlLockPlatform{
					currentPlatformKey(): {
						URL:    srv.URL + "/downloads/do-v2.2.0.tar.gz",
						SHA256: archiveSHA,
					},
				},
			},
		},
	}
	if err := installFromWfctlLockfileWithOptions(platPluginDir, "", platLock, true); err != nil {
		t.Fatalf("locked platform install: %v", err)
	}

	// 2. Locked install WITHOUT platforms (registry fallback path) using local registry config.
	regWorkDir := t.TempDir()
	regCfg := "registries:\n  - name: local\n    type: static\n    url: " + srv.URL + "\n"
	if err := os.WriteFile(filepath.Join(regWorkDir, ".wfctl.yaml"), []byte(regCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(regWorkDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	regPluginDir := filepath.Join(regWorkDir, "plugins")
	regLock := &config.WfctlLockfile{
		Version: 1,
		Plugins: map[string]config.WfctlLockPluginEntry{
			"workflow-plugin-digitalocean": {
				Version: "v2.2.0",
				Source:  "github.com/GoCodeAlone/workflow-plugin-digitalocean",
			},
		},
	}
	if err := installFromWfctlLockfileWithOptions(regPluginDir, "", regLock, true); err != nil {
		t.Fatalf("locked registry fallback install: %v", err)
	}

	mPlat, err := engineplugin.LoadManifest(filepath.Join(platPluginDir, "digitalocean", "plugin.json"))
	if err != nil {
		t.Fatalf("LoadManifest(plat): %v", err)
	}
	mReg, err := engineplugin.LoadManifest(filepath.Join(regPluginDir, "digitalocean", "plugin.json"))
	if err != nil {
		t.Fatalf("LoadManifest(reg): %v", err)
	}

	if !reflect.DeepEqual(mReg.IaCServices, mPlat.IaCServices) || len(mReg.IaCServices) != 17 {
		t.Fatalf("IaCServices mismatch: reg=%d plat=%d", len(mReg.IaCServices), len(mPlat.IaCServices))
	}
	if !reflect.DeepEqual(mReg.IaCStateBackends, mPlat.IaCStateBackends) || !reflect.DeepEqual(mReg.IaCStateBackends, []string{"spaces"}) {
		t.Fatalf("IaCStateBackends mismatch: reg=%v plat=%v", mReg.IaCStateBackends, mPlat.IaCStateBackends)
	}
	if mReg.MinEngineVersion != mPlat.MinEngineVersion || mReg.MinEngineVersion != "0.86.1" {
		t.Fatalf("MinEngineVersion mismatch: reg=%q plat=%q", mReg.MinEngineVersion, mPlat.MinEngineVersion)
	}
}

func TestInstallPluginFromManifest_RepresentativeUnrelatedPlugin(t *testing.T) {
	archiveManifest := []byte(`{
  "name": "workflow-plugin-messaging",
  "version": "1.4.0",
  "author": "GoCodeAlone",
  "description": "Messaging broker and workflow step plugin",
  "type": "external",
  "minEngineVersion": "0.82.0",
  "workflowTypes": ["messaging.consumer"],
  "wiringHooks": ["messaging.wire_broker"],
  "overridableTypes": ["step.messaging_mock"],
  "modernizeRules": [
    {"id": "msg-v1-rename", "description": "Rename legacy broker key"}
  ],
  "capabilities": {
    "moduleTypes": ["messaging.broker"],
    "stepTypes": ["step.messaging_publish"],
    "triggerTypes": ["trigger.messaging_subscribe"],
    "portPaths": ["config.listen_port"],
    "onHookFailure": "warn"
  }
}`)
	archiveData, archiveSHA := buildPluginArchiveWithRawManifest(t, "workflow-plugin-messaging", archiveManifest, []byte("#!/bin/sh\necho msg\n"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archiveData)
	}))
	t.Cleanup(srv.Close)

	catalog := &RegistryManifest{
		Name:        "workflow-plugin-messaging",
		Version:     "1.4.0",
		Author:      "GoCodeAlone",
		Description: "Messaging plugin",
		Type:        "external",
		Tier:        "core",
		License:     "Apache-2.0",
		Capabilities: &RegistryCapabilities{
			ModuleTypes: []string{"messaging.broker"},
			StepTypes:   []string{"step.messaging_publish"},
			CLICommands: []RegistryCLICommand{{Name: "msg-inspect", Description: "Inspect message topics"}},
			BuildHooks:  []RegistryBuildHook{{Event: "post_build", Priority: 50}},
		},
		Downloads: []PluginDownload{{
			OS:     runtime.GOOS,
			Arch:   runtime.GOARCH,
			URL:    srv.URL + "/messaging.tar.gz",
			SHA256: archiveSHA,
		}},
	}

	pluginDir := t.TempDir()
	if err := installPluginFromManifest(pluginDir, "messaging", catalog, nil, false); err != nil {
		t.Fatalf("installPluginFromManifest(messaging): %v", err)
	}

	loaded, err := engineplugin.LoadManifest(filepath.Join(pluginDir, "messaging", "plugin.json"))
	if err != nil {
		t.Fatalf("LoadManifest(messaging): %v", err)
	}
	if loaded.MinEngineVersion != "0.82.0" {
		t.Fatalf("MinEngineVersion = %q, want 0.82.0", loaded.MinEngineVersion)
	}
	if !reflect.DeepEqual(loaded.WorkflowTypes, []string{"messaging.consumer"}) {
		t.Fatalf("WorkflowTypes = %v, want [messaging.consumer]", loaded.WorkflowTypes)
	}
	if !reflect.DeepEqual(loaded.WiringHooks, []string{"messaging.wire_broker"}) {
		t.Fatalf("WiringHooks = %v, want [messaging.wire_broker]", loaded.WiringHooks)
	}
	if !reflect.DeepEqual(loaded.OverridableTypes, []string{"step.messaging_mock"}) {
		t.Fatalf("OverridableTypes = %v, want [step.messaging_mock]", loaded.OverridableTypes)
	}
	if len(loaded.ModernizeRules) != 1 || loaded.ModernizeRules[0].ID != "msg-v1-rename" {
		t.Fatalf("ModernizeRules = %+v, want [msg-v1-rename]", loaded.ModernizeRules)
	}

	manifests, err := LoadPluginManifests(pluginDir)
	if err != nil {
		t.Fatalf("LoadPluginManifests: %v", err)
	}
	pm := manifests["workflow-plugin-messaging"]
	if pm == nil || len(pm.Capabilities.CLICommands) != 1 || pm.Capabilities.CLICommands[0].Name != "msg-inspect" {
		t.Fatalf("reconciled CLICommands = %+v", pm)
	}
	if len(pm.Capabilities.BuildHooks) != 1 || pm.Capabilities.BuildHooks[0].Event != "post_build" {
		t.Fatalf("reconciled BuildHooks = %+v", pm.Capabilities.BuildHooks)
	}
	if !reflect.DeepEqual(pm.Capabilities.PortPaths, []string{"config.listen_port"}) || pm.Capabilities.OnHookFailure != "warn" {
		t.Fatalf("archive capabilities fields lost: portPaths=%v onHookFailure=%q", pm.Capabilities.PortPaths, pm.Capabilities.OnHookFailure)
	}
}

func TestInstallPluginFromManifest_ConflictingAndMalformedArchiveFailsSafelyWithRollback(t *testing.T) {
	tests := []struct {
		name            string
		archiveManifest []byte
		catalogMutator  func(*RegistryManifest)
		badSHA          bool
		wantErrSubstr   string
	}{
		{
			name:            "name_mismatch",
			archiveManifest: []byte(`{"name":"workflow-plugin-other","version":"2.2.0","author":"GoCodeAlone","description":"wrong name"}`),
			wantErrSubstr:   "name",
		},
		{
			name:            "version_mismatch",
			archiveManifest: []byte(`{"name":"workflow-plugin-digitalocean","version":"2.1.0","author":"GoCodeAlone","description":"stale archive"}`),
			wantErrSubstr:   "version",
		},
		{
			name:            "min_engine_version_conflict",
			archiveManifest: []byte(`{"name":"workflow-plugin-digitalocean","version":"2.2.0","author":"GoCodeAlone","description":"ok","minEngineVersion":"0.86.1"}`),
			catalogMutator:  func(m *RegistryManifest) { m.MinEngineVersion = "0.80.1" },
			wantErrSubstr:   "minEngineVersion",
		},
		{
			name:            "iac_provider_name_conflict",
			archiveManifest: []byte(`{"name":"workflow-plugin-digitalocean","version":"2.2.0","author":"GoCodeAlone","description":"ok","capabilities":{"iacProvider":{"name":"aws"}}}`),
			catalogMutator: func(m *RegistryManifest) {
				m.Capabilities = &RegistryCapabilities{IaCProvider: &RegistryIaCProvider{Name: "digitalocean"}}
			},
			wantErrSubstr: "iacProvider",
		},
		{
			name:            "iac_compute_plan_version_conflict",
			archiveManifest: []byte(`{"name":"workflow-plugin-digitalocean","version":"2.2.0","author":"GoCodeAlone","description":"ok","iacProvider":{"computePlanVersion":"v1"}}`),
			catalogMutator: func(m *RegistryManifest) {
				m.IaCProvider = &RegistryIaCProvider{ComputePlanVersion: "v2"}
			},
			wantErrSubstr: "computePlanVersion",
		},
		{
			name:            "type_conflict",
			archiveManifest: []byte(`{"name":"workflow-plugin-digitalocean","version":"2.2.0","author":"GoCodeAlone","description":"ok","type":"builtin"}`),
			catalogMutator:  func(m *RegistryManifest) { m.Type = "external" },
			wantErrSubstr:   "type",
		},
		{
			name:            "corrupt_json",
			archiveManifest: []byte(`{"name":"workflow-plugin-digitalocean",`),
			wantErrSubstr:   "parse",
		},
		{
			name:            "invalid_manifest_missing_author",
			archiveManifest: []byte(`{"name":"workflow-plugin-digitalocean","version":"2.2.0","description":"missing author"}`),
			wantErrSubstr:   "author",
		},
		{
			name:            "incompatible_array_capabilities_with_catalog_hooks",
			archiveManifest: []byte(`{"name":"workflow-plugin-digitalocean","version":"2.2.0","author":"GoCodeAlone","description":"array caps","capabilities":[{"name":"iac","role":"provider"}]}`),
			catalogMutator: func(m *RegistryManifest) {
				m.Capabilities = &RegistryCapabilities{
					CLICommands: []RegistryCLICommand{{Name: "do-cmd"}},
				}
			},
			wantErrSubstr: "capabilities",
		},
		{
			name:            "checksum_mismatch",
			archiveManifest: []byte(`{"name":"workflow-plugin-digitalocean","version":"2.2.0","author":"GoCodeAlone","description":"ok"}`),
			badSHA:          true,
			wantErrSubstr:   "checksum mismatch",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pluginDir := t.TempDir()
			destDir := filepath.Join(pluginDir, "digitalocean")
			if err := os.MkdirAll(destDir, 0o750); err != nil {
				t.Fatal(err)
			}
			// Pre-install existing v1.0.0 to verify atomic rollback leaves it intact.
			existingManifest := `{"name":"workflow-plugin-digitalocean","version":"1.0.0","author":"GoCodeAlone","description":"existing"}`
			if err := os.WriteFile(filepath.Join(destDir, "plugin.json"), []byte(existingManifest), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(destDir, "digitalocean"), []byte("existing-bin"), 0o755); err != nil {
				t.Fatal(err)
			}

			archiveData, archiveSHA := buildPluginArchiveWithRawManifest(t, "workflow-plugin-digitalocean", tc.archiveManifest, []byte("#!/bin/sh\necho bad\n"))
			if tc.badSHA {
				archiveSHA = strings.Repeat("0", 64)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(archiveData)
			}))
			t.Cleanup(srv.Close)

			catalog := &RegistryManifest{
				Name:        "workflow-plugin-digitalocean",
				Version:     "v2.2.0",
				Author:      "GoCodeAlone",
				Description: "DigitalOcean provider",
				Type:        "external",
				Tier:        "community",
				License:     "MIT",
				Downloads: []PluginDownload{{
					OS:     runtime.GOOS,
					Arch:   runtime.GOARCH,
					URL:    srv.URL + "/bad.tar.gz",
					SHA256: archiveSHA,
				}},
			}
			if tc.catalogMutator != nil {
				tc.catalogMutator(catalog)
			}

			err := installPluginFromManifest(pluginDir, "digitalocean", catalog, nil, false)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErrSubstr)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErrSubstr)) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErrSubstr)
			}

			// Verify existing installation was NOT mutated and staging dir was cleaned up.
			if got := readInstalledVersion(destDir); got != "1.0.0" {
				t.Fatalf("existing installed version mutated to %q, want 1.0.0", got)
			}
			if gotBin, _ := os.ReadFile(filepath.Join(destDir, "digitalocean")); string(gotBin) != "existing-bin" {
				t.Fatalf("existing binary mutated: %q", string(gotBin))
			}
			if _, statErr := os.Stat(destDir + ".installing"); !os.IsNotExist(statErr) {
				t.Fatalf("staging directory left behind after failed install")
			}
		})
	}
}

func TestInstallPluginFromManifest_ArrayCapabilitiesWithoutConflictingCatalogHooks(t *testing.T) {
	archiveManifest := []byte(`{
  "name": "workflow-plugin-canonical",
  "version": "1.2.0",
  "author": "GoCodeAlone",
  "description": "Canonical array capabilities plugin",
  "minEngineVersion": "0.85.0",
  "moduleTypes": ["canonical.mod"],
  "iacServices": ["workflow.plugin.external.iac.IaCStateBackend"],
  "iacStateBackends": ["gcs"],
  "capabilities": [
    {"name": "state-backend", "role": "provider", "priority": 10}
  ]
}`)
	archiveData, archiveSHA := buildPluginArchiveWithRawManifest(t, "workflow-plugin-canonical", archiveManifest, []byte("#!/bin/sh\necho canonical\n"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archiveData)
	}))
	t.Cleanup(srv.Close)

	catalog := &RegistryManifest{
		Name:        "workflow-plugin-canonical",
		Version:     "1.2.0",
		Author:      "GoCodeAlone",
		Description: "Canonical plugin",
		Type:        "external",
		Tier:        "community",
		License:     "MIT",
		Downloads: []PluginDownload{{
			OS:     runtime.GOOS,
			Arch:   runtime.GOARCH,
			URL:    srv.URL + "/canonical.tar.gz",
			SHA256: archiveSHA,
		}},
	}

	pluginDir := t.TempDir()
	if err := installPluginFromManifest(pluginDir, "canonical", catalog, nil, false); err != nil {
		t.Fatalf("installPluginFromManifest(canonical): %v", err)
	}

	loaded, err := engineplugin.LoadManifest(filepath.Join(pluginDir, "canonical", "plugin.json"))
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if len(loaded.Capabilities) != 1 || loaded.Capabilities[0].Name != "state-backend" {
		t.Fatalf("Capabilities array lost: %+v", loaded.Capabilities)
	}
	if !reflect.DeepEqual(loaded.IaCStateBackends, []string{"gcs"}) {
		t.Fatalf("IaCStateBackends = %v, want [gcs]", loaded.IaCStateBackends)
	}
	if !reflect.DeepEqual(loaded.IaCServices, []string{"workflow.plugin.external.iac.IaCStateBackend"}) {
		t.Fatalf("IaCServices = %v", loaded.IaCServices)
	}
	if loaded.MinEngineVersion != "0.85.0" {
		t.Fatalf("MinEngineVersion = %q, want 0.85.0", loaded.MinEngineVersion)
	}
	if err := runPluginInfo([]string{"-plugin-dir", pluginDir, "canonical"}); err != nil {
		t.Fatalf("runPluginInfo(canonical array capabilities): %v", err)
	}
}

func TestReconcileInstalledManifest_RejectsSymlinkAndNonRegularFiles(t *testing.T) {
	catalog := &RegistryManifest{
		Name:        "workflow-plugin-safe",
		Version:     "1.0.0",
		Author:      "GoCodeAlone",
		Description: "Safe manifest test",
	}

	t.Run("symlink_plugin_json", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "outside.json")
		origContent := []byte(`{"name":"workflow-plugin-safe","version":"1.0.0","author":"GoCodeAlone","description":"outside"}`)
		if err := os.WriteFile(target, origContent, 0o600); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(dir, "plugin.json")
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatal(err)
		}
		err := reconcileInstalledManifest(linkPath, "safe", catalog)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error for symlink, got: %v", err)
		}
		got, _ := os.ReadFile(target)
		if !bytes.Equal(got, origContent) {
			t.Fatalf("symlink target was modified")
		}
	})

	t.Run("directory_plugin_json", func(t *testing.T) {
		dir := t.TempDir()
		manifestDir := filepath.Join(dir, "plugin.json")
		if err := os.Mkdir(manifestDir, 0o750); err != nil {
			t.Fatal(err)
		}
		err := reconcileInstalledManifest(manifestDir, "safe", catalog)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error for directory, got: %v", err)
		}
	})
}

func TestInstallPluginFromManifest_LegacyArchiveWithoutManifestFallback(t *testing.T) {
	// Legacy flat archive: binary only, NO plugin.json.
	archiveData, archiveSHA := buildPluginArchiveWithRawManifest(t, "workflow-plugin-legacy", nil, []byte("#!/bin/sh\necho legacy\n"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archiveData)
	}))
	t.Cleanup(srv.Close)

	catalog := &RegistryManifest{
		Name:             "workflow-plugin-legacy",
		Version:          "0.5.0",
		Author:           "GoCodeAlone",
		Description:      "Legacy archive without embedded plugin.json",
		Type:             "external",
		Tier:             "community",
		License:          "MIT",
		MinEngineVersion: "0.80.0",
		IaCServices:      []string{"workflow.plugin.external.iac.IaCStateBackend"},
		IaCStateBackends: []string{"s3"},
		Capabilities: &RegistryCapabilities{
			ModuleTypes:      []string{"legacy.mod"},
			IaCStateBackends: []string{"s3"},
			CLICommands:      []RegistryCLICommand{{Name: "legacy-cmd"}},
			BuildHooks:       []RegistryBuildHook{{Event: "pre_build", Priority: 1}},
		},
		Downloads: []PluginDownload{{
			OS:     runtime.GOOS,
			Arch:   runtime.GOARCH,
			URL:    srv.URL + "/legacy.tar.gz",
			SHA256: archiveSHA,
		}},
	}

	pluginDir := t.TempDir()
	if err := installPluginFromManifest(pluginDir, "legacy", catalog, nil, false); err != nil {
		t.Fatalf("installPluginFromManifest(legacy): %v", err)
	}

	loaded, err := engineplugin.LoadManifest(filepath.Join(pluginDir, "legacy", "plugin.json"))
	if err != nil {
		t.Fatalf("LoadManifest(legacy): %v", err)
	}
	if loaded.MinEngineVersion != "0.80.0" {
		t.Fatalf("MinEngineVersion = %q, want 0.80.0", loaded.MinEngineVersion)
	}
	if !reflect.DeepEqual(loaded.IaCStateBackends, []string{"s3"}) {
		t.Fatalf("IaCStateBackends = %v, want [s3]", loaded.IaCStateBackends)
	}
	if !reflect.DeepEqual(loaded.IaCServices, []string{"workflow.plugin.external.iac.IaCStateBackend"}) {
		t.Fatalf("IaCServices = %v", loaded.IaCServices)
	}
}

func TestWriteInstalledManifest_PreservesRuntimeFieldsDirect(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plugin.json")
	rm := &RegistryManifest{
		Name:             "workflow-plugin-direct",
		Version:          "1.0.0",
		Author:           "GoCodeAlone",
		Description:      "direct write test",
		Type:             "external",
		Tier:             "community",
		License:          "MIT",
		Homepage:         "https://example.com/direct",
		MinEngineVersion: "0.86.1",
		IaCServices:      []string{"workflow.plugin.external.iac.IaCProviderRequired", "workflow.plugin.external.iac.IaCStateBackend"},
		IaCStateBackends: []string{"spaces"},
		Capabilities: &RegistryCapabilities{
			ModuleTypes:      []string{"iac.provider"},
			IaCStateBackends: []string{"spaces"},
			IaCServices:      []string{"workflow.plugin.external.iac.IaCStateBackend"},
		},
	}
	if err := writeInstalledManifest(path, rm); err != nil {
		t.Fatalf("writeInstalledManifest: %v", err)
	}
	loaded, err := engineplugin.LoadManifest(path)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if loaded.MinEngineVersion != "0.86.1" {
		t.Fatalf("MinEngineVersion = %q, want 0.86.1", loaded.MinEngineVersion)
	}
	if !reflect.DeepEqual(loaded.IaCStateBackends, []string{"spaces"}) {
		t.Fatalf("IaCStateBackends = %v, want [spaces]", loaded.IaCStateBackends)
	}
	if len(loaded.IaCServices) != 2 {
		t.Fatalf("IaCServices = %v, want 2 services", loaded.IaCServices)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), fmt.Sprintf(`"homepage": %q`, rm.Homepage)) {
		t.Fatalf("expected homepage in plugin.json:\n%s", string(raw))
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/GoCodeAlone/workflow/config"
)

// These legacy and transaction controls are separate from strict admission.
type retained414 struct {
	Archive  []byte            `json:"archive_base64"`
	Manifest string            `json:"manifest_yaml"`
	Lock     string            `json:"lock_yaml"`
	Receipt  string            `json:"receipt_canonical_utf8"`
	Files    map[string]string `json:"expected_installed_sha256"`
	Drift    string            `json:"drift_ui_utf8"`
}

func loadRetained414(t *testing.T) retained414 {
	t.Helper()
	data, err := os.ReadFile("testdata/lock414/retained.json")
	if err != nil {
		t.Fatal(err)
	}
	var v retained414
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func write414(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The commands own process-wide settings, so these tests must stay serial.
func isolate414(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "PATH", globalPluginDirEnv} {
		t.Setenv(key, root)
	}
	client, registry := http.DefaultClient, registryHTTPClient
	t.Cleanup(func() { http.DefaultClient, registryHTTPClient = client, registry })
	deny := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("unexpected network request")
		return nil, errors.New("offline fixture")
	})}
	http.DefaultClient, registryHTTPClient = deny, deny
}

func TestLockedProvenanceRefusals414(t *testing.T) {
	for _, tc := range []struct{ id, field, reason string }{
		{"digest-absent", "lockfile_sha256", "lockfile provenance missing"},
		{"manifest-digest", "source_manifest_sha256", "lockfile is stale"},
		{"lock-digest", "lockfile_sha256", "lockfile checksum mismatch"},
	} {
		for _, entry := range []string{"go", "yaml", "locked", "ci"} {
			t.Run(tc.id+"/"+entry, func(t *testing.T) {
				v := loadRetained414(t)
				isolate414(t)
				var lock map[string]any
				if err := json.Unmarshal([]byte(v.Lock), &lock); err != nil {
					t.Fatal(err)
				}
				if tc.id == "digest-absent" {
					delete(lock, tc.field)
				} else {
					lock[tc.field] = strings.Repeat("0", 64)
				}
				data, err := json.Marshal(lock)
				if err != nil {
					t.Fatal(err)
				}
				write414(t, "wfctl.yaml", v.Manifest)
				write414(t, ".wfctl-lock.yaml", string(data))
				write414(t, "installed/alpha/prior", "unchanged")
				before := mixedLockTree(t, ".")
				args := []string{"--manifest", "wfctl.yaml", "--lock-file", ".wfctl-lock.yaml", "--plugin-dir", "installed"}
				switch entry {
				case "go":
					var m config.WfctlManifest
					var l config.WfctlLockfile
					if err := yaml.Unmarshal([]byte(v.Manifest), &m); err != nil {
						t.Fatal(err)
					}
					if err := yaml.Unmarshal(data, &l); err != nil {
						t.Fatal(err)
					}
					err = config.ValidateWfctlLockfileProvenance(&m, &l)
				case "yaml":
					err = validateLockfileProvenanceForManifest("wfctl.yaml", ".wfctl-lock.yaml")
				case "locked":
					err = runPluginInstall(append([]string{"--locked"}, args...))
				case "ci":
					err = runPluginCI(args)
				}
				if err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("got %v, want %s", err, tc.reason)
				}
				if !maps.Equal(before, mixedLockTree(t, ".")) {
					t.Fatal("refusal changed project files or prior tree")
				}
			})
		}
	}
}

type retainedPlugin414 struct {
	Name, Version, Source string
	Asset                 struct{ URL, SHA256, Size string }
}

// This pin comes from the independent synthetic harness policy. No issuer
// verification or release authority is inferred from the two project digests.
func (v retained414) pinnedPlugin(t *testing.T, target string) retainedPlugin414 {
	t.Helper()
	const pin = "fdc1fb3c0599d1cec42aaada5b6fe51b550507bad7dc1d584cd2a8c1106e46c5"
	var value any
	if err := json.Unmarshal([]byte(v.Receipt), &value); err != nil {
		t.Fatal(err)
	}
	canonical, err := workflowCanonicalJSONV1(value)
	if err != nil || string(canonical) != v.Receipt || sha256Hex(canonical) != pin {
		t.Fatalf("synthetic canonical receipt disagrees with the independent pin: %v", err)
	}
	var receipt struct {
		Platform string
		Plugins  []retainedPlugin414
	}
	if err := json.Unmarshal(canonical, &receipt); err != nil || receipt.Platform != target || len(receipt.Plugins) != 1 {
		t.Fatalf("unexpected retained receipt: %v", err)
	}
	return receipt.Plugins[0]
}

// Legacy characterization only. Both canonical digests describe their own
// inputs. Strict admission must refuse this version drift (matrix pin-version).
// Neither form is passed to an installer or a transport.
func TestLegacyProvenanceVersionDrift414(t *testing.T) {
	for _, form := range []string{"typed", "yaml"} {
		t.Run(form, func(t *testing.T) {
			v := loadRetained414(t)
			p := v.pinnedPlugin(t, "linux-amd64")
			var m config.WfctlManifest
			var l config.WfctlLockfile
			if err := yaml.Unmarshal([]byte(v.Manifest), &m); err != nil {
				t.Fatal(err)
			}
			if err := yaml.Unmarshal([]byte(v.Lock), &l); err != nil {
				t.Fatal(err)
			}
			if len(m.Plugins) != 1 || m.Plugins[0].Name != p.Name || m.Plugins[0].Version != p.Version || l.Plugins[p.Name].Version != p.Version {
				t.Fatal("original project pins must match the retained receipt")
			}
			original := m.Plugins[0].Version
			oldDigest := l.LockfileSHA256
			entry := l.Plugins[p.Name]
			entry.Version = "1.0.1"
			l.Plugins[p.Name] = entry
			if err := config.PopulateWfctlLockfileProvenance(&m, &l); err != nil {
				t.Fatal(err)
			}
			if form == "yaml" {
				dir := t.TempDir()
				manifestPath, lockPath := filepath.Join(dir, "wfctl.yaml"), filepath.Join(dir, ".wfctl-lock.yaml")
				data, err := yaml.Marshal(&l)
				if err != nil {
					t.Fatal(err)
				}
				write414(t, manifestPath, v.Manifest)
				write414(t, lockPath, string(data))
				reloadedManifest, err := config.LoadWfctlManifest(manifestPath)
				if err != nil {
					t.Fatal(err)
				}
				reloadedLock, err := config.LoadWfctlLockfile(lockPath)
				if err != nil {
					t.Fatal(err)
				}
				m, l = *reloadedManifest, *reloadedLock
			}
			drifted := l.Plugins[p.Name].Version
			if len(m.Plugins) != 1 || m.Plugins[0].Version != original || drifted != entry.Version || drifted == original || l.LockfileSHA256 == oldDigest {
				t.Fatal("expected a changed lock version and digest with the original manifest pin")
			}
			if err := config.ValidateWfctlLockfileProvenance(&m, &l); err != nil {
				t.Fatalf("legacy self-consistent provenance changed: %v", err)
			}
		})
	}
}

func TestRetainedArchiveControl414(t *testing.T) {
	const target = "linux-amd64"
	v := loadRetained414(t)
	isolate414(t)
	p := v.pinnedPlugin(t, target)
	write414(t, "wfctl.yaml", v.Manifest)
	write414(t, ".wfctl-lock.yaml", v.Lock)
	m, err := config.LoadWfctlManifest("wfctl.yaml")
	if err != nil {
		t.Fatal(err)
	}
	l, err := config.LoadWfctlLockfile(".wfctl-lock.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.ValidateWfctlLockfileProvenance(m, l); err != nil {
		t.Fatal(err)
	}
	entry := l.Plugins[p.Name]
	selected := entry.Platforms[target]
	if len(m.Plugins) != 1 || len(l.Plugins) != 1 || m.Plugins[0].Name != p.Name ||
		m.Plugins[0].Version != p.Version || entry.Version != p.Version ||
		m.Plugins[0].Source != p.Source || entry.Source != p.Source ||
		selected.SHA256 != p.Asset.SHA256 || selected.URL != p.Asset.URL {
		t.Fatal("project fixture disagrees with pinned selection")
	}
	if len(v.Archive) != 319 || p.Asset.Size != "319" {
		t.Fatal("retained archive size changed")
	}
	if err := verifyChecksum(v.Archive, p.Asset.SHA256); err != nil {
		t.Fatal(err)
	}
	if err := verifyChecksum(v.Archive[:len(v.Archive)-1], p.Asset.SHA256); err == nil {
		t.Fatal("accepted incomplete archive")
	}

	// Check the existing extractor and transaction independently. Nothing
	// invokes a plugin, an installer, or a remote fetch.
	want := map[string]string{".": "directory", "ui": "directory"}
	for path, digest := range v.Files {
		want[filepath.FromSlash(path)] = digest
	}
	materialize := func(root string) {
		t.Helper()
		dir := filepath.Join(root, p.Name)
		if err := extractTarGz(v.Archive, dir); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(mixedLockTree(t, dir), want) {
			t.Fatal("unexpected extracted inventory")
		}
		if err := writeLockfileInstallMetadata(root, p.Name, entry, target, selected); err != nil {
			t.Fatal(err)
		}
	}
	materialize("installed")
	materialize("stage")
	write414(t, "stage/beta/value", "new")
	write414(t, "installed/beta/value", "prior")
	write414(t, "installed/alpha/ui/index.txt", v.Drift)
	write414(t, "installed/unrelated/value", "unchanged")
	before := mixedLockTree(t, "installed")
	if before[filepath.FromSlash("alpha/ui/index.txt")] == v.Files["ui/index.txt"] {
		t.Fatal("drift fixture must differ from the retained bytes")
	}
	uiMismatch := errors.New("final UI bytes disagree with verified archive")
	verify := func() error {
		got := mixedLockTree(t, "installed/alpha")
		ui := filepath.FromSlash("ui/index.txt")
		if got[ui] != want[ui] {
			return uiMismatch
		}
		delete(got, lockfileInstallMetadataName)
		if !maps.Equal(got, want) || mixedLockTree(t, "installed/beta")["value"] != sha256Hex([]byte("new")) {
			return errors.New("final verifier did not observe both candidates")
		}
		raw, err := os.ReadFile(filepath.Join("installed", "alpha", lockfileInstallMetadataName))
		if err != nil {
			return err
		}
		var meta lockfileInstallMetadata
		if err := json.Unmarshal(raw, &meta); err != nil {
			return err
		}
		if meta != (lockfileInstallMetadata{Version: p.Version, Source: p.Source, Platform: target, URL: p.Asset.URL, SHA256: p.Asset.SHA256}) {
			return errors.New("generated receipt disagrees with pinned selection")
		}
		return nil
	}
	fail := errors.New("synthetic failure after both replacements")
	err = commitPluginTransaction("stage", "installed", func() error {
		if err := verify(); err != nil {
			return err
		}
		return fail
	})
	if !errors.Is(err, fail) || !maps.Equal(before, mixedLockTree(t, "installed")) {
		t.Fatalf("prior tree including UI drift was not restored: %v", err)
	}

	// Distinguish a real final-ui disagreement from the injected failure
	// above. Change only the UI bytes after both candidates were renamed.
	materialize("stage")
	write414(t, "stage/beta/value", "new")
	err = commitPluginTransaction("stage", "installed", func() error {
		if err := verify(); err != nil {
			return errors.New("candidates did not match before simulated UI drift")
		}
		write414(t, "installed/alpha/ui/index.txt", "changed after rename")
		return verify()
	})
	if !errors.Is(err, uiMismatch) || !maps.Equal(before, mixedLockTree(t, "installed")) {
		t.Fatalf("final UI mismatch did not restore the prior tree: %v", err)
	}

	// Rebuild the stage from the same verified bytes after rollback.
	materialize("stage")
	write414(t, "stage/beta/value", "new")
	if err := commitPluginTransaction("stage", "installed", verify); err != nil {
		t.Fatal(err)
	}
	if err := verify(); err != nil {
		t.Fatalf("committed payload readback: %v", err)
	}
	expected := maps.Clone(before)
	expected[filepath.FromSlash("alpha/ui/index.txt")] = v.Files["ui/index.txt"]
	expected[filepath.FromSlash("beta/value")] = sha256Hex([]byte("new"))
	if !maps.Equal(expected, mixedLockTree(t, "installed")) {
		t.Fatal("successful retry changed more than the stale UI and second entry")
	}
}

// A public mock exercises only the existing URL reader. It borrows synthetic
// bytes from the vector and never uses its retained-only receipt.
func TestPublicMockReader414(t *testing.T) {
	v := loadRetained414(t)
	isolate414(t)
	const address = "https://public.invalid/alpha.tar.gz"
	calls := 0
	http.DefaultClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodGet || r.URL.String() != address {
			return nil, errors.New("unexpected mock request")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(v.Archive)), ContentLength: int64(len(v.Archive)), Request: r}, nil
	})}
	defer setDownloadProgressQuiet(true)()
	got, err := downloadURL(address)
	if err != nil || calls != 1 || !bytes.Equal(got, v.Archive) {
		t.Fatalf("public mock archive mismatch, calls=%d: %v", calls, err)
	}
}

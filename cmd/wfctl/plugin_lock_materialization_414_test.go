package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/GoCodeAlone/workflow/config"
)

// Fixture controls only. The combined operation and its ordering assertions
// remain pending in testdata/lock414/materialization_cases.json.
type payload414 struct {
	archive []byte
	files   map[string]string // independently expected relative path -> SHA-256
}

func syntheticPayload414(t *testing.T, name, platform string) payload414 {
	t.Helper()
	files := map[string][]byte{
		name:                   []byte("inert " + name + " " + platform + " fixture\n"),
		"plugin.json":          minimalPluginJSON(name, "1.0.0"),
		"ui/index.txt":         []byte(name + " UI\n"),
		"config/defaults.json": []byte("{\"enabled\":false}\n"),
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	expected := make(map[string]string)
	for _, member := range slices.Sorted(maps.Keys(files)) {
		data := files[member]
		expected[member] = sha256Hex(data)
		mode := int64(0o644)
		if member == name {
			mode = 0o755
		}
		addTestTarFile(t, tw, name+"-"+platform+"/"+member, mode, data)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return payload414{archive: buf.Bytes(), files: expected}
}

// Establish expected payloads and the synthetic authority before creating
// independent delivery copies. Neither the tree under test nor received bytes
// are used as the source of expected values.
func pair414(t *testing.T, platform, access, variant string) (pluginLockPreflight, map[string]payload414) {
	t.Helper()
	a := newAdmission414(t)
	a.addBeta(t, false)
	var receipt map[string]any
	if err := json.Unmarshal(a.input.Receipt, &receipt); err != nil {
		t.Fatal(err)
	}
	receipt["platform"] = platform
	a.input.Policy.Access = access
	a.input.Policy.Platform = platform
	a.input.Platform = platform
	payloads := make(map[string]payload414)
	for _, raw := range receipt["plugins"].([]any) {
		row := raw.(map[string]any)
		name := row["name"].(string)
		asset := row["asset"].(map[string]any)
		var payload payload414
		if name == "alpha" && platform == "linux-amd64" {
			v := loadRetained414(t)
			p := v.pinnedPlugin(t, platform)
			if strconv.Itoa(len(v.Archive)) != p.Asset.Size || sha256Hex(v.Archive) != p.Asset.SHA256 {
				t.Fatal("retained alpha differs from its independent pin")
			}
			payload = payload414{archive: v.Archive, files: v.Files}
		} else {
			payload = syntheticPayload414(t, name, platform)
		}
		size := len(payload.archive)
		if name == "beta" && variant == "second-size" {
			size++
		}
		if name == "beta" && variant == "private-last" {
			row["visibility"] = "private"
		}
		base := name + "-" + platform
		row["executable_member"] = base + "/" + name
		asset["filename"] = base + ".tar.gz"
		asset["size"] = strconv.Itoa(size)
		locked := a.lock.Plugins[name]
		approved := config.WfctlLockPlatform{URL: locked.Source + "/v1.0.0/" + base + ".tar.gz", SHA256: sha256Hex(payload.archive)}
		asset["url"], asset["sha256"] = approved.URL, approved.SHA256
		locked.Platforms = map[string]config.WfctlLockPlatform{platform: approved}
		a.lock.Plugins[name] = locked
		payloads[name] = payload
	}
	canonical, err := workflowCanonicalJSONV1(receipt)
	if err != nil {
		t.Fatal(err)
	}
	a.repin(string(canonical))
	if err := config.PopulateWfctlLockfileProvenance(&a.manifest, &a.lock); err != nil {
		t.Fatal(err)
	}
	m, err := yaml.Marshal(a.manifest)
	if err != nil {
		t.Fatal(err)
	}
	l, err := yaml.Marshal(a.lock)
	if err != nil {
		t.Fatal(err)
	}
	return pluginLockPreflight{manifest: m, lock: l, admission: a.input}, payloads
}

// The inventory includes directory membership and regular-file type. Check
// executable status separately from hashes on hosts with POSIX modes.
func checkPayload414(t *testing.T, root string, p config.WfctlLockSelection, want map[string]string) {
	t.Helper()
	expected := map[string]string{".": "directory"}
	for file, digest := range want {
		expected[filepath.FromSlash(file)] = digest
		for dir := filepath.Dir(filepath.FromSlash(file)); dir != "."; dir = filepath.Dir(dir) {
			expected[dir] = "directory"
		}
	}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("unexpected non-regular file")
		}
		if runtime.GOOS != "windows" && runtime.GOOS != "plan9" && runtime.GOOS != "js" && runtime.GOOS != "wasip1" {
			executable := path == filepath.Join(root, p.InstalledName)
			if (info.Mode().Perm()&0o111 != 0) != executable {
				return errors.New("unexpected executable mode")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(expected, mixedLockTree(t, root)) {
		t.Fatal("payload inventory differs from fixture")
	}
}

func TestMaterializationFixture414(t *testing.T) {
	// Both explicit targets run on every host. At least one differs from it.
	for _, platform := range []string{"linux-amd64", "linux-arm64"} {
		for _, access := range []string{"retained-only", "public-mock"} {
			for _, entry := range []string{"locked", "ci"} {
				for _, variant := range []string{"private-last", "second-size", "second-digest", "exact"} {
					t.Run(strings.Join([]string{platform, access, entry, variant}, "/"), func(t *testing.T) {
						checkMaterializationFixture414(t, platform, access, entry, variant)
					})
				}
			}
		}
	}
}

func checkMaterializationFixture414(t *testing.T, platform, access, entry, variant string) {
	t.Helper()
	pre, payloads := pair414(t, platform, access, variant)
	isolate414(t)
	write414(t, "installed/unrelated/value", "unchanged")
	before := mixedLockTree(t, ".")
	var err error
	if entry == "locked" {
		err = runPluginInstallMode([]string{"--locked"}, nil, &pre)
	} else {
		err = runPluginCIMode(nil, &pre)
	}
	if !maps.Equal(before, mixedLockTree(t, ".")) {
		t.Fatal("preflight changed fixture")
	}
	if variant == "private-last" {
		if !errors.Is(err, config.ErrWfctlLockReceipt) || pre.plan != nil {
			t.Fatalf("private entry must refuse the entire set: %v", err)
		}
		return
	}
	if err != nil || pre.plan == nil {
		t.Fatalf("fixture admission: %v", err)
	}
	plan := pre.plan
	clear(pre.manifest)
	clear(pre.lock)
	clear(pre.admission.Receipt)
	selected := plan.Selections()
	if plan.Policy().Platform != platform || plan.Policy().Access != access || len(selected) != 2 || selected[0].Name != "alpha" || selected[1].Name != "beta" {
		t.Fatal("unexpected plan")
	}
	delivered := make(map[string][]byte)
	for _, p := range selected {
		base := p.Name + "-" + platform
		if p.InstalledName != p.Name || p.Role != "plugin" || p.ExecutableMember != base+"/"+p.Name || p.Asset.Filename != base+".tar.gz" {
			t.Fatalf("%s: unexpected target or executable identity", p.Name)
		}
		data := bytes.Clone(payloads[p.Name].archive)
		if variant == "second-digest" && p.Name == "beta" {
			data[len(data)-1] ^= 1
		}
		delivered[p.Name] = data
		sizeMatches := strconv.Itoa(len(data)) == p.Asset.Size
		digestMatches := verifyChecksum(data, p.Asset.SHA256) == nil
		if sizeMatches != (variant != "second-size" || p.Name != "beta") || digestMatches != (variant != "second-digest" || p.Name != "beta") {
			t.Fatalf("%s: size match %t, digest match %t", p.Name, sizeMatches, digestMatches)
		}
	}
	// The two fault rows check the inputs only. Complete ordering
	// assertions require the future production materializer.
	if variant != "exact" {
		return
	}
	for _, p := range selected {
		root := t.TempDir()
		dir := filepath.Join(root, p.InstalledName)
		if err := extractTarGz(delivered[p.Name], dir); err != nil {
			t.Fatal(err)
		}
		checkPayload414(t, dir, p, payloads[p.Name].files)
		locked := config.WfctlLockPluginEntry{Version: p.Version, Source: p.Source}
		asset := config.WfctlLockPlatform{URL: p.Asset.URL, SHA256: p.Asset.SHA256}
		if err := writeLockfileInstallMetadata(root, p.Name, locked, plan.Policy().Platform, asset); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, lockfileInstallMetadataName)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("expected regular receipt: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var meta lockfileInstallMetadata
		if err := json.Unmarshal(data, &meta); err != nil {
			t.Fatal(err)
		}
		if meta != (lockfileInstallMetadata{Version: p.Version, Source: p.Source, Platform: platform, URL: p.Asset.URL, SHA256: p.Asset.SHA256}) {
			t.Fatal("generated receipt mismatch")
		}
	}
	if !maps.Equal(before, mixedLockTree(t, ".")) {
		t.Fatal("extractor control changed the prior tree")
	}
}

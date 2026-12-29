package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/GoCodeAlone/workflow/config"
)

type admission414 struct {
	manifest config.WfctlManifest
	lock     config.WfctlLockfile
	input    config.WfctlLockAdmission
}

func newAdmission414(t *testing.T) admission414 {
	t.Helper()
	v := loadRetained414(t)
	var a admission414
	if err := yaml.Unmarshal([]byte(v.Manifest), &a.manifest); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(v.Lock), &a.lock); err != nil {
		t.Fatal(err)
	}
	// Only the test harness supplies a trusted pin. It never comes from a project file.
	data, err := os.ReadFile("testdata/lock414/strict_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Policy config.WfctlLockPolicy `json:"harness_policy"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	a.input = config.WfctlLockAdmission{Platform: "linux-amd64", Policy: fixture.Policy, Receipt: []byte(v.Receipt)}
	return a
}

// Independently pin the synthetic variant to test semantics beyond the digest check.
func (a *admission414) repin(receipt string) {
	a.input.Receipt = []byte(receipt)
	a.input.Policy.AuthorizedReceiptSHA256 = sha256Hex(a.input.Receipt)
}

func (a *admission414) addBeta(t *testing.T, betaFirst bool) {
	t.Helper()
	p := a.manifest.Plugins[0]
	p.Name = "beta"
	p.Source = strings.ReplaceAll(p.Source, "alpha", "beta")
	a.manifest.Plugins = append(a.manifest.Plugins, p)
	l := a.lock.Plugins["alpha"]
	l.Source = p.Source
	target := l.Platforms[a.input.Platform]
	target.URL = strings.ReplaceAll(target.URL, "alpha", "beta")
	// This is a second selection for the pure preflight, never materialized.
	alphaDigest := target.SHA256
	target.SHA256 = sha256Hex([]byte("synthetic beta archive"))
	l.Platforms = map[string]config.WfctlLockPlatform{a.input.Platform: target}
	a.lock.Plugins["beta"] = l
	var r map[string]any
	if err := json.Unmarshal(a.input.Receipt, &r); err != nil {
		t.Fatal(err)
	}
	alpha := r["plugins"].([]any)[0]
	data, err := json.Marshal(alpha)
	if err != nil {
		t.Fatal(err)
	}
	var beta any
	record := strings.NewReplacer("alpha", "beta", alphaDigest, target.SHA256,
		`"101"`, `"102"`, `"91"`, `"92"`, `"17"`, `"18"`, `"319"`, `"22"`).Replace(string(data))
	if err := json.Unmarshal([]byte(record), &beta); err != nil {
		t.Fatal(err)
	}
	r["plugins"] = []any{alpha, beta}
	if betaFirst {
		r["plugins"] = []any{beta, alpha}
	}
	data, err = workflowCanonicalJSONV1(r)
	if err != nil {
		t.Fatal(err)
	}
	a.repin(string(data))
	// Establish the complete pair before varying the last platform. The
	// shared case setup recomputes both digests after the variation, too.
	if err := config.PopulateWfctlLockfileProvenance(&a.manifest, &a.lock); err != nil {
		t.Fatal(err)
	}
	plan, err := config.AdmitWfctlLock(a.manifest, a.lock, a.input)
	if err != nil || plan == nil {
		t.Fatalf("two-plugin baseline refused: %v", err)
	}
	got := plan.Selections()
	if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "beta" ||
		got[0].Asset.SHA256 != alphaDigest || got[1].Asset.SHA256 != target.SHA256 || alphaDigest == target.SHA256 {
		t.Fatal("expected two ordered selections with distinct synthetic archive digests")
	}
}

func TestStrictLockAdmission414(t *testing.T) {
	policy, receipt, input, selection := config.ErrWfctlLockPolicy, config.ErrWfctlLockReceipt, config.ErrWfctlLockInput, config.ErrWfctlLockSelection
	for _, tc := range []struct {
		id      string
		want    error
		rawOnly bool
	}{
		{"private-exact-remote", receipt, false}, {"private-scope-absent", policy, false},
		{"policy-root", policy, false}, {"issuer", receipt, false}, {"platform", policy, false}, {"target-absent", policy, false},
		{"unsupported-access", policy, false}, {"operation", policy, false}, {"unknown-revision", policy, false},
		{"receipt-absent", receipt, false}, {"receipt-pin", receipt, false}, {"receipt-version", receipt, false},
		{"receipt-unknown", receipt, false}, {"receipt-canonical", receipt, false}, {"receipt-duplicate", receipt, false},
		{"mutable", receipt, false}, {"missing-release-id", receipt, false}, {"role", receipt, false}, {"wrong-member", receipt, false},
		{"pin-version", selection, false}, {"pin-source", selection, false}, {"missing-platform", selection, false},
		{"asset-digest", selection, false}, {"manifest-duplicate-name", selection, false}, {"verification-intent", selection, false},
		{"last-entry", selection, false}, {"manifest-digest", input, false}, {"lock-digest", input, false},
		{"manifest-unknown", input, true}, {"lock-duplicate", input, true}, {"lock-trailing", input, true}, {"manifest-alias", input, true},
		{"cold-retained", nil, false}, {"public-mock", nil, false}, {"ordered-pair", nil, false},
		{"canonical-path", nil, false}, {"unsupported-platform", policy, false},
	} {
		entries := []string{"typed", "raw", "locked", "ci"}
		if tc.rawOnly {
			entries = entries[1:]
		}
		for _, entry := range entries {
			t.Run(tc.id+"/"+entry, func(t *testing.T) {
				a := newAdmission414(t)
				isolate414(t)
				write414(t, "installed/alpha/old", "keep")
				before := mixedLockTree(t, ".")
				r := string(a.input.Receipt)
				replace := func(old, new string) { a.repin(strings.Replace(r, old, new, 1)) }
				l := a.lock.Plugins["alpha"]
				switch tc.id {
				case "private-exact-remote":
					replace(`"public"`, `"private"`)
					a.input.Policy.Access = "public-mock"
				case "private-scope-absent":
					replace(`"public"`, `"private"`)
					a.input.Policy.Access = ""
				case "policy-root":
					a.input.Policy = config.WfctlLockPolicy{}
				case "issuer":
					a.input.Policy.PinnedIssuer = "different"
				case "platform":
					a.input.Platform = "linux-arm64"
				case "unsupported-platform":
					a.input.Platform = "unknown-arch"
					a.input.Policy.Platform = a.input.Platform
				case "target-absent":
					a.input.Platform = ""
				case "unsupported-access":
					a.input.Policy.Access = "private-remote"
				case "operation":
					a.input.Policy.Operation = "publish"
				case "unknown-revision":
					a.input.Policy.Revision = "unknown"
				case "receipt-absent":
					a.input.Receipt = nil
				case "receipt-pin":
					a.input.Policy.AuthorizedReceiptSHA256 = strings.Repeat("0", 64)
				case "receipt-version":
					replace("receipt.v1", "receipt.v2")
				case "receipt-unknown":
					replace(`"consumer"`, `"additional":"value","consumer"`)
				case "receipt-canonical":
					a.repin(r + "\n")
				case "receipt-duplicate":
					replace(`"consumer"`, `"consumer":"fixture","consumer"`)
				case "mutable":
					replace(`"immutable":true`, `"immutable":false`)
				case "missing-release-id":
					replace(`"release_id":"91",`, "")
				case "role":
					replace(`"role":"plugin"`, `"role":"tool"`)
				case "wrong-member":
					replace("amd64/alpha", "amd64/beta")
				case "pin-version":
					l.Version = "1.0.1"
				case "pin-source":
					l.Source = "https://registry.invalid/beta"
				case "missing-platform":
					l.Platforms = nil
				case "asset-digest":
					p := l.Platforms[a.input.Platform]
					p.SHA256 = strings.Repeat("1", 64)
					l.Platforms[a.input.Platform] = p
				case "manifest-duplicate-name":
					a.manifest.Plugins = append(a.manifest.Plugins, a.manifest.Plugins[0])
				case "verification-intent":
					a.manifest.Plugins[0].Verify = &config.WfctlPluginVerify{Identity: "fixture"}
				case "last-entry", "ordered-pair":
					a.addBeta(t, tc.id == "ordered-pair")
					if tc.id == "last-entry" {
						// The receipt selects linux-amd64 for the whole set. Only
						// beta lacks that target, with a real alternative row.
						beta := a.lock.Plugins["beta"]
						arm := beta.Platforms[a.input.Platform]
						arm.URL = strings.Replace(arm.URL, a.input.Platform, "linux-arm64", 1)
						arm.SHA256 = sha256Hex([]byte("synthetic arm64 beta archive"))
						beta.Platforms = map[string]config.WfctlLockPlatform{"linux-arm64": arm}
						a.lock.Plugins["beta"] = beta
					}
				case "public-mock":
					a.input.Policy.Access = "public-mock"
				case "canonical-path":
					// workflowCanonicalJSONV1 preserves a literal ampersand in a path.
					p := l.Platforms[a.input.Platform]
					p.URL = strings.Replace(p.URL, "/v1.0.0/", "/a&b/v1.0.0/", 1)
					l.Platforms[a.input.Platform] = p
					var record any
					if err := json.Unmarshal([]byte(strings.Replace(r, "/v1.0.0/", "/a&b/v1.0.0/", 1)), &record); err != nil {
						t.Fatal(err)
					}
					canonical, err := workflowCanonicalJSONV1(record)
					if err != nil {
						t.Fatal(err)
					}
					a.repin(string(canonical))
				}
				a.lock.Plugins["alpha"] = l
				if err := config.PopulateWfctlLockfileProvenance(&a.manifest, &a.lock); err != nil {
					t.Fatal(err)
				}
				if tc.id == "manifest-digest" {
					a.lock.SourceManifestSHA256 = ""
				}
				if tc.id == "lock-digest" {
					a.lock.LockfileSHA256 = ""
				}
				m, err := yaml.Marshal(a.manifest)
				if err != nil {
					t.Fatal(err)
				}
				lock, err := yaml.Marshal(a.lock)
				if err != nil {
					t.Fatal(err)
				}
				switch tc.id {
				case "manifest-unknown":
					m = append(m, []byte("extra: field\n")...)
				case "lock-duplicate":
					lock = append(lock, []byte("version: 1\n")...)
				case "lock-trailing":
					lock = append(lock, []byte("---\nversion: 1\n")...)
				case "manifest-alias":
					m = bytes.Replace(m, []byte("name: alpha"), []byte("name: &label alpha"), 1)
					m = bytes.Replace(m, []byte("version: 1.0.0"), []byte("version: *label"), 1)
				}
				var plan *config.WfctlLockPlan
				switch entry {
				case "typed":
					plan, err = config.AdmitWfctlLock(a.manifest, a.lock, a.input)
				case "raw":
					plan, err = config.AdmitWfctlLockBytes(m, lock, a.input)
				case "locked", "ci":
					pre := pluginLockPreflight{manifest: m, lock: lock, admission: a.input}
					if entry == "locked" {
						err = runPluginInstallMode([]string{"--locked"}, nil, &pre)
					} else {
						err = runPluginCIMode(nil, &pre)
					}
					plan = pre.plan
				}
				if !maps.Equal(before, mixedLockTree(t, ".")) {
					t.Fatal("preflight wrote to the fixture")
				}
				if !errors.Is(err, tc.want) || (plan == nil) != (tc.want != nil) {
					t.Fatalf("plan=%t error=%v, want %v", plan != nil, err, tc.want)
				}
				if plan == nil {
					return
				}
				got := plan.Selections()
				if len(got) != len(a.manifest.Plugins) || got[0].Name != "alpha" || len(got) > 1 && got[1].Name != "beta" || plan.Policy() != a.input.Policy {
					t.Fatal("unexpected selection or policy")
				}
				for _, p := range got {
					var approved struct{ Plugins []config.WfctlLockSelection }
					if err := json.Unmarshal(a.input.Receipt, &approved); err != nil || !slices.Contains(approved.Plugins, p) ||
						p.Role != "plugin" || p.Source != a.lock.Plugins[p.Name].Source ||
						p.Asset.SHA256 != a.lock.Plugins[p.Name].Platforms[a.input.Platform].SHA256 ||
						p.Asset.URL != a.lock.Plugins[p.Name].Platforms[a.input.Platform].URL {
						t.Fatalf("selection does not match the approved role, source and asset: %v", err)
					}
				}
				digests := plan.Digests()
				if digests.Manifest != a.lock.SourceManifestSHA256 || digests.Lock != a.lock.LockfileSHA256 {
					t.Fatal("canonical digest disagreement")
				}
				if entry != "typed" && (digests.RawManifest != sha256Hex(m) || digests.RawLock != sha256Hex(lock)) {
					t.Fatal("snapshot disagreement")
				}
				if entry == "typed" && (digests.RawManifest != "" || digests.RawLock != "") {
					t.Fatal("typed admission claimed original bytes")
				}
				expected := slices.Clone(got)
				got[0].Name = "changed"
				clear(a.lock.Plugins)
				clear(a.input.Receipt)
				clear(m)
				clear(lock)
				if !slices.Equal(expected, plan.Selections()) {
					t.Fatal("selection changed after caller mutation")
				}
			})
		}
	}
}

func TestStrictLockModes414(t *testing.T) {
	a := newAdmission414(t)
	v := loadRetained414(t)
	isolate414(t)
	pre := pluginLockPreflight{manifest: []byte(v.Manifest), lock: []byte(v.Lock), admission: a.input}
	if plan, err := config.AdmitWfctlLockBytes(pre.manifest, pre.lock, a.input); err != nil || plan == nil {
		t.Fatalf("raw JSON fixture refused: %v", err)
	}
	for _, arg := range []string{"--force", "--skip-checksum", "--global", "--url=unused", "--registry=unused", "alpha", "--help"} {
		if err := runPluginInstallMode([]string{"--locked"}, nil, &pre); err != nil || pre.plan == nil {
			t.Fatalf("locked fixture refused: %v", err)
		}
		if err := runPluginInstallMode([]string{"--locked", arg}, nil, &pre); err == nil || pre.plan != nil {
			t.Fatalf("install accepted %q", arg)
		}
		if err := runPluginCIMode(nil, &pre); err != nil || pre.plan == nil {
			t.Fatalf("ci fixture refused: %v", err)
		}
		if err := runPluginCIMode([]string{arg}, &pre); err == nil || pre.plan != nil {
			t.Fatalf("ci accepted %q", arg)
		}
	}
	if err := runPluginInstallMode(nil, nil, &pre); err == nil || pre.plan != nil {
		t.Fatal("accepted unlocked mode")
	}
}

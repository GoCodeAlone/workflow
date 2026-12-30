package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/iac/wfctlhelpers"
	"github.com/GoCodeAlone/workflow/interfaces"
)

// Single import probes the driver's ID format after the provider read.
type reimportProvider struct {
	*stubImportAllProvider
	driver readDriver
}

func (p *reimportProvider) ResourceDriver(string) (interfaces.ResourceDriver, error) {
	return &p.driver, nil
}

// Both commands resolve the real filesystem backend. Only provider discovery
// is replaced, so run the cases serially and restore it after every case.
func TestInfraReimportLifecycle(t *testing.T) {
	const (
		zone     = "example.com"
		other    = "other.test"
		kind     = "infra.dns"
		opaqueID = "opaque-zone-id"
	)
	infra := commands["infra"]
	if infra == nil {
		t.Fatal("infra command not registered")
	}
	for _, tc := range []struct {
		name, priorID                  string
		bulk, conflict, opaque, dryRun bool
	}{
		{name: "single_absent", priorID: zone},
		{name: "single_conflict", priorID: zone, conflict: true},
		{name: "single_mismatch", priorID: "previous.test"},
		{name: "bulk_absent", bulk: true, priorID: zone},
		{name: "bulk_conflict", bulk: true, priorID: zone, conflict: true},
		{name: "bulk_mismatch", bulk: true, priorID: "previous.test"},
		{name: "single_fresh_legacy"},
		{name: "bulk_fresh_legacy", bulk: true},
		{name: "bulk_fresh_opaque_id", bulk: true, opaque: true},
		{name: "bulk_dry_run", bulk: true, priorID: zone, dryRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := writeImportConfig(t, t.TempDir())
			name, ref := "site-dns", "do-provider"
			if tc.bulk {
				name, ref = "infra.dns/example-com", ""
			}
			path := filepath.Join(dir, wfctlhelpers.SanitizeStateID(name)+".json")
			snapshot := func() ([]byte, os.FileInfo) {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				return data, info
			}

			var prior *interfaces.ResourceLifecycle
			var before []byte
			var original os.FileInfo
			pending := tc.priorID != ""
			mismatch := pending && tc.priorID != zone
			if pending {
				prior = &interfaces.ResourceLifecycle{
					Generation: "local-generation", Phase: interfaces.ResourcePhaseCloudDeletedSecretCleanupPending,
					Secrets: []interfaces.RoutedSecretReference{
						{Key: "first", Store: "primary", Provider: "file", Scope: "directory", Subject: "fixture-a", VerifiedAbsent: true},
						{Key: "second", Store: "secondary", Provider: "file", Scope: "directory", Subject: "fixture-b"},
					},
				}
				store, err := wfctlhelpers.ResolveStateStore(cfg, "", "")
				if err != nil {
					t.Fatal(err)
				}
				err = store.SaveResource(t.Context(), interfaces.ResourceState{
					ID: name, Name: name, Type: kind, Provider: "fake-cloud", ProviderRef: ref, ProviderID: tc.priorID,
					Lifecycle: prior, Outputs: map[string]any{"source": "prior"},
				})
				if closeErr := store.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				if err != nil {
					t.Fatal(err)
				}
				rows := reimportRows(t, cfg, 1)
				checkReimportRow(t, rows[name], name, ref, tc.priorID, "prior", prior)
				before, original = snapshot()
			}

			// A refusal for the first zone must not prevent the next import
			// or attach the first zone's cleanup journal to it.
			calls := []importCall{{CloudID: zone, ResourceType: kind}}
			if tc.bulk && pending {
				calls = append(calls, importCall{CloudID: other, ResourceType: kind})
			}
			stub := &stubImportAllProvider{
				enumerateAll: func(context.Context, string) ([]*interfaces.ResourceOutput, error) {
					var out []*interfaces.ResourceOutput
					for _, c := range calls {
						out = append(out, &interfaces.ResourceOutput{ProviderID: c.CloudID, Type: kind, Outputs: map[string]any{"zone": c.CloudID}})
					}
					return out, nil
				},
				importFn: func(_ context.Context, id, typ string) (*interfaces.ResourceState, error) {
					state := &interfaces.ResourceState{
						ID: id, Name: id, Type: typ, ProviderID: id,
						Outputs: map[string]any{"source": "live:" + id},
					}
					if tc.opaque {
						// Fresh portfolio imports use the enumerated ID (#929).
						state.ID, state.Name, state.ProviderID = opaqueID, opaqueID, opaqueID
						state.AppliedConfig = map[string]any{"domain": id, "zone_id": opaqueID}
						state.Outputs["domain"] = id
						state.Outputs["zone_id"] = opaqueID
					}
					if tc.conflict && id == zone {
						peer := *prior
						peer.Generation = "peer-generation"
						peer.Secrets = slices.Clone(prior.Secrets)
						state.Lifecycle = &peer
					}
					return state, nil
				},
			}
			provider := &reimportProvider{stub, readDriver{format: interfaces.IDFormatDomainName}}
			orig := resolveIaCProvider
			resolveIaCProvider = func(_ context.Context, typ string, _ map[string]any) (interfaces.IaCProvider, io.Closer, error) {
				if typ != "fake-cloud" {
					t.Errorf("unexpected provider %q", typ)
				}
				return provider, nil, nil
			}
			t.Cleanup(func() { resolveIaCProvider = orig })

			out, err := captureInfraImportStdout(t, func() error {
				if !tc.bulk {
					return infra([]string{"import", "--config", cfg, "--name", name, "--id", zone})
				}
				args := []string{"import-all", "--config", cfg, "--provider", "do-provider", "--type", kind}
				if tc.dryRun {
					args = append(args, "--dry-run")
				}
				return infra(args)
			})
			var enumerations []string
			if tc.bulk {
				enumerations = []string{kind}
				successes := len(calls)
				if err != nil || mismatch {
					successes-- // Only the pending zone may be refused.
				}
				summary := fmt.Sprintf("imported %d infra.dns zones via provider %q\n", successes, "do-provider")
				if tc.dryRun {
					summary = "dry-run: 2 infra.dns zones would be imported via provider \"do-provider\"\n"
				}
				if !strings.HasSuffix(out, summary) || strings.Count(out, "via provider") != 1 {
					t.Errorf("stdout = %q, want one summary %q", out, summary)
				}
			} else if strings.Contains(out, `Imported "site-dns"`) != (err == nil && !mismatch) {
				t.Errorf("single import result disagrees with stdout %q", out)
			}
			if !slices.Equal(stub.enumerateCalls, enumerations) || !slices.Equal(stub.importCalls, calls) {
				t.Errorf("unexpected enumeration/import calls: %v / %v", stub.enumerateCalls, stub.importCalls)
			}
			if len(provider.driver.reads) != 0 || len(provider.driver.deletes) != 0 {
				t.Error("unexpected driver read or delete during provider import")
			}
			if mismatch && err == nil {
				t.Error("accepted an import for a different provider ID under the same resource name")
			}
			if err != nil {
				msg := strings.ToLower(err.Error())
				guard := strings.Contains(msg, "lifecycle") || strings.Contains(msg, "generation") || strings.Contains(msg, "cleanup")
				if mismatch {
					// "import provider id" alone also occurs in unrelated provider errors.
					id := strings.Contains(msg, "provider id") || strings.Contains(msg, "providerid") || strings.Contains(msg, "provider_id")
					changed := strings.Contains(msg, "mismatch") || strings.Contains(msg, "different") || strings.Contains(msg, "changed") || strings.Contains(msg, "conflict")
					guard = guard || strings.Contains(msg, "identity") || (id && changed)
				}
				target := strings.Contains(msg, zone) || strings.Contains(msg, name)
				if !pending || tc.dryRun || !guard || !target {
					t.Errorf("unexpected import error: %v", err)
				}
			}

			wantID, source := zone, "live:"+zone
			if pending && (tc.dryRun || mismatch || err != nil) {
				// The backend replaces files atomically. Even rewriting the
				// same bytes would violate the no-write path.
				after, current := snapshot()
				if !os.SameFile(original, current) || !bytes.Equal(before, after) {
					t.Error("import wrote a pending record that must remain untouched")
				}
				wantID, source = tc.priorID, "prior"
			}
			count := len(calls)
			if tc.dryRun {
				count = 1
			}
			rows := reimportRows(t, cfg, count)
			if count == 2 {
				checkReimportRow(t, rows["infra.dns/other-test"], "infra.dns/other-test", "", other, "live:"+other, nil)
			}
			checkReimportRow(t, rows[name], name, ref, wantID, source, prior)
			if tc.opaque && (rows[name].Outputs["zone_id"] != opaqueID || rows[name].AppliedConfig["zone_id"] != opaqueID) {
				t.Error("fresh bulk import lost the opaque zone ID in outputs or applied config")
			}
		})
	}
}

func reimportRows(t *testing.T, cfg string, count int) map[string]interfaces.ResourceState {
	t.Helper()
	store, err := wfctlhelpers.ResolveStateStore(cfg, "", "")
	if err != nil {
		t.Fatal(err)
	}
	states, err := store.ListResources(t.Context())
	if closeErr := store.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || len(states) != count {
		t.Fatalf("reopened %d records, want %d: %v", len(states), count, err)
	}
	rows := make(map[string]interfaces.ResourceState, count)
	for _, state := range states {
		rows[state.ID] = state
	}
	return rows
}

func checkReimportRow(t *testing.T, state interfaces.ResourceState, name, ref, id, source string, lifecycle *interfaces.ResourceLifecycle) {
	t.Helper()
	if state.ID != name || state.Name != name || state.Type != "infra.dns" || state.Provider != "fake-cloud" || state.ProviderRef != ref || state.ProviderID != id {
		t.Fatalf("wrong reopened identity for %q", name)
	}
	if state.Outputs["source"] != source {
		t.Fatalf("%q: expected persisted source %q", name, source)
	}
	if !reflect.DeepEqual(state.Lifecycle, lifecycle) {
		t.Fatalf("%q: reopened cleanup journal changed", name)
	}
}

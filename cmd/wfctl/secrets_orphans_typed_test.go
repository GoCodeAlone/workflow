package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
)

const orphanFixtureType = "infra.fixture_credential"

type orphanFixtureRequired struct {
	fixtureRequiredServer
	operations []string
	duplicate  bool
	otherType  bool
	fail       bool
}

func (s *orphanFixtureRequired) Capabilities(_ context.Context, _ *pb.CapabilitiesRequest) (*pb.CapabilitiesResponse, error) {
	if s.fail {
		return nil, errors.New("synthetic capabilities unavailable")
	}
	resourceType := orphanFixtureType
	if s.otherType {
		resourceType = "infra.other"
	}
	capability := &pb.IaCCapabilityDeclaration{ResourceType: resourceType, Operations: s.operations}
	caps := []*pb.IaCCapabilityDeclaration{capability}
	if s.duplicate {
		caps = append(caps, capability)
	}
	return &pb.CapabilitiesResponse{Capabilities: caps, ComputePlanVersion: "v2"}, nil
}

type orphanFixtureDriver struct {
	pb.UnimplementedResourceDriverServer
	mu                   sync.Mutex
	read, deleted        []*pb.ResourceRef
	readType, deleteType string
	live                 *pb.ResourceOutput
	readFail, deleteFail bool
}

func (d *orphanFixtureDriver) Read(_ context.Context, r *pb.ResourceReadRequest) (*pb.ResourceReadResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.read = append(d.read, r.GetRef())
	d.readType = r.GetResourceType()
	if d.readFail {
		return nil, errors.New("synthetic read unavailable")
	}
	return &pb.ResourceReadResponse{Output: d.live}, nil
}

func (d *orphanFixtureDriver) Delete(_ context.Context, r *pb.ResourceDeleteRequest) (*pb.ResourceDeleteResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deleted = append(d.deleted, r.GetRef())
	d.deleteType = r.GetResourceType()
	if d.deleteFail {
		return nil, errors.New("synthetic ambiguous delete")
	}
	return &pb.ResourceDeleteResponse{}, nil
}

func TestSecretsOrphansUsesConfiguredTypedInventory(t *testing.T) {
	for _, mode := range []string{
		"list", "empty", "delete_exact", "delete_name_only", "id_without_delete",
		"missing_provider", "duplicate_provider", "wrong_module_type", "provider_load_failure",
		"capability_missing", "capability_other_type", "capability_duplicate", "capability_failure",
		"enumerator_absent", "enumeration_failure", "duplicate_id", "invalid_row",
		"id_not_listed", "id_other_name", "read_wrong_id", "read_wrong_name", "read_wrong_type",
		"read_failure", "delete_failure", "legacy_source_refuses",
	} {
		t.Run(mode, func(t *testing.T) {
			row := func(id, name string) *pb.ResourceOutput {
				return &pb.ResourceOutput{Name: name, Type: orphanFixtureType, ProviderId: id, OutputsJson: []byte(`{"private":"must-not-print"}`)}
			}
			required := &orphanFixtureRequired{fixtureRequiredServer: fixtureRequiredServer{name: "fixture", version: "0.0.0"}, operations: []string{"read", "delete", "enumerate_all_complete"}}
			enum := &recordingEnumeratorServer{allOutputs: []*pb.ResourceOutput{row("exact-a", "duplicate"), row("exact-b", "duplicate"), row("other-c", "other")}}
			driver := &orphanFixtureDriver{live: row("exact-a", "duplicate")}
			cfgText := "modules:\n  - name: selected\n    type: iac.provider\n    config:\n      provider: fixture\n      owner_marker: explicit-test-owner\n  - name: unrelated\n    type: iac.provider\n    config:\n      provider: never-load\n"
			cfg := filepath.Join(t.TempDir(), "infra.yaml")
			deleteMode := false
			selected := "selected"
			targetID := ""
			wantOK := false
			wantLoads, wantRead, wantDelete := 1, 0, 0
			var enumService pb.IaCProviderEnumeratorServer = enum
			switch mode {
			case "list":
				wantOK = true
			case "empty":
				enum.allOutputs = nil
				wantOK = true
			case "delete_exact":
				deleteMode = true
				targetID = "exact-a"
				wantOK = true
				wantRead, wantDelete = 1, 1
			case "delete_name_only":
				deleteMode = true
				wantLoads = 0
			case "id_without_delete":
				targetID = "exact-a"
				wantLoads = 0
			case "missing_provider":
				selected = "absent"
				wantLoads = 0
			case "duplicate_provider":
				cfgText += "  - name: selected\n    type: iac.provider\n    config:\n      provider: never-load\n"
				wantLoads = 0
			case "wrong_module_type":
				cfgText = "modules:\n  - name: selected\n    type: http.server\n    config:\n      provider: fixture\n"
				wantLoads = 0
			case "provider_load_failure":
			case "capability_missing":
				required.operations = []string{"read", "delete"}
			case "capability_other_type":
				required.otherType = true
			case "capability_duplicate":
				required.duplicate = true
			case "capability_failure":
				required.fail = true
			case "enumerator_absent":
				enumService = nil
			case "enumeration_failure":
				enum.enumerateAllErr = errors.New("synthetic incomplete list")
			case "duplicate_id":
				enum.allOutputs = append(enum.allOutputs, row("exact-a", "other"))
			case "invalid_row":
				enum.allOutputs = append(enum.allOutputs, row("", "other"))
			case "id_not_listed":
				deleteMode = true
				targetID = "absent"
			case "id_other_name":
				deleteMode = true
				targetID = "other-c"
			case "read_wrong_id":
				deleteMode = true
				targetID = "exact-a"
				driver.live.ProviderId = "exact-b"
				wantRead = 1
			case "read_wrong_name":
				deleteMode = true
				targetID = "exact-a"
				driver.live.Name = "other"
				wantRead = 1
			case "read_wrong_type":
				deleteMode = true
				targetID = "exact-a"
				driver.live.Type = "infra.other"
				wantRead = 1
			case "read_failure":
				deleteMode = true
				targetID = "exact-a"
				driver.readFail = true
				wantRead = 1
			case "delete_failure":
				deleteMode = true
				targetID = "exact-a"
				driver.deleteFail = true
				wantRead, wantDelete = 1, 1
			case "legacy_source_refuses":
				wantLoads = 0
			}
			if err := os.WriteFile(cfg, []byte(cfgText), 0600); err != nil {
				t.Fatal(err)
			}
			adapter := fixtureTypedAdapter{Required: required, Enumerator: enumService, ResourceDriver: driver}.build(t)
			original := resolveIaCProvider
			t.Cleanup(func() { resolveIaCProvider = original })
			loads, closes := 0, 0
			resolveIaCProvider = func(_ context.Context, typ string, config map[string]any) (interfaces.IaCProvider, io.Closer, error) {
				loads++
				if typ != "fixture" || config["owner_marker"] != "explicit-test-owner" {
					t.Fatal("wrong configured provider resolved")
				}
				if mode == "provider_load_failure" {
					return nil, nil, errors.New("synthetic plugin load failed")
				}
				return adapter, closerFunc(func() error { closes++; return nil }), nil
			}
			args := []string{"list-orphans", "--config", cfg, "--provider", selected, "--type", orphanFixtureType, "--name", "duplicate"}
			if deleteMode {
				args = append(args, "--delete")
			}
			if targetID != "" {
				args = append(args, "--id", targetID)
			}
			if mode == "legacy_source_refuses" {
				args = append(args, "--source", "legacy.fixture")
			}
			var output bytes.Buffer
			previousOutput := orphansStdout
			orphansStdout = &output
			t.Cleanup(func() { orphansStdout = previousOutput })
			err := runSecrets(args)
			if strings.Contains(output.String(), "must-not-print") {
				t.Fatal("provider output leaked")
			}
			if !wantOK && output.Len() != 0 {
				t.Error("refused command emitted partial success")
			}
			if mode == "list" && (!strings.Contains(output.String(), `id="exact-a"`) || !strings.Contains(output.String(), `id="exact-b"`) || strings.Contains(output.String(), "other-c")) {
				t.Error("list did not filter exact name")
			}
			if mode == "delete_exact" && !strings.Contains(output.String(), "absence not independently verified") {
				t.Error("delete accepted incorrectly described as verified absence")
			}
			if (err == nil) != wantOK {
				t.Errorf("command success=%t want=%t", err == nil, wantOK)
			}
			wantCloses := wantLoads
			if mode == "provider_load_failure" {
				wantCloses = 0
			}
			if loads != wantLoads || closes != wantCloses {
				t.Errorf("provider load/close=%d/%d want %d/%d", loads, closes, wantLoads, wantCloses)
			}
			driver.mu.Lock()
			defer driver.mu.Unlock()
			if len(driver.read) != wantRead || len(driver.deleted) != wantDelete {
				t.Fatalf("read/delete counts=%d/%d want=%d/%d", len(driver.read), len(driver.deleted), wantRead, wantDelete)
			}
			exact := func(ref *pb.ResourceRef, typ string) bool {
				return ref.GetProviderId() == "exact-a" && ref.GetName() == "duplicate" && ref.GetType() == orphanFixtureType && typ == orphanFixtureType
			}
			if wantRead == 1 && !exact(driver.read[0], driver.readType) {
				t.Error("fresh Read did not use exact selected identity")
			}
			if wantDelete == 1 && !exact(driver.deleted[0], driver.deleteType) {
				t.Error("Delete did not use exact selected identity")
			}
			enum.mu.Lock()
			defer enum.mu.Unlock()
			if enum.enumerateAllType != "" && enum.enumerateAllType != orphanFixtureType {
				t.Error("wrong typed inventory selected")
			}
			if wantOK && enum.enumerateAllType != orphanFixtureType {
				t.Error("successful command never requested typed inventory")
			}
		})
	}
}

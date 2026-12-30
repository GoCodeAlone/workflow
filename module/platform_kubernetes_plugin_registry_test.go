package module

import (
	"strings"
	"testing"

	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
)

// TestKubernetesBackendClientRegistry exercises the engine-side registry that
// maps a plugin-served platform.kubernetes cluster type to a ResourceDriver
// gRPC client. Mirrors TestIaCStateBackendRegistry.
func TestKubernetesBackendClientRegistry(t *testing.T) {
	reg := NewPluginBackendRegistry()
	register := func(name string, client pb.ResourceDriverClient) error {
		return reg.RegisterBatch("fixture", nil, map[string]pb.ResourceDriverClient{name: client}, false)
	}
	if _, ok := reg.resolveKube("gke"); ok {
		t.Fatal("empty registry should not resolve gke")
	}
	fake := &fakeResourceDriverClient{}
	if err := register("gke", fake); err != nil {
		t.Fatalf("register: %v", err)
	}
	got, ok := reg.resolveKube("gke")
	if !ok || got != fake {
		t.Fatalf("resolve gke: ok=%v got=%v", ok, got)
	}
	// Reserved in-core cluster types cannot be claimed by a plugin.
	for _, reserved := range []string{"kind", "k3s", "eks", "aks"} {
		if err := register(reserved, fake); err == nil {
			t.Fatalf("register(%q) must fail — reserved in-core cluster type", reserved)
		}
	}
	// Empty / whitespace-only names are rejected.
	for _, bad := range []string{"", "   "} {
		if err := register(bad, fake); err == nil {
			t.Fatalf("register(%q) must fail — empty name", bad)
		}
	}
	// A nil client is rejected.
	if err := register("nilclient_type", nil); err == nil {
		t.Fatal("register with nil client must fail")
	}
	// A name surrounded by whitespace is trimmed and registers under the
	// trimmed key.
	if err := register("  spaced_type  ", fake); err != nil {
		t.Fatalf("register trimmed name: %v", err)
	}
	if _, ok := reg.resolveKube("spaced_type"); !ok {
		t.Fatal("trimmed name must resolve under its trimmed key")
	}
}

// The legacy signature remains callable, but unscoped registration refuses.
func TestRegisterKubernetesBackendClient(t *testing.T) {
	const backend = "gke_wrapper_test"
	fake := &fakeResourceDriverClient{}
	if err := RegisterKubernetesBackendClient(backend, fake); err == nil {
		t.Fatal("unscoped registration must refuse")
	}
	app := scopedBackendTestApp(t, nil, map[string]pb.ResourceDriverClient{backend: fake})
	if got, ok := pluginBackendsForApp(app).resolveKube(backend); !ok || got != fake {
		t.Fatalf("scoped resolve(%q): ok=%v got=%v", backend, ok, got)
	}
	if err := RegisterKubernetesBackendClient("kind", fake); err == nil {
		t.Fatal("unscoped reserved name must refuse")
	}
}

// TestPlatformKubernetes_GKEDispatchToPluginClient exercises the actual module
// resolution path using an explicitly bound owning application's registry.
func TestPlatformKubernetes_GKEDispatchToPluginClient(t *testing.T) {
	const clusterType = "gke"
	fake := &fakeResourceDriverClient{}
	app := scopedBackendTestApp(t, nil, map[string]pb.ResourceDriverClient{clusterType: fake})
	m := NewPlatformKubernetes("gke-cluster", map[string]any{"type": "gke"})
	if err := m.Init(app); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if _, ok := m.backend.(*grpcKubernetesBackend); !ok {
		t.Fatalf("m.backend is %T, want *grpcKubernetesBackend", m.backend)
	}
}

// Another application's plugin registration cannot satisfy this missing app.
func TestPlatformKubernetes_GKEWithoutPluginErrors(t *testing.T) {
	const clusterType = "gke"
	scopedBackendTestApp(t, nil, map[string]pb.ResourceDriverClient{clusterType: &fakeResourceDriverClient{}})
	m := NewPlatformKubernetes("gke-cluster", map[string]any{"type": clusterType})
	err := m.Init(NewMockApplication())
	if err == nil {
		t.Fatal("Init must fail when this application's plugin client is absent")
	}
	if !strings.Contains(err.Error(), "workflow-plugin-gcp") {
		t.Fatalf("error must point the operator to workflow-plugin-gcp, got: %v", err)
	}
}

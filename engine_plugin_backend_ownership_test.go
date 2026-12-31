package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/module"
	"github.com/GoCodeAlone/workflow/plugin"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"google.golang.org/grpc"
)

// These clients implement only the actual Configure/GetState and Read RPCs used
// by the module paths below. No cloud SDK, network or external service is used.
type backendScopeStateClient struct {
	pb.IaCStateBackendClient
	owner        string
	configured   []string
	backendNames []string
	reads        []string
}

func (c *backendScopeStateClient) Configure(_ context.Context, req *pb.ConfigureRequest, _ ...grpc.CallOption) (*pb.ConfigureResponse, error) {
	var cfg map[string]any
	if err := json.Unmarshal(req.GetConfigJson(), &cfg); err != nil {
		return nil, err
	}
	scope, _ := cfg["scopeCanary"].(string)
	c.configured = append(c.configured, scope)
	c.backendNames = append(c.backendNames, req.GetBackendName())
	return &pb.ConfigureResponse{}, nil
}

func (c *backendScopeStateClient) GetState(_ context.Context, req *pb.GetStateRequest, _ ...grpc.CallOption) (*pb.GetStateResponse, error) {
	c.reads = append(c.reads, req.GetResourceId())
	scope := ""
	if n := len(c.configured); n > 0 {
		scope = c.configured[n-1]
	}
	payload, err := json.Marshal(map[string]any{"clientOwner": c.owner, "configuredScope": scope})
	if err != nil {
		return nil, err
	}
	return &pb.GetStateResponse{Exists: true, State: &pb.IaCState{
		ResourceId: req.GetResourceId(), OutputsJson: payload,
	}}, nil
}

type backendScopeKubeClient struct {
	pb.ResourceDriverClient
	owner string
	reads []string
}

func (c *backendScopeKubeClient) Read(_ context.Context, req *pb.ResourceReadRequest, _ ...grpc.CallOption) (*pb.ResourceReadResponse, error) {
	c.reads = append(c.reads, req.GetRef().GetName())
	payload, err := json.Marshal(map[string]any{"status": "running", "endpoint": c.owner})
	if err != nil {
		return nil, err
	}
	return &pb.ResourceReadResponse{Output: &pb.ResourceOutput{OutputsJson: payload}}, nil
}

type backendScopePlugin struct {
	*minimalPlugin
	state            map[string]pb.IaCStateBackendClient
	kube             map[string]pb.ResourceDriverClient
	kubeErr          error
	stateDiscoveries int
	kubeDiscoveries  int
}

func (p *backendScopePlugin) IaCStateBackendClients() (map[string]pb.IaCStateBackendClient, error) {
	p.stateDiscoveries++
	return p.state, nil
}

func (p *backendScopePlugin) KubernetesBackendClients() (map[string]pb.ResourceDriverClient, error) {
	p.kubeDiscoveries++
	return p.kube, p.kubeErr
}

func newBackendScopePlugin(name, backend string) (*backendScopePlugin, *backendScopeStateClient, *backendScopeKubeClient) {
	state := &backendScopeStateClient{owner: name}
	kube := &backendScopeKubeClient{owner: name}
	return &backendScopePlugin{
		minimalPlugin: newMinimalPlugin(name, "1.0.0"),
		state:         map[string]pb.IaCStateBackendClient{backend: state},
		kube:          map[string]pb.ResourceDriverClient{backend: kube},
	}, state, kube
}

func loadBackendScopePlugin(t *testing.T, e *StdEngine, p *backendScopePlugin) {
	t.Helper()
	if err := e.LoadPlugin(p); err != nil {
		t.Fatalf("load %s: %v", p.EngineManifest().Name, err)
	}
}

func initBackendScopeState(e *StdEngine, backend, moduleName, scope string) (module.IaCStateStore, error) {
	m := module.NewIaCModule(moduleName, map[string]any{"backend": backend, "scopeCanary": scope})
	if err := m.Init(e.app); err != nil {
		return nil, err
	}
	return e.app.SvcRegistry()[moduleName].(module.IaCStateStore), nil
}

func initBackendScopeKube(e *StdEngine, backend, moduleName, cluster string) (*module.PlatformKubernetes, error) {
	m := module.NewPlatformKubernetes(moduleName, map[string]any{"type": backend, "clusterName": cluster})
	if err := m.Init(e.app); err != nil {
		return nil, err
	}
	return m, nil
}

func checkBackendScope(t *testing.T, store module.IaCStateStore, kube *module.PlatformKubernetes, wantOwner, wantScope string) {
	t.Helper()
	state, err := store.GetState(context.Background(), "synthetic-state")
	if err != nil || state == nil {
		t.Errorf("state read: %v", err)
	} else if state.Outputs["clientOwner"] != wantOwner || state.Outputs["configuredScope"] != wantScope {
		t.Errorf("state client/config crossed application: got %v, want owner=%q scope=%q", state.Outputs, wantOwner, wantScope)
	}
	status, err := kube.Status()
	if err != nil {
		t.Errorf("cluster read: %v", err)
	} else if cluster, ok := status.(*module.KubernetesClusterState); !ok || cluster.Endpoint != wantOwner {
		t.Errorf("cluster client crossed application: got %v, want owner=%q", status, wantOwner)
	}
}

func initBackendScopePair(t *testing.T, e *StdEngine, backend, scope string) (module.IaCStateStore, *module.PlatformKubernetes) {
	t.Helper()
	store, err := initBackendScopeState(e, backend, "state-"+scope, scope)
	if err != nil {
		t.Fatalf("state init: %v", err)
	}
	kube, err := initBackendScopeKube(e, backend, "cluster-"+scope, "resource-"+scope)
	if err != nil {
		t.Fatalf("cluster init: %v", err)
	}
	return store, kube
}

func checkBackendScopeCalls(t *testing.T, state *backendScopeStateClient, kube *backendScopeKubeClient, backend, scope string) {
	t.Helper()
	if len(state.configured) != 1 || state.configured[0] != scope ||
		len(state.backendNames) != 1 || state.backendNames[0] != backend ||
		len(state.reads) != 1 || state.reads[0] != "synthetic-state" ||
		len(kube.reads) != 1 || kube.reads[0] != "resource-"+scope {
		t.Errorf("wrong client call census: state config=%v backends=%v reads=%v; cluster reads=%v",
			state.configured, state.backendNames, state.reads, kube.reads)
	}
}

func checkBackendScopeNoCalls(t *testing.T, state *backendScopeStateClient, kube *backendScopeKubeClient) {
	t.Helper()
	if len(state.configured)+len(state.backendNames)+len(state.reads)+len(kube.reads) != 0 {
		t.Errorf("unowned backend was contacted: config=%v backends=%v state=%v cluster=%v",
			state.configured, state.backendNames, state.reads, kube.reads)
	}
}

func checkBackendScopeAbsent(t *testing.T, e *StdEngine, backend string) {
	t.Helper()
	if _, err := initBackendScopeState(e, backend, "unowned-state", "unowned"); err == nil {
		t.Error("unowned state backend resolved")
	}
	if _, err := initBackendScopeKube(e, backend, "unowned-cluster", "unowned"); err == nil {
		t.Error("unowned cluster backend resolved")
	}
}

// Actual engine registration plus module Init and fake typed RPC execution.
// Different applications may use the same backend key; only the owning
// application's loaded plugin can configure/read it.
func TestEnginePluginBackendApplicationOwnership(t *testing.T) {
	t.Run("same_name_distinct_apps", func(t *testing.T) {
		const backend = "ownership_same_name"
		a, b := newIsolatedEngine(t), newIsolatedEngine(t)
		pa, sa, ka := newBackendScopePlugin("owner-a", backend)
		pb, sb, kb := newBackendScopePlugin("owner-b", backend)
		loadBackendScopePlugin(t, a, pa)
		loadBackendScopePlugin(t, b, pb)
		// Both clients are registered before either module starts. A real
		// shared-client Configure leak can therefore overwrite the first scope.
		as, ak := initBackendScopePair(t, a, backend, "a")
		bs, bk := initBackendScopePair(t, b, backend, "b")
		checkBackendScope(t, as, ak, "owner-a", "a")
		checkBackendScope(t, bs, bk, "owner-b", "b")
		checkBackendScopeCalls(t, sa, ka, backend, "a")
		checkBackendScopeCalls(t, sb, kb, backend, "b")
	})

	t.Run("missing_app_cannot_borrow", func(t *testing.T) {
		const backend = "ownership_missing_app"
		a, b := newIsolatedEngine(t), newIsolatedEngine(t)
		p, state, kube := newBackendScopePlugin("owner-only-a", backend)
		loadBackendScopePlugin(t, a, p)
		checkBackendScopeAbsent(t, b, backend)
		checkBackendScopeNoCalls(t, state, kube)
		as, ak := initBackendScopePair(t, a, backend, "a")
		checkBackendScope(t, as, ak, "owner-only-a", "a")
		checkBackendScopeCalls(t, state, kube, backend, "a")
	})

	t.Run("single_app_matched", func(t *testing.T) {
		const backend = "ownership_single_app"
		a := newIsolatedEngine(t)
		p, state, kube := newBackendScopePlugin("owner-single", backend)
		loadBackendScopePlugin(t, a, p)
		as, ak := initBackendScopePair(t, a, backend, "single")
		checkBackendScope(t, as, ak, "owner-single", "single")
		checkBackendScopeCalls(t, state, kube, backend, "single")
	})

	for _, tc := range []struct {
		name      string
		mutate    func(*backendScopePlugin, *backendScopeKubeClient)
		wantError string
	}{
		{"late_backend_discovery_refusal", func(p *backendScopePlugin, _ *backendScopeKubeClient) {
			p.kubeErr = errors.New("synthetic backend discovery refusal")
		}, "synthetic backend discovery refusal"},
		{"late_reserved_backend_refusal", func(p *backendScopePlugin, client *backendScopeKubeClient) {
			p.kube = map[string]pb.ResourceDriverClient{"kind": client}
		}, "reserved kubernetes backend"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Distinct test keys, never a real provider/backend identifier.
			backend := "ownership_" + tc.name
			a, b := newIsolatedEngine(t), newIsolatedEngine(t)
			inc, stateB, kubeB := newBackendScopePlugin("owner-b", backend)
			loadBackendScopePlugin(t, b, inc)
			rejected, stateA, kubeA := newBackendScopePlugin("rejected-a", backend)
			tc.mutate(rejected, kubeA)
			err := a.LoadPlugin(rejected)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("wrong refusal: %v", err)
			}
			if len(a.PluginLoader().LoadedPlugins()) != 0 || len(a.enginePlugins) != 0 {
				t.Error("rejected plugin left loader or engine contributions")
			}
			checkBackendScopeAbsent(t, a, backend)
			bs, bk := initBackendScopePair(t, b, backend, "b")
			checkBackendScope(t, bs, bk, "owner-b", "b")
			checkBackendScopeCalls(t, stateB, kubeB, backend, "b")
			checkBackendScopeNoCalls(t, stateA, kubeA)
		})
	}

	t.Run("same_app_duplicate_owner_refused", func(t *testing.T) {
		const backend = "ownership_duplicate"
		a := newIsolatedEngine(t)
		inc, state, kube := newBackendScopePlugin("owner-first", backend)
		loadBackendScopePlugin(t, a, inc)
		rejected, stateWrong, kubeWrong := newBackendScopePlugin("owner-second", backend)
		if err := a.LoadPlugin(rejected); err == nil {
			t.Error("same-application backend ownership collision accepted")
		}
		if len(a.PluginLoader().LoadedPlugins()) != 1 || len(a.enginePlugins) != 1 {
			t.Error("duplicate owner changed plugin inventory")
		}
		as, ak := initBackendScopePair(t, a, backend, "a")
		checkBackendScope(t, as, ak, "owner-first", "a")
		checkBackendScopeCalls(t, state, kube, backend, "a")
		checkBackendScopeNoCalls(t, stateWrong, kubeWrong)
	})

	t.Run("same_app_explicit_override_matched", func(t *testing.T) {
		const backend = "ownership_explicit_override"
		a := newIsolatedEngine(t)
		inc, stateOld, kubeOld := newBackendScopePlugin("owner-first", backend)
		loadBackendScopePlugin(t, a, inc)
		replacement, state, kube := newBackendScopePlugin("owner-second", backend)
		if err := a.LoadPluginWithOverride(replacement); err != nil {
			t.Fatalf("explicit authorized override refused: %v", err)
		}
		if len(a.PluginLoader().LoadedPlugins()) != 2 || len(a.enginePlugins) != 2 {
			t.Error("explicit override changed plugin inventory unexpectedly")
		}
		as, ak := initBackendScopePair(t, a, backend, "a")
		checkBackendScope(t, as, ak, "owner-second", "a")
		checkBackendScopeCalls(t, state, kube, backend, "a")
		checkBackendScopeNoCalls(t, stateOld, kubeOld)
	})

	t.Run("unscoped_legacy_registration_cannot_admit_app", func(t *testing.T) {
		const backend = "ownership_legacy_unscoped"
		_, state, kube := newBackendScopePlugin("legacy-unscoped", backend)
		// Preserve exported signatures for source migration, but unscoped
		// calls must fail explicitly rather than imply successful authority.
		if err := module.RegisterIaCStateBackend(backend, state); err == nil { //nolint:staticcheck // Exercise deprecated migration API to verify unscoped registration is refused.
			t.Error("unscoped legacy state registration accepted")
		}
		if err := module.RegisterKubernetesBackendClient(backend, kube); err == nil { //nolint:staticcheck // Exercise deprecated migration API to verify unscoped registration is refused.
			t.Error("unscoped legacy cluster registration accepted")
		}
		checkBackendScopeAbsent(t, newIsolatedEngine(t), backend)
		checkBackendScopeNoCalls(t, state, kube)
	})
}

type backendScopeDenyLicense struct{}

func (backendScopeDenyLicense) ValidatePlugin(string) error {
	return errors.New("synthetic license refusal")
}

type backendScopeBadTriggerPlugin struct {
	*backendScopePlugin
}

func (*backendScopeBadTriggerPlugin) TriggerFactories() map[string]plugin.TriggerFactory {
	return map[string]plugin.TriggerFactory{"ownership.bad-trigger": func() any { return "invalid-trigger" }}
}

// Additional controls for the generic admission callback and batch reservation:
// backend discovery cannot precede normal plugin admission, and neither a
// later capability refusal nor a trigger error can publish staged backends.
func TestEnginePluginBackendPreCommitBoundary(t *testing.T) {
	t.Run("denied_tier_does_not_discover_backends", func(t *testing.T) {
		const backend = "ownership_denied_tier"
		e := newIsolatedEngine(t)
		p, state, kube := newBackendScopePlugin("denied", backend)
		p.Manifest.Tier = plugin.TierPremium
		e.PluginLoader().SetLicenseValidator(backendScopeDenyLicense{})
		if err := e.LoadPlugin(p); err == nil || !strings.Contains(err.Error(), "synthetic license refusal") {
			t.Fatalf("wrong refusal: %v", err)
		}
		if p.stateDiscoveries != 0 || p.kubeDiscoveries != 0 {
			t.Fatal("backend discovery preceded license admission")
		}
		checkBackendScopeAbsent(t, e, backend)
		checkBackendScopeNoCalls(t, state, kube)
	})

	t.Run("capability_refusal_aborts_backend_batch", func(t *testing.T) {
		const backend = "ownership_capability_abort"
		e := newIsolatedEngine(t)
		p, state, kube := newBackendScopePlugin("rejected", backend)
		p.Manifest.Capabilities = []plugin.CapabilityDecl{{Name: "ownership.missing-contract", Role: "provider"}}
		if err := e.LoadPlugin(p); err == nil || !strings.Contains(err.Error(), "not a registered capability") {
			t.Fatalf("wrong refusal: %v", err)
		}
		if p.stateDiscoveries != 1 || p.kubeDiscoveries != 1 {
			t.Fatal("valid backend batch did not reach precommit before capability refusal")
		}
		checkBackendScopeAbsent(t, e, backend)
		checkBackendScopeNoCalls(t, state, kube)
		if len(e.PluginLoader().LoadedPlugins()) != 0 || len(e.enginePlugins) != 0 {
			t.Fatal("capability-refused plugin retained contributions")
		}
		healthy, hs, hk := newBackendScopePlugin("healthy", backend)
		loadBackendScopePlugin(t, e, healthy)
		store, cluster := initBackendScopePair(t, e, backend, "healthy")
		checkBackendScope(t, store, cluster, "healthy", "healthy")
		checkBackendScopeCalls(t, hs, hk, backend, "healthy")
	})

	t.Run("trigger_failure_does_not_publish_backend", func(t *testing.T) {
		const backend = "ownership_trigger_abort"
		e := newIsolatedEngine(t)
		p, state, kube := newBackendScopePlugin("rejected-trigger", backend)
		if err := e.LoadPlugin(&backendScopeBadTriggerPlugin{p}); err == nil || !strings.Contains(err.Error(), "non-Trigger") {
			t.Fatalf("wrong refusal: %v", err)
		}
		if p.stateDiscoveries != 1 || p.kubeDiscoveries != 1 {
			t.Fatal("valid backend batch did not reach precommit before trigger refusal")
		}
		checkBackendScopeAbsent(t, e, backend)
		checkBackendScopeNoCalls(t, state, kube)
		healthy, hs, hk := newBackendScopePlugin("healthy-after-trigger", backend)
		loadBackendScopePlugin(t, e, healthy)
		store, cluster := initBackendScopePair(t, e, backend, "healthy")
		checkBackendScope(t, store, cluster, "healthy-after-trigger", "healthy")
		checkBackendScopeCalls(t, hs, hk, backend, "healthy")
		// This test asserts only the backend transaction, not other engine
		// contributions after trigger errors (a separate lifecycle boundary).
	})
}

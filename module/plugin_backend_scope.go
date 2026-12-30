package module

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/GoCodeAlone/modular"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
)

const pluginBackendRegistryService = "workflow.plugin-backend-registry"

type ownedBackend[T any] struct {
	owner  string
	client T
}

// PluginBackendRegistry owns the typed plugin backends for one application.
// It retains the existing IaCStateBackend and ResourceDriver contracts without
// permitting another application's plugin registration to affect resolution.
type PluginBackendRegistry struct {
	mu      sync.RWMutex
	app     modular.Application
	bound   bool
	pending bool
	state   map[string]ownedBackend[pb.IaCStateBackendClient]
	kube    map[string]ownedBackend[pb.ResourceDriverClient]
}

// NewPluginBackendRegistry constructs an independent plugin backend registry.
func NewPluginBackendRegistry() *PluginBackendRegistry {
	return &PluginBackendRegistry{
		state: make(map[string]ownedBackend[pb.IaCStateBackendClient]),
		kube:  make(map[string]ownedBackend[pb.ResourceDriverClient]),
	}
}

// Bind attaches this registry to exactly one application. A service-name
// collision, alias or another application's registry is not an admission.
func (r *PluginBackendRegistry) Bind(app modular.Application) error {
	if nilBackendValue(app) || !reflect.ValueOf(app).Comparable() {
		return fmt.Errorf("plugin backend registry requires an identifiable application")
	}
	current, exists := app.SvcRegistry()[pluginBackendRegistryService]
	r.mu.Lock()
	if r.app != nil {
		same := r.bound && r.app == app
		r.mu.Unlock()
		if same {
			if bound, ok := current.(*PluginBackendRegistry); ok && bound == r {
				return nil
			}
		}
		return fmt.Errorf("plugin backend registry is already bound or has lost its application binding")
	}
	if exists {
		r.mu.Unlock()
		return fmt.Errorf("application already owns a service named %q", pluginBackendRegistryService)
	}
	// Reserve this application identity before calling outside the registry.
	// If binding fails, this instance remains non-resolvable and cannot be
	// transferred to another application, even after an ambiguous registration.
	r.app = app
	r.mu.Unlock()

	if err := app.RegisterService(pluginBackendRegistryService, r); err != nil {
		return fmt.Errorf("bind plugin backend registry: %w", err)
	}
	registered, ok := app.SvcRegistry()[pluginBackendRegistryService].(*PluginBackendRegistry)
	if !ok || registered != r {
		return fmt.Errorf("plugin backend registry service did not retain its exact application binding")
	}
	r.mu.Lock()
	r.bound = true
	r.mu.Unlock()
	return nil
}

// pluginBackendsForApp never falls back to a process-wide registry. Even an
// accidental alias of a registry under a second app's service key is refused.
func pluginBackendsForApp(app modular.Application) *PluginBackendRegistry {
	if nilBackendValue(app) || !reflect.ValueOf(app).Comparable() {
		return nil
	}
	r, ok := app.SvcRegistry()[pluginBackendRegistryService].(*PluginBackendRegistry)
	if !ok || r == nil {
		return nil
	}
	r.mu.RLock()
	owned := r.bound && r.app == app
	r.mu.RUnlock()
	if !owned {
		return nil
	}
	return r
}

// PrepareBatch validates and reserves both typed backend maps as one batch.
// Readers continue to see the committed maps; another writer cannot change
// the prepared generation. Call finish(true) only after the encompassing
// plugin registration succeeds, or finish(false) to discard the reservation.
// The finish function is idempotent and no lock is held during plugin calls.
func (r *PluginBackendRegistry) PrepareBatch(owner string, state map[string]pb.IaCStateBackendClient, kube map[string]pb.ResourceDriverClient, allowOverride bool) (finish func(bool), err error) {
	if strings.TrimSpace(owner) == "" {
		return nil, fmt.Errorf("plugin backend registration requires an owner")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending {
		return nil, fmt.Errorf("plugin backend registry already has a pending registration")
	}
	stagedState, err := stageBackendClients(r.state, state, reservedIaCStateBackends, owner, "iac.state backend", allowOverride)
	if err != nil {
		return nil, err
	}
	stagedKube, err := stageBackendClients(r.kube, kube, reservedKubernetesBackendTypes, owner, "kubernetes backend", allowOverride)
	if err != nil {
		return nil, err
	}
	r.pending = true
	var once sync.Once
	return func(commit bool) {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if commit {
				r.state = stagedState
				r.kube = stagedKube
			}
			r.pending = false
		})
	}, nil
}

// RegisterBatch is the explicit scoped alternative for callers that construct
// modules outside StdEngine. Bind the registry to their owning application.
// Overrides must be requested explicitly; a default duplicate is an error.
func (r *PluginBackendRegistry) RegisterBatch(owner string, state map[string]pb.IaCStateBackendClient, kube map[string]pb.ResourceDriverClient, allowOverride bool) error {
	finish, err := r.PrepareBatch(owner, state, kube, allowOverride)
	if err != nil {
		return err
	}
	finish(true)
	return nil
}

func stageBackendClients[T any](existing map[string]ownedBackend[T], incoming map[string]T, reserved map[string]struct{}, owner, label string, allowOverride bool) (map[string]ownedBackend[T], error) {
	staged := maps.Clone(existing)
	if staged == nil {
		staged = make(map[string]ownedBackend[T])
	}
	seen := make(map[string]bool, len(incoming))
	for _, raw := range slices.Sorted(maps.Keys(incoming)) {
		name := strings.TrimSpace(raw)
		client := incoming[raw]
		switch {
		case name == "":
			return nil, fmt.Errorf("%s registration: name must not be empty", label)
		case nilBackendValue(client):
			return nil, fmt.Errorf("%s registration %q: client must not be nil", label, name)
		case seen[name]:
			return nil, fmt.Errorf("%s registration: duplicate canonical name %q", label, name)
		}
		if _, ok := reserved[name]; ok {
			return nil, fmt.Errorf("plugin registered reserved %s name %q", label, name)
		}
		if previous, ok := staged[name]; ok && !allowOverride {
			return nil, fmt.Errorf("%s %q is already owned by plugin %q", label, name, previous.owner)
		}
		seen[name] = true
		staged[name] = ownedBackend[T]{owner: owner, client: client}
	}
	return staged, nil
}

func nilBackendValue(v any) bool {
	if v == nil {
		return true
	}
	switch value := reflect.ValueOf(v); value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	}
	return false
}

func (r *PluginBackendRegistry) resolveState(name string) (pb.IaCStateBackendClient, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.state[name]
	return entry.client, ok
}

func (r *PluginBackendRegistry) resolveKube(name string) (pb.ResourceDriverClient, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.kube[name]
	return entry.client, ok
}

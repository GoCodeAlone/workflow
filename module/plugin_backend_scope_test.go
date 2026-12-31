package module

import (
	"strings"
	"testing"

	"github.com/GoCodeAlone/modular"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
)

func scopedBackendTestApp(t *testing.T, state map[string]pb.IaCStateBackendClient, kube map[string]pb.ResourceDriverClient) modular.Application {
	t.Helper()
	app := NewMockApplication()
	r := NewPluginBackendRegistry()
	if err := r.RegisterBatch("fixture", state, kube, false); err != nil {
		t.Fatalf("register scoped test backends: %v", err)
	}
	if err := r.Bind(app); err != nil {
		t.Fatalf("bind scoped test backends: %v", err)
	}
	return app
}

func TestPluginBackendRegistryApplicationBinding(t *testing.T) {
	a, b := NewMockApplication(), NewMockApplication()
	first, second := NewPluginBackendRegistry(), NewPluginBackendRegistry()
	if err := first.Bind(a); err != nil {
		t.Fatal(err)
	}
	if err := first.Bind(a); err != nil {
		t.Fatalf("same exact owner bind must be idempotent: %v", err)
	}
	if err := second.Bind(a); err == nil {
		t.Fatal("another registry replaced an application's exact owner")
	}
	if err := first.Bind(b); err == nil {
		t.Fatal("registry rebound to another application")
	}
	if err := second.Bind(b); err != nil {
		t.Fatal(err)
	}
	if pluginBackendsForApp(a) != first || pluginBackendsForApp(b) != second {
		t.Fatal("application ownership not preserved")
	}
	c := NewMockApplication()
	if err := c.RegisterService(pluginBackendRegistryService, first); err != nil {
		t.Fatal(err)
	}
	if pluginBackendsForApp(c) != nil {
		t.Fatal("foreign registry service alias was accepted")
	}
	d := NewMockApplication()
	if err := d.RegisterService(pluginBackendRegistryService, "wrong service"); err != nil {
		t.Fatal(err)
	}
	if err := NewPluginBackendRegistry().Bind(d); err == nil || pluginBackendsForApp(d) != nil {
		t.Fatal("wrong-type service occupied reserved scope without refusal")
	}
}

func TestPluginBackendRegistryBatchReservation(t *testing.T) {
	r := NewPluginBackendRegistry()
	name := "scope-test"
	oldState, oldKube := &configureStateBackendClient{}, &fakeResourceDriverClient{}
	newState, newKube := &configureStateBackendClient{}, &fakeResourceDriverClient{}
	firstState := map[string]pb.IaCStateBackendClient{name: oldState}
	firstKube := map[string]pb.ResourceDriverClient{name: oldKube}
	secondState := map[string]pb.IaCStateBackendClient{name: newState}
	secondKube := map[string]pb.ResourceDriverClient{name: newKube}
	if err := r.RegisterBatch("first", firstState, firstKube, false); err != nil {
		t.Fatal(err)
	}
	check := func(wantState pb.IaCStateBackendClient, wantKube pb.ResourceDriverClient) {
		t.Helper()
		state, ok := r.resolveState(name)
		if !ok || state != wantState {
			t.Fatal("state batch changed before authorized commit")
		}
		kube, ok := r.resolveKube(name)
		if !ok || kube != wantKube {
			t.Fatal("kube batch changed before authorized commit")
		}
	}
	if err := r.RegisterBatch("invalid", secondState, map[string]pb.ResourceDriverClient{"kind": newKube}, true); err == nil {
		t.Fatal("reserved second-map name accepted")
	}
	check(oldState, oldKube)
	finish, err := r.PrepareBatch("second", secondState, secondKube, true)
	if err != nil {
		t.Fatal(err)
	}
	check(oldState, oldKube)
	if err := r.RegisterBatch("other", secondState, secondKube, true); err == nil {
		t.Fatal("competing writer changed pending generation")
	}
	finish(false)
	finish(true)
	check(oldState, oldKube)
	finish, err = r.PrepareBatch("second", secondState, secondKube, true)
	if err != nil {
		t.Fatal(err)
	}
	finish(true)
	finish(false)
	check(newState, newKube)
}

func TestPluginBackendRegistryCanonicalNamesAndNilClient(t *testing.T) {
	r := NewPluginBackendRegistry()
	state := &configureStateBackendClient{}
	kube := &fakeResourceDriverClient{}
	var nilState *configureStateBackendClient
	var nilKube *fakeResourceDriverClient
	for _, tc := range []struct {
		name  string
		state map[string]pb.IaCStateBackendClient
		kube  map[string]pb.ResourceDriverClient
		want  string
	}{
		{"duplicate_state", map[string]pb.IaCStateBackendClient{"target": state, " target ": state}, nil, "duplicate canonical"},
		{"duplicate_kube", nil, map[string]pb.ResourceDriverClient{"target": kube, " target ": kube}, "duplicate canonical"},
		{"typed_nil_state", map[string]pb.IaCStateBackendClient{"target": nilState}, nil, "client must not be nil"},
		{"typed_nil_kube", nil, map[string]pb.ResourceDriverClient{"target": nilKube}, "client must not be nil"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := r.RegisterBatch("test", tc.state, tc.kube, true); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("wrong refusal: %v", err)
			}
			if _, ok := r.resolveState("target"); ok {
				t.Fatal("invalid state batch leaked into registry")
			}
			if _, ok := r.resolveKube("target"); ok {
				t.Fatal("invalid kube batch leaked into registry")
			}
		})
	}
	if err := r.RegisterBatch("test", map[string]pb.IaCStateBackendClient{" target ": state}, map[string]pb.ResourceDriverClient{" target ": kube}, false); err != nil {
		t.Fatal(err)
	}
	if got, ok := r.resolveState("target"); !ok || got != state {
		t.Fatal("canonical state name did not resolve")
	}
	if got, ok := r.resolveKube("target"); !ok || got != kube {
		t.Fatal("canonical kube name did not resolve")
	}
}

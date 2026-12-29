package config

import (
	"errors"
	"testing"
)

func TestModuleGraphReaderDocuments(t *testing.T) {
	const graph = "moduleGraph: {version: module-graph/v1, edges: []}\n"
	const duplicates = "modules: []\nmodules: []\n"
	const anchored = "---\nbase: &base {moduleGraph: null}\n"
	for _, tc := range []struct {
		name, suffix string
		deny         bool
	}{
		{"legacy", "---\nmodules: []\n", false},
		{"legacy_nested", "---\nconfig: {moduleGraph: null}\n", false},
		{"legacy_duplicates", "---\n" + duplicates, false},
		{"legacy_quoted_merge", anchored + "'<<': *base\n" + duplicates, false},
		{"legacy_alias_value", anchored + "config: *base\n" + duplicates, false},
		{"legacy_merged_nested", anchored + "<<: {config: *base}\n", false},
		{"legacy_sequence", "---\n- moduleGraph: null\n", false},
		{"legacy_merge_cycle", "---\n&loop {<<: *loop}\n", false},
		{"alias_key", "---\nkey: &key moduleGraph\n? *key\n: null\n" + duplicates, true},
		{"merged_null", anchored + "<<: *base\n" + duplicates, true},
		{"merged_list", anchored + "inner: &inner {<<: *base}\n<<: [{other: 1}, *inner]\n" + duplicates, true},
		{"merged_cycle", anchored + "loop: &loop {<<: [*base, *loop]}\n<<: *loop\n" + duplicates, true},
		{"second", "---\n" + graph, true},
		{"second_null", "---\nmoduleGraph: null\n", true},
		{"duplicate_graph", "---\nmoduleGraph: null\n" + graph, true},
		{"duplicate_other", "---\nmodules: []\nmodules: []\n" + graph, true},
		{"third", "---\n- other\n---\n" + graph, true},
		{"after_empty", "---\n---\nmoduleGraph: null\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := testConfigYAML + tc.suffix
			check := func(cfg *WorkflowConfig, err error) {
				t.Helper()
				if tc.deny {
					if cfg != nil || !errors.Is(err, errModuleGraph) {
						t.Fatalf("wanted moduleGraph refusal, got %+v, %v", cfg, err)
					}
				} else if err != nil || cfg == nil || len(cfg.Modules) != 2 || cfg.Modules[0].Name != "server" {
					t.Fatalf("lost first document: %+v, %v", cfg, err)
				}
			}
			check(LoadFromBytes([]byte(doc)))
			check(LoadFromString(doc))
			check(LoadFromFile(writeConfigFile(t, t.TempDir(), "app.yaml", doc)))
		})
	}
}

func TestModuleGraphReaderDatabase(t *testing.T) {
	const named = `modules:
  - {name: source, type: fixture.source}
  - {name: sink, type: fixture.sink, dependsOn: [source]}
moduleGraph:
  version: module-graph/v1
  edges:
    - {kind: dependency, source: source, output: out, target: sink, input: in}
`
	for _, tc := range []struct{ name, doc string }{
		{"explicit_null", testConfigYAML + "moduleGraph: null\n"},
		{"second_null", testConfigYAML + "---\nmoduleGraph: null\n"},
		{"named", named},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMockDBStore()
			source := NewDatabaseSource(store, WithRefreshInterval(0))
			store.set("default", []byte(testConfigYAML))
			old, err := source.Load(t.Context())
			if err != nil || old == nil || source.cached != old || source.cachedHash == "" || source.cachedAt.IsZero() {
				t.Fatalf("cache setup: %v", err)
			}
			hash, at := source.cachedHash, source.cachedAt
			store.set("default", []byte(tc.doc))
			got, err := source.Load(t.Context())
			if got != nil || !errors.Is(err, errModuleGraph) || store.getCalls() != 2 {
				t.Fatalf("refresh: %+v, %v, calls=%d", got, err, store.getCalls())
			}
			if source.cached != old || source.cachedHash != hash || !source.cachedAt.Equal(at) {
				t.Fatal("refusal changed cache state")
			}
		})
	}
}

func TestModuleGraphReaderReload(t *testing.T) {
	for _, name := range []string{"unchanged", "partial", "full"} {
		t.Run(name, func(t *testing.T) {
			initial := makeWorkflowConfig([]ModuleConfig{{Name: "alpha", Type: "fixture"}}, nil)
			next := makeWorkflowConfig([]ModuleConfig{{Name: "alpha", Type: "fixture"}}, nil)
			fullCalls, wantFull, wantPartial := 0, 0, 0
			switch name {
			case "partial":
				next.Modules[0].Config = map[string]any{"value": 1}
				wantPartial = 1
			case "full":
				next.Modules = append(next.Modules, ModuleConfig{Name: "beta", Type: "fixture"})
				wantFull = 1
			}
			rec := new(mockReconfigurer)
			r := newTestReloader(t, initial, func(*WorkflowConfig) error { fullCalls++; return nil }, rec)
			oldHash := r.currentHash
			evt, err := makeChangeEvent(next)
			if err != nil {
				t.Fatal(err)
			}
			named := *next
			named.ModuleGraph = &ModuleGraph{Version: "module-graph/v1"}
			blocked := evt
			blocked.Config = &named
			if err := r.HandleChange(blocked); !errors.Is(err, errModuleGraph) {
				t.Errorf("wanted graph refusal, got %v", err)
			}
			if fullCalls != 0 || len(rec.called) != 0 || r.current != initial || r.currentHash != oldHash {
				t.Fatal("refused reload called a callback or changed state")
			}
			if err := r.HandleChange(evt); err != nil {
				t.Fatal(err)
			}
			if fullCalls != wantFull || len(rec.called) != wantPartial {
				t.Fatalf("legacy callbacks full=%d, partial=%d", fullCalls, len(rec.called))
			}
			if name != "unchanged" && (r.current != next || r.currentHash != evt.NewHash) {
				t.Fatal("legacy reload did not advance state")
			}
		})
	}
}

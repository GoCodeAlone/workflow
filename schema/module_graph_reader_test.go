package schema

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
	"gopkg.in/yaml.v3"
)

const graphModules = `modules:
- {name: split, type: fixture.split, branches: {left: alpha, right: beta}}
- {name: alpha, type: fixture.arm}
- {name: beta, type: fixture.arm}
- {name: join, type: fixture.join, dependsOn: [beta, alpha]}
`

const graphDocument = graphModules + `moduleGraph:
  version: module-graph/v1
  edges:
    - {kind: conditional, source: split, output: left, target: alpha, input: in}
    - {kind: conditional, source: split, output: right, target: beta, input: in}
    - {kind: dependency, source: alpha, output: out, target: join, input: first}
    - {kind: dependency, source: beta, output: out, target: join, input: second}
`

func graphSchemas() []*ModuleSchema {
	port := func(id string) ServiceIODef { return ServiceIODef{HandleID: id, Name: "Display " + id, Type: "flow"} }
	return []*ModuleSchema{
		{Type: "fixture.split", Inputs: []ServiceIODef{{Name: "Legacy", Type: "flow"}}, Outputs: []ServiceIODef{port("left"), port("right")}},
		{Type: "fixture.arm", Inputs: []ServiceIODef{port("in"), port("aux")}, Outputs: []ServiceIODef{port("out"), port("other")}},
		{Type: "fixture.join", Inputs: []ServiceIODef{port("first"), port("second")}},
	}
}

func TestModuleGraphReader(t *testing.T) {
	t.Run("legacy_merge", func(t *testing.T) {
		doc := []byte("defaults: &defaults {modules: [{name: sample, type: fixture}]}\n<<: *defaults\n")
		cfg, err := config.LoadFromBytes(doc)
		if err != nil || len(cfg.Modules) != 1 || cfg.Modules[0].Name != "sample" {
			t.Fatalf("legacy import: %+v, %v", cfg, err)
		}
		if got, err := ReadModuleGraph(doc); err != nil || got != nil {
			t.Fatalf("legacy merge: %+v, %v", got, err)
		}
	})
	t.Run("dependency_fanout", func(t *testing.T) {
		doc := strings.Replace(graphDocument, "- {name: beta, type: fixture.arm}", "- {name: beta, type: fixture.arm, dependsOn: [alpha]}", 1) +
			"    - {kind: dependency, source: alpha, output: out, target: beta, input: aux}\n"
		g, err := ReadModuleGraph([]byte(doc), graphSchemas()...)
		want := config.ModuleEdge{Kind: "dependency", Source: "alpha", Output: "out", Target: "beta", Input: "aux"}
		if err != nil || g == nil || len(g.Edges) != 5 || !slices.Contains(g.Edges, want) {
			t.Fatalf("dependency fanout: %+v, %v", g, err)
		}
	})
	for _, name := range []string{"standard", "swapped"} {
		t.Run(name, func(t *testing.T) {
			doc := graphDocument
			first, second := "first", "second"
			if name == "swapped" {
				doc = strings.NewReplacer("first", "second", "second", "first").Replace(doc)
				first, second = second, first
			}
			want := []config.ModuleEdge{
				{Kind: "conditional", Source: "split", Output: "left", Target: "alpha", Input: "in"},
				{Kind: "conditional", Source: "split", Output: "right", Target: "beta", Input: "in"},
				{Kind: "dependency", Source: "alpha", Output: "out", Target: "join", Input: first},
				{Kind: "dependency", Source: "beta", Output: "out", Target: "join", Input: second},
			}
			prefix, edges, _ := strings.Cut(doc, "  edges:\n")
			rows := strings.Split(strings.TrimSuffix(edges, "\n"), "\n")
			slices.Reverse(rows)
			schemas := graphSchemas()
			for _, input := range []string{doc, prefix + "  edges:\n" + strings.Join(rows, "\n")} {
				got, err := ReadModuleGraph([]byte(input), schemas...)
				if err != nil || got == nil || got.Version != "module-graph/v1" || !slices.Equal(got.Edges, want) {
					t.Fatalf("graph = %+v, error = %v", got, err)
				}
				schemas[0].Outputs[0].Name = "Renamed"
			}
		})
	}
}

func TestModuleGraphReaderRefusals(t *testing.T) {
	change := func(a, b string) string { return strings.Replace(graphDocument, a, b, 1) }
	const extra = `    - {kind: conditional, source: split, output: left, target: alpha, input: aux}
`
	const cycle = `modules:
- {name: alpha, type: fixture.arm, dependsOn: [beta]}
- {name: beta, type: fixture.arm, dependsOn: [alpha]}
moduleGraph:
  version: module-graph/v1
  edges:
    - {kind: dependency, source: alpha, output: out, target: beta, input: in}
    - {kind: dependency, source: beta, output: out, target: alpha, input: in}
`
	for _, tc := range []struct{ name, doc, reason string }{
		{"null", graphModules + "moduleGraph: null", "object"},
		{"version", change("v1", "v2"), "version"},
		{"extra", change("version:", "layout: 1\n  version:"), "layout"},
		{"empty", graphModules + "moduleGraph: {version: module-graph/v1, edges: []}", "edges"},
		{"member", change("kind:", "extra: x, kind:"), "extra"},
		{"missing", change(", input: first", ""), "input"},
		{"blank", change("input: first", "input: ' '"), "input"},
		{"number", change("input: first", "input: 1"), "input"},
		{"kind", change("conditional", "other"), "kind"},
		{"duplicate_key", change("output: left", "output: right, output: left"), "duplicate"},
		{"duplicate_root", graphDocument + "moduleGraph: null\n", "duplicate"},
		{"duplicate_version", change("version:", "version: module-graph/v1\n  version:"), "duplicate"},
		{"alias", "label: &port left\n" + change("output: left", "output: *port"), "output"},
		{"merged_graph", "base: &base {moduleGraph: null}\n<<: *base\n", "moduleGraph"},
		{"alias_key", "key: &key moduleGraph\n? *key\n: null\n", "moduleGraph"},
		{"legacy_multiple", graphModules + "---\nmodules: []\n", "document"},
		{"duplicate_branch", change("left: alpha", "left: beta, left: alpha"), "duplicate"},
		{"duplicate_tuple", graphDocument + strings.Replace(extra, "aux", "in", 1), "duplicate"},
		{"reused_output", graphDocument + extra, "output"},
		{"reused_input", change("input: first", "input: second"), "input"},
		{"pair", strings.NewReplacer("[beta, alpha]", "[alpha]", "source: beta, output: out", "source: alpha, output: other").Replace(graphDocument), "dependency"},
		{"display", strings.ReplaceAll(graphDocument, "left", "Display left"), "Display left"},
		{"case", change("input: first", "input: First"), "First"},
		{"missing_branch", change("left: alpha, ", ""), "branch"},
		{"extra_branch", change("left: alpha", "left: alpha, aux: beta"), "branch"},
		{"bad_target", change("left: alpha", "left: beta"), "branch"},
		{"missing_dependency", change("[beta, alpha]", "[alpha]"), "dependency"},
		{"extra_dependency", change("[beta, alpha]", "[beta, alpha, split]"), "dependency"},
		{"duplicate_dependency", change("[beta, alpha]", "[beta, alpha, alpha]"), "duplicate"},
		{"unknown", change("source: alpha", "source: absent"), "absent"},
		{"ambiguous_module", change("name: beta", "name: alpha"), "duplicate"},
		{"cycle", cycle, "cycle"},
		{"imports", "imports: [other.yaml]\n" + graphDocument, "imports"},
		{"multiple", graphDocument + "---\nmodules: []", "document"},
		{"no_schema", graphDocument, "schema"},
		{"owners", graphDocument, "ambiguous"},
		{"handles", graphDocument, "duplicate"},
		{"unused_direction", graphDocument, "duplicate handle"},
		{"direction", graphDocument, "left"},
		{"type", graphDocument, "type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schemas := graphSchemas()
			switch tc.name {
			case "no_schema":
				schemas = nil
			case "owners":
				schemas = append(schemas, graphSchemas()[0])
			case "handles":
				schemas[0].Outputs = append(schemas[0].Outputs, ServiceIODef{HandleID: "left", Type: "flow", Name: "Another"})
			case "unused_direction":
				schemas[0].Inputs = append(schemas[0].Inputs, ServiceIODef{HandleID: "unused", Type: "flow", Name: "A"}, ServiceIODef{HandleID: "unused", Type: "flow", Name: "B"})
			case "direction":
				schemas[0].Inputs, schemas[0].Outputs = schemas[0].Outputs, nil
			case "type":
				schemas[0].Outputs[0].Type = "other"
			}
			got, err := ReadModuleGraph([]byte(tc.doc), schemas...)
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("want %q refusal, got %+v, %v", tc.reason, got, err)
			}
		})
	}
}

type graphSource struct {
	config.ConfigSource
	cfg *config.WorkflowConfig
}

func (s graphSource) Load(context.Context) (*config.WorkflowConfig, error) { return s.cfg, nil }

func TestModuleGraphReaderBoundaries(t *testing.T) {
	legacy, err := config.LoadFromString(graphModules)
	if err != nil {
		t.Fatal(err)
	}
	if g, err := ReadModuleGraph([]byte(graphModules)); g != nil || err != nil {
		t.Fatalf("legacy graph: %+v, %v", g, err)
	}
	plain, err := yaml.Marshal(legacy)
	if err != nil || strings.Contains(string(plain), "moduleGraph") || !slices.Equal(legacy.Modules[3].DependsOn, []string{"beta", "alpha"}) {
		t.Fatalf("legacy YAML: %s, %v", plain, err)
	}
	requireBlocked := func(where string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "moduleGraph") {
			t.Errorf("%s: want moduleGraph refusal, got %v", where, err)
		}
	}
	_, err = config.LoadFromString(graphDocument)
	requireBlocked("string", err)
	_, err = config.LoadFromBytes([]byte(graphDocument))
	requireBlocked("bytes", err)
	_, err = config.LoadFromBytes([]byte(graphModules + "moduleGraph: null"))
	requireBlocked("null", err)
	requireBlocked("direct YAML", yaml.Unmarshal([]byte(graphDocument), new(config.WorkflowConfig)))
	requireBlocked("direct JSON", json.Unmarshal([]byte(`{"moduleGraph":{"version":"module-graph/v1","edges":[]}}`), new(config.WorkflowConfig)))
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.yaml")
	for _, namedApp := range []bool{false, true} {
		doc := "application: {name: fixture, workflows: [{file: legacy.yaml}]}\n"
		if namedApp {
			doc += "moduleGraph: {version: module-graph/v1, edges: []}\n"
		}
		if err := os.WriteFile(filepath.Join(dir, "legacy.yaml"), []byte(graphModules), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(appPath, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		app, err := config.NewFileSource(appPath).Load(t.Context())
		if namedApp {
			requireBlocked("application root", err)
		} else if err != nil || len(app.Modules) != 4 {
			t.Fatalf("legacy application: %v, %v", app, err)
		}
	}
	for _, file := range []struct{ name, doc string }{
		{"child.yaml", graphDocument}, {"parent.yaml", "imports: [child.yaml]"}, {"named.yaml", "imports: [absent.yaml]\n" + graphDocument},
	} {
		path := filepath.Join(dir, file.name)
		if err := os.WriteFile(path, []byte(file.doc), 0600); err != nil {
			t.Fatal(err)
		}
		_, err = config.LoadFromFile(path)
		requireBlocked(file.name, err)
	}
	graph, err := ReadModuleGraph([]byte(graphDocument), graphSchemas()...)
	if err != nil {
		t.Fatal(err)
	}
	named := &config.WorkflowConfig{ModuleGraph: graph, Modules: legacy.Modules}
	primary := new(config.WorkflowConfig)
	config.MergeConfigs(primary, named)
	overlay, err := config.NewCompositeSource(graphSource{cfg: new(config.WorkflowConfig)}, graphSource{cfg: named}).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []*config.WorkflowConfig{named, primary, overlay, config.DeepMergeConfigs(named, legacy), config.DeepMergeConfigs(legacy, named)} {
		_, err = yaml.Marshal(cfg)
		requireBlocked("marshal YAML", err)
		_, err = json.Marshal(cfg)
		requireBlocked("marshal JSON", err)
		_, err = config.HashConfig(cfg)
		requireBlocked("hash", err)
		requireBlocked("validate", ValidateConfig(cfg, WithSkipModuleTypeCheck(), WithAllowNoEntryPoints()))
	}
}

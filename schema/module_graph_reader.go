package schema

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/internal/modulegraph"
	"gopkg.in/yaml.v3"
)

// ReadModuleGraph inspects one document without resolving imports or creating
// a runnable workflow. Pass all original module schema declarations before any
// registry replacement. A document without moduleGraph returns nil, nil.
func ReadModuleGraph(data []byte, declarations ...*ModuleSchema) (*config.ModuleGraph, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("moduleGraph document: %w", err)
	}
	if err := decoder.Decode(new(yaml.Node)); err != io.EOF || len(doc.Content) != 1 {
		return nil, fmt.Errorf("moduleGraph requires one document")
	}
	root := doc.Content[0]
	if root.Kind == yaml.MappingNode && !modulegraph.Present(root) {
		return nil, nil
	}
	fields, err := graphFields(root, "document")
	if err != nil {
		return nil, err
	}
	if fields["imports"] != nil || fields["application"] != nil {
		return nil, fmt.Errorf("moduleGraph does not support imports or application composition")
	}
	graph, err := readGraphEdges(fields["moduleGraph"])
	if err != nil {
		return nil, err
	}
	if err := checkGraphProjection(fields["modules"], graph.Edges, declarations); err != nil {
		return nil, err
	}
	slices.SortFunc(graph.Edges, func(a, b config.ModuleEdge) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Source, b.Source),
			cmp.Compare(a.Output, b.Output), cmp.Compare(a.Target, b.Target), cmp.Compare(a.Input, b.Input))
	})
	return graph, nil
}

// Inspect keys before map collapse. Require literal nonblank strings at
// graph boundaries to exclude aliases, YAML merge keys and scalar coercion.
func graphFields(n *yaml.Node, path string) (map[string]*yaml.Node, error) {
	if n == nil || n.Kind != yaml.MappingNode || n.ShortTag() != "!!map" {
		return nil, fmt.Errorf("moduleGraph: %s must be an object", path)
	}
	fields := make(map[string]*yaml.Node, len(n.Content)/2)
	for i := 0; i < len(n.Content); i += 2 {
		key := n.Content[i]
		if !graphString(key) {
			return nil, fmt.Errorf("moduleGraph: %s keys must be nonblank strings", path)
		}
		if fields[key.Value] != nil {
			return nil, fmt.Errorf("moduleGraph: duplicate %s key %q", path, key.Value)
		}
		fields[key.Value] = n.Content[i+1]
	}
	return fields, nil
}

func graphString(n *yaml.Node) bool {
	return n != nil && n.Kind == yaml.ScalarNode && n.ShortTag() == "!!str" && strings.TrimSpace(n.Value) != ""
}

func graphList(n *yaml.Node) bool {
	return n != nil && n.Kind == yaml.SequenceNode && n.ShortTag() == "!!seq"
}

func readGraphEdges(n *yaml.Node) (*config.ModuleGraph, error) {
	fields, err := graphFields(n, "moduleGraph")
	if err != nil {
		return nil, err
	}
	for k := range fields {
		if k != "version" && k != "edges" {
			return nil, fmt.Errorf("moduleGraph: unknown field %q", k)
		}
	}
	version := fields["version"]
	if !graphString(version) || version.Value != "module-graph/v1" {
		return nil, fmt.Errorf("moduleGraph: version must be module-graph/v1")
	}
	rows := fields["edges"]
	if !graphList(rows) || len(rows.Content) == 0 {
		return nil, fmt.Errorf("moduleGraph: edges must be a nonempty list")
	}
	g := &config.ModuleGraph{Version: version.Value}
	for i, row := range rows.Content {
		path := fmt.Sprintf("edges[%d]", i)
		record, err := graphFields(row, path)
		if err != nil {
			return nil, err
		}
		var edge config.ModuleEdge
		for _, field := range []struct {
			name string
			dest *string
		}{
			{"kind", &edge.Kind}, {"source", &edge.Source}, {"output", &edge.Output}, {"target", &edge.Target}, {"input", &edge.Input},
		} {
			v := record[field.name]
			if !graphString(v) {
				return nil, fmt.Errorf("moduleGraph: %s.%s must be a nonblank string", path, field.name)
			}
			*field.dest = v.Value
			delete(record, field.name)
		}
		for k := range record {
			return nil, fmt.Errorf("moduleGraph: unknown %s field %q", path, k)
		}
		if edge.Kind != "conditional" && edge.Kind != "dependency" {
			return nil, fmt.Errorf("moduleGraph: unknown %s kind %q", path, edge.Kind)
		}
		g.Edges = append(g.Edges, edge)
	}
	return g, nil
}

type graphPort struct{ module, handle string }
type graphDependency struct{ source, target string }
type graphSchema struct{ inputs, outputs map[string]string }

func indexGraphSchemas(declarations []*ModuleSchema, types map[string]string) (map[string]graphSchema, error) {
	needed := map[string]bool{}
	for _, typ := range types {
		needed[typ] = true
	}
	owners := make(map[string]graphSchema)
	for _, s := range declarations {
		if s == nil || strings.TrimSpace(s.Type) == "" {
			return nil, fmt.Errorf("moduleGraph: invalid module schema")
		}
		if !needed[s.Type] {
			continue
		}
		if _, ok := owners[s.Type]; ok {
			return nil, fmt.Errorf("moduleGraph: ambiguous schema for %q", s.Type)
		}
		index := graphSchema{inputs: map[string]string{}, outputs: map[string]string{}}
		for _, direction := range []struct {
			ports []ServiceIODef
			ids   map[string]string
		}{{s.Inputs, index.inputs}, {s.Outputs, index.outputs}} {
			for _, port := range direction.ports {
				if port.HandleID == "" {
					continue
				}
				if _, exists := direction.ids[port.HandleID]; exists {
					return nil, fmt.Errorf("moduleGraph: duplicate handle %q on %q", port.HandleID, s.Type)
				}
				direction.ids[port.HandleID] = port.Type
			}
		}
		owners[s.Type] = index
	}
	return owners, nil
}

func checkGraphProjection(modules *yaml.Node, edges []config.ModuleEdge, declarations []*ModuleSchema) error {
	if !graphList(modules) {
		return fmt.Errorf("moduleGraph: modules must be a list")
	}
	types := map[string]string{}
	branches := map[graphPort]string{}
	deps := map[graphDependency]bool{}
	for i, m := range modules.Content {
		fields, err := graphFields(m, fmt.Sprintf("modules[%d]", i))
		if err != nil {
			return err
		}
		if !graphString(fields["name"]) || !graphString(fields["type"]) {
			return fmt.Errorf("moduleGraph: modules[%d] requires a string name and type", i)
		}
		name := fields["name"].Value
		if types[name] != "" {
			return fmt.Errorf("moduleGraph: duplicate module %q", name)
		}
		types[name] = fields["type"].Value
		if n := fields["branches"]; n != nil {
			routes, err := graphFields(n, "branches")
			if err != nil {
				return err
			}
			for output, target := range routes {
				if !graphString(target) {
					return fmt.Errorf("moduleGraph: branch %s.%s needs a target name", name, output)
				}
				branches[graphPort{name, output}] = target.Value
			}
		}
		if n := fields["dependsOn"]; n != nil {
			if !graphList(n) {
				return fmt.Errorf("moduleGraph: %q dependsOn must be a list", name)
			}
			for _, source := range n.Content {
				if !graphString(source) {
					return fmt.Errorf("moduleGraph: invalid dependency for %q", name)
				}
				pair := graphDependency{source.Value, name}
				if deps[pair] {
					return fmt.Errorf("moduleGraph: duplicate dependency %s -> %s", source.Value, name)
				}
				deps[pair] = true
			}
		}
	}
	owners, err := indexGraphSchemas(declarations, types)
	if err != nil {
		return err
	}
	used := map[graphPort]bool{}
	predecessors := map[string][]string{}
	for _, edge := range edges {
		src, dst := graphPort{edge.Source, edge.Output}, graphPort{edge.Target, edge.Input}
		out, err := graphPortType(types, owners, src, true)
		if err != nil {
			return err
		}
		in, err := graphPortType(types, owners, dst, false)
		if err != nil {
			return err
		}
		if out != in {
			return fmt.Errorf("moduleGraph: port type mismatch %s.%s -> %s.%s", src.module, src.handle, dst.module, dst.handle)
		}
		if used[dst] {
			return fmt.Errorf("moduleGraph: duplicate input %s.%s", dst.module, dst.handle)
		}
		used[dst] = true
		if edge.Kind == "conditional" {
			if branches[src] != dst.module {
				return fmt.Errorf("moduleGraph: duplicate or mismatched branch output %s.%s", src.module, src.handle)
			}
			delete(branches, src)
		} else {
			pair := graphDependency{src.module, dst.module}
			if !deps[pair] {
				return fmt.Errorf("moduleGraph: duplicate or mismatched dependency %s -> %s", src.module, dst.module)
			}
			delete(deps, pair)
			predecessors[dst.module] = append(predecessors[dst.module], src.module)
		}
	}
	if len(branches) != 0 {
		return fmt.Errorf("moduleGraph: unbound branch")
	}
	if len(deps) != 0 {
		return fmt.Errorf("moduleGraph: unbound dependency")
	}
	return checkGraphCycles(predecessors)
}

func graphPortType(types map[string]string, owners map[string]graphSchema, p graphPort, output bool) (string, error) {
	typ, ok := types[p.module]
	if !ok {
		return "", fmt.Errorf("moduleGraph: unknown module %q", p.module)
	}
	owner, ok := owners[typ]
	if !ok {
		return "", fmt.Errorf("moduleGraph: missing schema for %q", typ)
	}
	ports := owner.inputs
	if output {
		ports = owner.outputs
	}
	result := ports[p.handle]
	if strings.TrimSpace(result) == "" {
		return "", fmt.Errorf("moduleGraph: unknown or untyped port %q on %q", p.handle, typ)
	}
	return result, nil
}

func checkGraphCycles(deps map[string][]string) error {
	visiting := map[string]bool{}
	var visit func(string) error
	visit = func(name string) error {
		if active, ok := visiting[name]; ok {
			if active {
				return fmt.Errorf("moduleGraph: dependency cycle at %q", name)
			}
			return nil
		}
		visiting[name] = true
		for _, source := range deps[name] {
			if err := visit(source); err != nil {
				return err
			}
		}
		visiting[name] = false
		return nil
	}
	for name := range deps {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}

// Package modulegraph recognizes reserved graph metadata before YAML decoding.
package modulegraph

import "gopkg.in/yaml.v3"

// Present checks for a top-level moduleGraph key, including explicit null.
// Follow only mapping merges, never arbitrary nested values. Inspect each
// mapping and merge list at most once, even with shared or cyclic anchors.
func Present(root *yaml.Node) bool {
	pending := []*yaml.Node{root}
	seen := make(map[*yaml.Node]bool)
	for len(pending) > 0 {
		last := len(pending) - 1
		m := target(pending[last])
		pending = pending[:last]
		if m == nil || m.Kind != yaml.MappingNode || seen[m] {
			continue
		}
		seen[m] = true
		for i := 0; i+1 < len(m.Content); i += 2 {
			key := m.Content[i]
			if k := target(key); k != nil && k.Kind == yaml.ScalarNode && k.Value == "moduleGraph" {
				return true
			}
			// Quoted or explicitly string-tagged << is an ordinary value key.
			if key.Kind != yaml.ScalarNode || key.Value != "<<" || key.ShortTag() != "!!merge" {
				continue
			}
			v := target(m.Content[i+1])
			if v == nil || seen[v] {
				continue
			}
			if v.Kind == yaml.SequenceNode {
				seen[v] = true
				pending = append(pending, v.Content...)
			} else {
				pending = append(pending, v)
			}
		}
	}
	return false
}

// An alias in the parsed syntax tree points directly to its anchored node.
func target(n *yaml.Node) *yaml.Node {
	if n != nil && n.Kind == yaml.AliasNode {
		return n.Alias
	}
	return n
}

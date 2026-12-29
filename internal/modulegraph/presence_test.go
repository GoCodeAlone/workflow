package modulegraph

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestModuleGraphReaderRootAlias(t *testing.T) {
	for _, tc := range []struct {
		key  string
		want bool
	}{
		{"moduleGraph", true},
		{"modules", false},
	} {
		t.Run(tc.key, func(t *testing.T) {
			mapping := &yaml.Node{Kind: yaml.MappingNode, Anchor: "base", Content: []*yaml.Node{
				{Kind: yaml.ScalarNode, Tag: "!!str", Value: tc.key},
				{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"},
			}}
			root := &yaml.Node{Kind: yaml.AliasNode, Value: mapping.Anchor, Alias: mapping}
			if got := Present(root); got != tc.want {
				t.Fatalf("Present(root alias) = %v, want %v", got, tc.want)
			}
		})
	}
}

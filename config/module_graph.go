package config

import (
	"bytes"
	"errors"
	"io"

	"github.com/GoCodeAlone/workflow/internal/modulegraph"
	"gopkg.in/yaml.v3"
)

// ModuleGraph is read-only endpoint metadata. Use schema.ReadModuleGraph
// with explicit port declarations. Runtime configs cannot carry it yet.
type ModuleGraph struct {
	Version string
	Edges   []ModuleEdge
}

// ModuleEdge identifies one conditional branch or initialization dependency.
type ModuleEdge struct {
	Kind, Source, Output, Target, Input string
}

var errModuleGraph = errors.New("moduleGraph requires a compatible reader and is disabled for workflow loading and export")

// Keep direct codecs closed, including when a caller attaches a graph by hand.
func (*ModuleGraph) UnmarshalYAML(*yaml.Node) error { return errModuleGraph }
func (*ModuleGraph) UnmarshalJSON([]byte) error     { return errModuleGraph }
func (ModuleGraph) MarshalYAML() (any, error)       { return nil, errModuleGraph }
func (ModuleGraph) MarshalJSON() ([]byte, error)    { return nil, errModuleGraph }

// Presence matters even for null, which skips pointer unmarshaling.
func decodeWorkflow(data []byte, cfg any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err == io.EOF {
		return nil
	} else if err != nil {
		return err
	}
	// Only the first document configures the workflow. Inspect subsequent
	// mappings for a reserved graph without applying them or requiring their
	// contents to be valid workflow configs.
	first := doc.Content[0]
	for {
		if modulegraph.Present(doc.Content[0]) {
			return errModuleGraph
		}
		// Keep the original behavior for unparseable trailing input.
		if err := dec.Decode(&doc); err != nil {
			break
		}
	}
	return first.Decode(cfg)
}

// Merge helpers without error returns must never turn a refused config into
// an executable one. No attempt is made to combine or rewrite graph edges.
func (cfg *WorkflowConfig) retainModuleGraph(other *WorkflowConfig) {
	if cfg.ModuleGraph == nil {
		cfg.ModuleGraph = other.ModuleGraph
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
	"gopkg.in/yaml.v3"
)

type responseContractFlag struct {
	path string
	seen bool
}

func (f *responseContractFlag) String() string { return f.path }

func (f *responseContractFlag) Set(path string) error {
	if f.seen || strings.TrimSpace(path) == "" {
		return fmt.Errorf("response-contract must be supplied once with a nonempty file path")
	}
	f.path, f.seen = path, true
	return nil
}

// beforeAuthoredOutputPublish is an optional test hook invoked after contract
// validation and encoding and right before authored output publication.
var beforeAuthoredOutputPublish func(outputPath string) error

func applyResponseContractFileWithInfo(spec *module.OpenAPISpec, cfg *config.WorkflowConfig, path, output string) (os.FileInfo, error) {
	data, info, err := module.ReadOpenAPIResponseContractFile(path)
	if err != nil {
		return nil, err
	}
	if output != "" {
		if err := module.ValidateOpenAPIResponseContractOutputPath(info, output); err != nil {
			return nil, err
		}
	}
	if err := module.ApplyOpenAPIResponseContract(spec, cfg, data); err != nil {
		return nil, err
	}
	return info, nil
}

func applyResponseContract(spec *module.OpenAPISpec, cfg *config.WorkflowConfig, data []byte) error {
	return module.ApplyOpenAPIResponseContract(spec, cfg, data)
}

func encodeOpenAPISpec(spec *module.OpenAPISpec, format string) ([]byte, error) {
	var buf bytes.Buffer
	switch strings.ToLower(format) {
	case "yaml", "yml":
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(spec); err != nil {
			return nil, fmt.Errorf("failed to encode spec as YAML: %w", err)
		}
		if err := enc.Close(); err != nil {
			return nil, fmt.Errorf("failed to encode spec as YAML: %w", err)
		}
	case "json", "":
		enc := json.NewEncoder(&buf)
		enc.SetIndent("", "  ")
		if err := enc.Encode(spec); err != nil {
			return nil, fmt.Errorf("failed to encode spec as JSON: %w", err)
		}
	default:
		return nil, fmt.Errorf("unsupported format %q: use json or yaml", format)
	}
	return buf.Bytes(), nil
}

// publishAuthoredOpenAPIOutput writes encoded bytes via a private (0600,
// subject to process umask) sibling temporary file and atomic rename while
// verifying immediately before rename that outputPath does not alias the
// authored contract file identified by contractInfo. Preserving the private
// temporary file mode ensures authored output never widens permissions on an
// existing file or ignores a restrictive process umask. Because rename replaces
// the directory entry rather than truncating or following an existing symlink
// or hardlink inode, the authored contract cannot be clobbered even under
// concurrent path replacement.
func publishAuthoredOpenAPIOutput(outputPath string, encoded []byte, contractInfo os.FileInfo) error {
	dir := filepath.Dir(outputPath)
	tmp, err := os.CreateTemp(dir, ".wfctl-openapi-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create output file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write output file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to sync output file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close output file: %w", err)
	}
	if beforeAuthoredOutputPublish != nil {
		if err := beforeAuthoredOutputPublish(outputPath); err != nil {
			return err
		}
	}
	if err := module.ValidateOpenAPIResponseContractOutputPath(contractInfo, outputPath); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, outputPath); err != nil {
		return fmt.Errorf("failed to publish output file: %w", err)
	}
	cleanup = false
	return nil
}

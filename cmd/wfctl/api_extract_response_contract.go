package main

import (
	"fmt"
	"strings"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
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

func applyResponseContractFile(spec *module.OpenAPISpec, cfg *config.WorkflowConfig, path, output string) error {
	return module.ApplyOpenAPIResponseContractFile(spec, cfg, path, output)
}

func applyResponseContract(spec *module.OpenAPISpec, cfg *config.WorkflowConfig, data []byte) error {
	return module.ApplyOpenAPIResponseContract(spec, cfg, data)
}

package mcp

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The in-process MCP preview must remain usable by consumers with independent
// dependency graphs. A preview renderer must not drag in a writer-only linter.
func TestPreviewDependencyBoundary(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "list", "-mod=readonly", "-deps", ".")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("list MCP dependencies: %v\n%s", err, out)
	}
	for _, dependency := range strings.Fields(string(out)) {
		if dependency == "github.com/GoCodeAlone/workflow/cigen" ||
			dependency == "github.com/rhysd/actionlint" ||
			strings.HasPrefix(dependency, "github.com/rhysd/actionlint/") {
			t.Errorf("MCP preview depends on writer-only package %q", dependency)
		}
	}
}

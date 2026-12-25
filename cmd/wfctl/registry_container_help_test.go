package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRegistryContainerUsageExplainsRetentionRefusal(t *testing.T) {
	var out bytes.Buffer
	err := registryContainerUsageTo(&out)
	if err == nil || err.Error() != "missing or unknown subcommand" {
		t.Fatalf("usage error = %v, want existing missing-subcommand error", err)
	}
	for _, want := range []string{
		"DOCR and GHCR refuse configured retention",
		"including --dry-run",
		"without retention, those providers remain a no-op",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("usage omits retention safety statement %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "Garbage-collect and prune old tags") {
		t.Error("usage still advertises disabled garbage collection")
	}
}

//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Explicit completion is required for selected external record-mode plugins.
func TestPipelineRecordHostCompletionStdout(t *testing.T) {
	root := pipelineRecordHostTempDir(t)
	binary := filepath.Join(root, "wfctl")
	buildPipelineRecordHostBinary(t, binary, ".")
	pluginDir := filepath.Join(root, "plugins")
	installed := filepath.Join(pluginDir, "record-fixture")
	if err := os.MkdirAll(installed, 0700); err != nil {
		t.Fatal(err)
	}
	buildPipelineRecordHostBinary(t, filepath.Join(installed, "record-fixture"), "./testdata/pipeline-record/plugin")
	manifest, err := os.ReadFile("testdata/pipeline-record/plugin/plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installed, "plugin.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	configurePipelineRecordHostDocker(t, root)
	for _, mode := range []string{"stdout", "stdout-overflow"} {
		t.Run(mode, func(t *testing.T) {
			caseRoot := pipelineRecordHostTempDir(t)
			t.Setenv("XDG_STATE_HOME", filepath.Join(caseRoot, "state"))
			auditPath := filepath.Join(caseRoot, "sdk-execution.jsonl")
			stdout, stderr, runErr := runPipelineRecordHost(t, binary, "testdata/pipeline-record/external.yaml", pluginDir,
				"--plugin-output-completion", "--var", "mode="+mode, "--var", "audit_path="+auditPath,
				"--input", `{"marker":"fixture-input-canary"}`)
			_ = readPipelineRecordHostAudit(t, auditPath, mode, stdout, stderr)
			assertPipelineRecordHostError(t, stdout, stderr, runErr, "quarantine")
			assertPipelineRecordHostJournalEmpty(t, caseRoot)
		})
	}
}

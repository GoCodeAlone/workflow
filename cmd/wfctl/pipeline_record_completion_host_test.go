//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestPipelineRecordHostCompletion(t *testing.T) {
	root := pipelineRecordHostTempDir(t)
	binary := filepath.Join(root, "wfctl")
	buildPipelineRecordHostBinary(t, binary, ".")
	for _, name := range []string{"late-benign-stderr", "legacy-capability-refusal", "unreleased-producer-refusal"} {
		legacy := name == "legacy-capability-refusal"
		unreleased := name == "unreleased-producer-refusal"
		t.Run(name, func(t *testing.T) {
			caseRoot := pipelineRecordHostTempDir(t)
			pluginDir := filepath.Join(caseRoot, "plugins")
			installed := filepath.Join(pluginDir, "record-fixture")
			if err := os.MkdirAll(installed, 0700); err != nil {
				t.Fatal(err)
			}
			target := "./testdata/pipeline-record/plugin"
			if legacy {
				target = "./testdata/pipeline-record/legacy-plugin"
			}
			buildPipelineRecordHostBinary(t, filepath.Join(installed, "record-fixture"), target)
			t.Setenv("XDG_STATE_HOME", filepath.Join(caseRoot, "state"))
			manifest, err := os.ReadFile("testdata/pipeline-record/plugin/plugin.json")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(installed, "plugin.json"), manifest, 0600); err != nil {
				t.Fatal(err)
			}
			// Build fixtures before installing the synthetic HOME, which also
			// changes Go's default GOPATH and module-cache location.
			configurePipelineRecordHostDocker(t, caseRoot)
			auditPath := filepath.Join(caseRoot, "completion")
			startupPath := filepath.Join(caseRoot, "legacy-startup.jsonl")
			if legacy {
				t.Setenv("WFCTL_RECORD_FIXTURE_STARTUP", startupPath)
			}
			config := filepath.Join(caseRoot, "completion.yaml")
			const source = "modules: []\npipelines:\n  selected:\n    steps:\n      - name: arm\n        type: step.record_fixture\n        config:\n          mode: completion-arm\n          audit_path: '{{ .audit_path }}'\n      - name: result\n        type: step.record_fixture\n        config:\n          mode: completion-finish\n          audit_path: '{{ .audit_path }}'\n"
			configSource := source
			if unreleased {
				configSource = "modules: []\npipelines:\n  selected:\n    steps:\n      - name: arm\n        type: step.record_fixture\n        config:\n          mode: completion-arm\n          audit_path: '{{ .audit_path }}'\n      - name: result\n        type: step.set\n        config:\n          values:\n            ready: true\n"
			}
			if err := os.WriteFile(config, []byte(configSource), 0600); err != nil {
				t.Fatal(err)
			}
			stdout, stderr, runErr := runPipelineRecordHost(t, binary, config, pluginDir,
				"--plugin-output-completion", "--var", "audit_path="+auditPath)
			if legacy || unreleased {
				assertPipelineRecordHostError(t, stdout, stderr, runErr, "pipeline_failed")
				if legacy {
					readPipelineRecordHostAudit(t, startupPath, "startup", stdout, stderr)
					assertExternalCompletionAbsent(t, auditPath+".legacy-executed")
				}
				if _, err := os.Stat(auditPath + ".producer"); !os.IsNotExist(err) {
					t.Fatal("unqualified producer emitted a completed write")
				}
			} else {
				if runErr != nil || string(stdout) != "SDK_RECORD_V1 {\"ready\":true,\"source\":\"real-sdk-completion\"}\n" {
					t.Fatalf("sealed recording did not succeed: %v\nstdout=%s\nstderr=%s", runErr, stdout, stderr)
				}
				wrote := readPipelineRecordHostAudit(t, auditPath+".producer", "completion-producer-wrote", stdout, stderr)
				if wrote.Data["bytes"] != strconv.Itoa(len("fixture-record-completion-stderr\n")) {
					t.Fatal("producer did not complete its exact benign write")
				}
			}
			assertPipelineRecordHostJournalEmpty(t, caseRoot)
		})
	}
}

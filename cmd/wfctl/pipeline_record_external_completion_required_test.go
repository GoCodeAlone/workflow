//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/config"
)

// Test the selected installed closure, not every manifest in the plugin dir.
// The same real provider and manifest exercise both the refused legacy requests
// and the explicit completion positive. No provider/daemon network is needed.
func TestPipelineRecordHostExternalCompletionRequired(t *testing.T) {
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
	t.Setenv(pipelineRecordDiagnosticEnv, "1")

	for _, configName := range []string{"external.yaml", "workflow-call.yaml"} {
		t.Run(strings.TrimSuffix(configName, ".yaml"), func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				flag  string
				allow bool
			}{
				{name: "explicit-true", flag: "--plugin-output-completion=true", allow: true},
				{name: "omitted"},
				{name: "explicit-false", flag: "--plugin-output-completion=false"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					caseRoot := pipelineRecordHostTempDir(t)
					journal, before := prepareExternalCompletionJournal(t, caseRoot)
					startup := filepath.Join(caseRoot, "startup.jsonl")
					audit := filepath.Join(caseRoot, "execute.jsonl")
					t.Setenv("WFCTL_RECORD_FIXTURE_STARTUP", startup)
					args := []string{"--var", "mode=success", "--var", "audit_path=" + audit, "--input", `{"marker":"fixture-input-canary"}`}
					if tc.flag != "" {
						args = append(args, tc.flag)
					}
					out, stderr, runErr := runPipelineRecordHost(t, binary, filepath.Join("testdata/pipeline-record", configName), pluginDir, args...)
					if tc.allow || runErr == nil {
						// In the historical implementation a legacy request really
						// succeeds. Check its exact wire result and actual execution
						// before naming that substantive policy regression.
						start := readPipelineRecordHostAudit(t, startup, "startup", out, stderr)
						execution := readPipelineRecordHostAudit(t, audit, "success", out, stderr)
						if start.PID != execution.PID {
							t.Fatal("startup and execution were not the same SDK subprocess")
						}
						want, err := json.Marshal(map[string]any{
							"source": "real-sdk", "echo": "fixture-input-canary", "prior": "host-prepared", "config": "host-prepared",
							"process_id": execution.PID, "private_descriptors_closed": true, "detail": map[string]any{"z": "last", "a": "first"},
						})
						if err != nil || runErr != nil || string(out) != "SDK_RECORD_V1 "+string(want)+"\n" {
							t.Fatalf("real external completion control did not produce the canonical result: error=%v stdout=%s stderr=%s", runErr, out, stderr)
						}
						if _, status := safePipelineRecordDiagnostic(stderr); status != "missing" {
							t.Fatalf("success unexpectedly emitted the failure-only diagnostic: %s", status)
						}
						assertExternalCompletionJournal(t, journal, before, true)
						if !tc.allow {
							t.Fatal("unopted selected external record succeeded after actual SDK startup, execution and journal mutation")
						}
						return
					}
					assertPipelineRecordHostError(t, out, stderr, runErr, "pipeline_failed")
					report, status := safePipelineRecordDiagnostic(stderr)
					if status != "present" || report.Phase != "plugin_completion_required" || report.ChildObserved || report.ChildExit != -1 || report.ChildSignal != 0 ||
						report.Cleanup != "not_started" || report.Operation != "unknown" || report.Cancelled || report.Deadline {
						t.Fatalf("external record was not refused at the completion preflight: status=%s report=%+v", status, report)
					}
					assertExternalCompletionAbsent(t, startup, audit)
					assertExternalCompletionJournal(t, journal, before, false)
				})
			}
		})
	}
	t.Run("nested-foreach", func(t *testing.T) {
		const poolName = "foreach-completion-pool"
		const marker = "fixture-input-canary:" + poolName
		pool := []string{"participant-0", "participant-1"}
		input, err := json.Marshal(map[string]any{"marker": marker, "pool_name": poolName, "pool": pool})
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name, flag string
			allow      bool
		}{
			{"explicit-true", "--plugin-output-completion=true", true},
			{"omitted", "", false},
			{"explicit-false", "--plugin-output-completion=false", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				caseRoot := pipelineRecordHostTempDir(t)
				journal, before := prepareExternalCompletionJournal(t, caseRoot)
				startup := filepath.Join(caseRoot, "startup.jsonl")
				audit := filepath.Join(caseRoot, "execute.jsonl")
				t.Setenv("WFCTL_RECORD_FIXTURE_STARTUP", startup)
				args := []string{"--var", "audit_path=" + audit, "--input", string(input)}
				if tc.flag != "" {
					args = append(args, tc.flag)
				}
				out, stderr, runErr := runPipelineRecordHost(t, binary, "testdata/pipeline-record/foreach.yaml", pluginDir, args...)
				if tc.allow || runErr == nil {
					start := readPipelineRecordHostAudit(t, startup, "startup", out, stderr)
					audits := readPipelineRecordHostAudits(t, audit, out, stderr)
					slices.SortFunc(audits, func(a, b pipelineRecordHostAudit) int { return strings.Compare(a.Data["ordinal"], b.Data["ordinal"]) })
					wantAudits, wantOutput := pipelineRecordHostCompositeExpectations(t, "foreach", poolName, marker, pool)
					if len(audits) != len(wantAudits) {
						t.Fatalf("wrong number of real nested SDK calls: %d", len(audits))
					}
					for i, call := range audits {
						if call.PID != start.PID || call.Mode != wantAudits[i].Mode || !reflect.DeepEqual(call.Data, wantAudits[i].Data) {
							t.Fatalf("wrong nested SDK call: %+v", call)
						}
					}
					want, err := json.Marshal(wantOutput)
					if err != nil || runErr != nil || string(out) != "SDK_RECORD_V1 "+string(want)+"\n" {
						t.Fatalf("nested external record did not produce exact result: %v stdout=%s stderr=%s", runErr, out, stderr)
					}
					assertExternalCompletionJournal(t, journal, before, true)
					if !tc.allow {
						t.Fatal("unopted nested external record succeeded after actual SDK startup, execution and journal mutation")
					}
					return
				}
				assertPipelineRecordHostError(t, out, stderr, runErr, "pipeline_failed")
				report, status := safePipelineRecordDiagnostic(stderr)
				if status != "present" || report.Phase != "plugin_completion_required" || report.ChildObserved || report.ChildExit != -1 || report.ChildSignal != 0 ||
					report.Cleanup != "not_started" || report.Operation != "unknown" || report.Cancelled || report.Deadline {
					t.Fatalf("nested external record not refused at preflight: status=%s report=%+v", status, report)
				}
				assertExternalCompletionAbsent(t, startup, audit)
				assertExternalCompletionJournal(t, journal, before, false)
			})
		}
	})
	t.Run("private-execute-boundary", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			allow bool
		}{
			{"explicit-true", true},
			{"unopted", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				caseRoot := pipelineRecordHostTempDir(t)
				startup := filepath.Join(caseRoot, "startup.jsonl")
				audit := filepath.Join(caseRoot, "execute.jsonl")
				t.Setenv("WFCTL_RECORD_FIXTURE_STARTUP", startup)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				cfg, err := config.LoadFromFile("testdata/pipeline-record/external.yaml")
				if err != nil {
					t.Fatal(err)
				}
				// Exercise the same executePipelineRecord entrypoint called
				// by the private child after decoding its request, without
				// relying on the parent's rejection or starting a daemon.
				got := executePipelineRecord(ctx, pipelineRecordRequest{
					Config: cfg, Pipeline: "selected", ResultStep: "result", PluginDir: pluginDir,
					Input:                map[string]any{"mode": "success", "audit_path": audit, "marker": "fixture-input-canary"},
					CompletePluginOutput: tc.allow,
				})
				if ctx.Err() != nil {
					t.Fatalf("private backend exceeded its deadline: %v", ctx.Err())
				}
				if tc.allow || got["status"] == "ok" {
					start := readPipelineRecordHostAudit(t, startup, "startup", nil, nil)
					execution := readPipelineRecordHostAudit(t, audit, "success", nil, nil)
					want := map[string]any{"status": "ok", "output": map[string]any{
						"source": "real-sdk", "echo": "fixture-input-canary", "prior": "host-prepared", "config": "host-prepared",
						"process_id": execution.PID, "private_descriptors_closed": true, "detail": map[string]any{"z": "last", "a": "first"},
					}}
					if start.PID != execution.PID || !reflect.DeepEqual(got, want) {
						t.Fatalf("private execute did not return actual SDK result: %+v", got)
					}
					if !tc.allow {
						t.Fatal("unopted private backend reached actual SDK execution")
					}
					return
				}
				if !reflect.DeepEqual(got, map[string]any{"status": "error", "code": "pipeline_failed"}) {
					t.Fatalf("unexpected private preflight refusal: %+v", got)
				}
				assertExternalCompletionAbsent(t, startup, audit)
			})
		}
	})
	t.Run("unrelated-installed-builtin", func(t *testing.T) {
		caseRoot := pipelineRecordHostTempDir(t)
		journal, before := prepareExternalCompletionJournal(t, caseRoot)
		startup := filepath.Join(caseRoot, "startup.jsonl")
		t.Setenv("WFCTL_RECORD_FIXTURE_STARTUP", startup)
		out, stderr, runErr := runPipelineRecordHost(t, binary, "testdata/pipeline-record/builtin.yaml", pluginDir)
		if runErr != nil || string(out) != "SDK_RECORD_V1 {\"ready\":true,\"source\":\"builtin\"}\n" {
			t.Fatalf("unrelated installed plugin changed builtin-only record: error=%v stdout=%s stderr=%s", runErr, out, stderr)
		}
		assertExternalCompletionAbsent(t, startup)
		assertExternalCompletionJournal(t, journal, before, true)
	})
	runHuman := func(t *testing.T, outputArgs ...string) {
		t.Helper()
		caseRoot := pipelineRecordHostTempDir(t)
		t.Setenv("XDG_STATE_HOME", filepath.Join(caseRoot, "state"))
		startup := filepath.Join(caseRoot, "startup.jsonl")
		audit := filepath.Join(caseRoot, "execute.jsonl")
		t.Setenv("WFCTL_RECORD_FIXTURE_STARTUP", startup)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		args := []string{"pipeline", "run", "-c", "testdata/pipeline-record/external.yaml",
			"-p", "selected", "--plugin-dir", pluginDir}
		args = append(args, outputArgs...)
		args = append(args,
			"--var", "mode=success", "--var", "audit_path="+audit, "--input", `{"marker":"fixture-input-canary"}`)
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 15 * time.Second
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		runErr := cmd.Run()
		if ctx.Err() != nil {
			t.Fatalf("human control exceeded deadline: %v", ctx.Err())
		}
		start := readPipelineRecordHostAudit(t, startup, "startup", out.Bytes(), stderr.Bytes())
		execution := readPipelineRecordHostAudit(t, audit, "success", out.Bytes(), stderr.Bytes())
		if runErr != nil || start.PID != execution.PID || !strings.Contains(out.String(), "Pipeline completed successfully") {
			t.Fatalf("legacy human external control did not complete: error=%v stdout=%s stderr=%s", runErr, out.String(), stderr.String())
		}
		assertExternalCompletionAbsent(t, filepath.Join(caseRoot, "state", "wfctl", "pipeline-cleanup"))
	}
	t.Run("human-legacy-selected-external", func(t *testing.T) {
		runHuman(t, "--output", "human")
	})
	t.Run("omitted-output-selected-external", func(t *testing.T) {
		runHuman(t)
	})
}

// Seed the actual cleanup directory and lock via the real state opener. A
// historical mtime observes create/rename/delete of any journal or pending
// record in this owned directory even after normal cleanup removes the file.
func prepareExternalCompletionJournal(t *testing.T, root string) (string, os.FileInfo) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	journal, err := pipelineCleanupRoot()
	if err != nil {
		t.Fatal(err)
	}
	s, err := openPipelineCleanupState(journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	sentinel := time.Unix(946684800, 0)
	if err := os.Chtimes(journal, sentinel, sentinel); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(journal)
	if err != nil || !info.ModTime().Equal(sentinel) {
		t.Fatalf("journal observation setup failed: %v", err)
	}
	return journal, info
}

func assertExternalCompletionJournal(t *testing.T, path string, before os.FileInfo, changed bool) {
	t.Helper()
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || (!before.ModTime().Equal(after.ModTime())) != changed {
		t.Fatalf("cleanup journal directory mutation = %t was not established: %v", changed, err)
	}
	entries, err := os.ReadDir(path)
	if err != nil || len(entries) != 1 || entries[0].Name() != "lock" || !entries[0].Type().IsRegular() {
		t.Fatalf("cleanup journal did not retain exactly the original lock: %v entries=%v", err, entries)
	}
}

func assertExternalCompletionAbsent(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected startup, execution or journal path: %s error=%v", filepath.Base(path), err)
		}
	}
}

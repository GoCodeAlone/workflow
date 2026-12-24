package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditReleaseWorkflowFindsManualInstall(t *testing.T) {
	content := staleReleaseWorkflowFixture()
	_, findings, changed := auditReleaseWorkflow(content, false)
	if changed {
		t.Fatal("audit without fix should not change content")
	}
	assertReleaseWorkflowFinding(t, findings, "manual-wfctl-install")
	assertReleaseWorkflowFinding(t, findings, "missing-setup-wfctl")
}

func TestAuditReleaseWorkflowFixesManualInstall(t *testing.T) {
	content := staleReleaseWorkflowFixture()
	updated, findings, changed := auditReleaseWorkflow(content, true)
	if len(findings) == 0 {
		t.Fatal("expected findings")
	}
	if !changed {
		t.Fatal("expected fixed content to change")
	}
	for _, forbidden := range []string{
		"workflow/releases/download/v0.63.2",
		"Install wfctl v0.63.2",
		"runner.temp }}/wfctl-bin/wfctl",
	} {
		if strings.Contains(updated, forbidden) {
			t.Fatalf("fixed workflow still contains %q:\n%s", forbidden, updated)
		}
	}
	if !strings.Contains(updated, "uses: "+githubActionsSetupWfctlRef) {
		t.Fatalf("fixed workflow missing pinned setup-wfctl action:\n%s", updated)
	}
	if !strings.Contains(updated, "run: wfctl plugin validate-contract --for-publish --tag ${{ github.ref_name }} .") {
		t.Fatalf("fixed workflow missing wfctl validation command:\n%s", updated)
	}
}

func TestAuditReleaseWorkflowFixesManualInstallWithoutVersionSuffix(t *testing.T) {
	content := strings.Replace(staleReleaseWorkflowFixture(), "Install wfctl v0.63.2", "Install wfctl", 1)
	updated, findings, changed := auditReleaseWorkflow(content, true)
	assertReleaseWorkflowFinding(t, findings, "manual-wfctl-install")
	if !changed {
		t.Fatal("expected fixed content to change")
	}
	if strings.Contains(updated, "Install wfctl") || strings.Contains(updated, "workflow/releases/download/v0.63.2") {
		t.Fatalf("fixed workflow kept stale install block:\n%s", updated)
	}
	if remaining := releaseWorkflowFindings(updated); len(remaining) != 0 {
		t.Fatalf("fixed workflow still has findings: %#v\n%s", remaining, updated)
	}
}

func TestAuditReleaseWorkflowNormalizesSetupAction(t *testing.T) {
	content := `name: Release
jobs:
  release:
    steps:
      - uses: GoCodeAlone/setup-wfctl@v1
        with: { version: v0.61.0 }
      - run: wfctl plugin validate-contract --for-publish --tag "${{ github.ref_name }}" .
`
	updated, findings, changed := auditReleaseWorkflow(content, true)
	assertReleaseWorkflowFinding(t, findings, "unpinned-setup-wfctl")
	assertReleaseWorkflowFinding(t, findings, "pinned-wfctl-version")
	if !changed {
		t.Fatal("expected fixed content to change")
	}
	if !strings.Contains(updated, githubActionsSetupWfctlRef) {
		t.Fatalf("fixed workflow missing pinned action:\n%s", updated)
	}
	if strings.Contains(updated, "version: v0.61.0") {
		t.Fatalf("fixed workflow kept stale version:\n%s", updated)
	}
}

func TestNormalizeSetupWfctlActionVersionCommentIsIdempotent(t *testing.T) {
	const prefix = "      - uses: "
	const old = "GoCodeAlone/setup-wfctl@526e23ee7d3cae9ba8ba09d87090879e04c7aab2"
	for _, tc := range []struct {
		name, input, suffix, newline string
	}{
		{"mutable", "GoCodeAlone/setup-wfctl@v1", "", "\n"},
		{"major", old + " # v1", "", "\n"},
		{"semver", old + " # v1.1.3", "", "\n"},
		{"annotated-prerelease", old + " # v1.2.3-rc.1+build", "", "\n"},
		{"current", githubActionsSetupWfctlRef, "", "\n"},
		{"custom-comment", old + " # pinned for compatibility", " # pinned for compatibility", "\n"},
		{"version-note", old + " # v1.1.3 retained", " retained", "\n"},
		{"crlf", old + " # v1.1.3", "", "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			with := "        with:" + tc.newline + "          version: v0.57.4" + tc.newline
			want := prefix + githubActionsSetupWfctlRef + tc.suffix + tc.newline + with
			got := normalizeSetupWfctlAction(prefix + tc.input + tc.newline + with)
			if got != want {
				t.Fatalf("normalized = %q, want %q", got, want)
			}
			if again := normalizeSetupWfctlAction(got); again != got {
				t.Fatalf("normalization not idempotent: %q -> %q", got, again)
			}
		})
	}
}

func TestAuditReleaseWorkflowDoesNotRewriteUnrelatedVersionInputs(t *testing.T) {
	content := `name: Release
jobs:
  release:
    steps:
      - uses: GoCodeAlone/setup-wfctl@v1
      - uses: example/tool-action@v1
        with:
          version: v2.3.4
      - run: wfctl plugin validate-contract --for-publish --tag "${{ github.ref_name }}" .
`
	updated, findings, changed := auditReleaseWorkflow(content, true)
	assertReleaseWorkflowFinding(t, findings, "unpinned-setup-wfctl")
	if !changed {
		t.Fatal("expected setup-wfctl ref to change")
	}
	if !strings.Contains(updated, "version: v2.3.4") {
		t.Fatalf("unrelated version input was rewritten:\n%s", updated)
	}
	if strings.Contains(updated, "GoCodeAlone/setup-wfctl@v1") {
		t.Fatalf("setup-wfctl ref was not normalized:\n%s", updated)
	}
}

func TestRunPluginReleaseWorkflowFixWritesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "release.yml")
	if err := os.WriteFile(path, []byte(staleReleaseWorkflowFixture()), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	if err := runPluginReleaseWorkflow([]string{"--path", path}); err == nil {
		t.Fatal("expected audit without --fix to fail")
	}
	if err := runPluginReleaseWorkflow([]string{"--path", path, "--fix"}); err != nil {
		t.Fatalf("runPluginReleaseWorkflow --fix: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixed workflow: %v", err)
	}
	if !strings.Contains(string(data), githubActionsSetupWfctlRef) {
		t.Fatalf("fixed file missing setup-wfctl action:\n%s", data)
	}
}

func assertReleaseWorkflowFinding(t *testing.T, findings []releaseWorkflowFinding, code string) {
	t.Helper()
	for _, finding := range findings {
		if finding.Code == code {
			return
		}
	}
	t.Fatalf("finding %q not found in %#v", code, findings)
}

func staleReleaseWorkflowFixture() string {
	return `name: Release
jobs:
  release:
    steps:
      - uses: actions/checkout@v6
      - name: Install wfctl v0.63.2
        run: |
          mkdir -p "${RUNNER_TEMP}/wfctl-bin"
          curl -sSfL -H "Authorization: token ${{ secrets.GITHUB_TOKEN }}" \
            -o "${RUNNER_TEMP}/wfctl-bin/wfctl" \
            "https://github.com/GoCodeAlone/workflow/releases/download/v0.63.2/wfctl-linux-amd64"
          chmod +x "${RUNNER_TEMP}/wfctl-bin/wfctl"
      - name: Validate plugin contract for publish (pre-build)
        run: "${{ runner.temp }}/wfctl-bin/wfctl plugin validate-contract --for-publish --tag ${{ github.ref_name }} ."
      - uses: goreleaser/goreleaser-action@v7
`
}

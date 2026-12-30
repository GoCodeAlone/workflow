# Agent Instructions

- Read `docs/AGENT_GUIDE.md` and `docs/REPO_LAYOUT.md` before broad changes.
- Apply the [architecture and evidence boundary](docs/AGENT_GUIDE.md#architecture-and-evidence-boundary)
  at intake and review for every task; record the applicable boundary or N/A.
  No environment-specific product code or hardcoded runtime identities; use
  typed, validated declarative configuration and infrastructure inputs.
- Use `GOWORK=off` for Go commands in this multi-repo workspace.
- Keep committed examples under `example/`; do not add root `examples/`,
  `test-*`, or scratch app directories.
- Do not revert unrelated user changes. Use clean worktrees for larger tasks.
- Update docs and tests with behavior, CLI, config, or layout changes.

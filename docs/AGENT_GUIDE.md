# Agent Guide

Use this guide for agent-specific operating rules. Keep root agent files short
and link here instead of duplicating long instructions.

## Commands

When this repo is checked out under a parent `go.work`, prefix Go commands with
`GOWORK=off` so tests resolve against this repository's `go.mod`.

```sh
GOWORK=off go test ./...
GOWORK=off go test ./cmd/wfctl -run TestName -count=1
GOWORK=off golangci-lint run
make build-wfctl
make build-examples
make test-configs
```

For UI work:

```sh
cd ui
npm ci
npm test -- --run
npm run dev
```

## Working Rules

- Inspect local `AGENTS.md`, `CLAUDE.md`, README, and relevant docs before
  changing a repo.
- Use clean worktrees for broad or release-bound changes when the primary
  checkout is dirty.
- Do not revert unrelated user changes.
- Prefer focused tests first, then broaden based on blast radius.
- For shared Go/YAML/CLI/plugin contracts, reuse one case suite and invoke each
  actual supported boundary; see [unified behavioral contract tests](testing.md#unified-behavioral-contract-tests).
- Keep examples in `example/`; see `docs/REPO_LAYOUT.md`.
- Update docs when behavior, commands, config shape, or repo layout changes.

## Common Change Points

| Change | Usual updates |
|--------|---------------|
| New module type | `module/` or plugin implementation, schema metadata, example YAML, docs. |
| New pipeline step | Step implementation, plugin registration, tests, docs. |
| New wfctl command | `cmd/wfctl/`, `docs/WFCTL.md`, usage text, tests. |
| Config format change | `config/`, schema/validation tests, docs. |
| CI generation change | `cigen/`, `cmd/wfctl/ci*.go`, `docs/WFCTL.md`, and possibly `workflow-plugin-ci-generator`. |

## Plugin Boundary

Workflow is plugin-first, but not every extension point should be moved out of
core immediately. Core keeps bootstrap-critical CLI behavior and shared
contracts; external plugins own provider-specific runtime integrations. For CI
generation, see `decisions/0045-ci-generation-boundary.md`. For native
provider job execution, keep the shared `IaCProviderRunner` contract in core and
implement cloud-specific runners in provider plugins.

## Architecture and evidence boundary

These rules apply to Workflow and its plugin/contract repositories. Review the
architecture at intake and review of every task, proportionally to its scope:
record the owner/boundary or N/A with a reason if there is no architecture
effect (for example documentation, triage, or read-only work). This does not
require new runtime tests or approval for tasks without an affected contract.
Read the owning repository's specification, ADRs, release constraints and
actual pinned dependency contracts before modifying an integration.

- Identify the owning component, existing typed interface/registration path,
  consumers and excluded responsibilities before changing source. Keep
  orchestration/shared contracts in the host and provider-specific API,
  credential use, execution and result mapping inside the provider adapter.
  The host retains authorization, canonical state/mutation and trust policy;
  shared contract libraries hold portable types/validators, not host or
  provider business logic. Never copy an owning contract or create a parallel
  implementation merely to unblock a consumer.
- Go-first, reuse existing framework, native IDL, typed interfaces, plugin
  manifests and wfctl integration. Add a provider or workload through supported
  discovery/registration and declared capabilities without a core rebuild
  where the extension point exists. If it does not, identify and review the
  smallest generic contract change and compatibility path before relying on
  it. Do not add vendor-specific branching to generic product logic.
- Never add environment-, customer-, deployment-, runner- or host-specific
  behavior or hardcoded operational identities anywhere in production/product
  code, including adapters in environment-named directories such as
  deploy/staging. Put scoped settings in typed, validated declarative
  per-environment configuration and infrastructure inputs. Generic OS/platform
  implementations and vendor API/protocol adapters remain legitimate and
  reusable; synthetic test fixtures may use fixed synthetic identities.
  Do not infer authority from labels. No temporary code exceptions, even for
  urgent operations or pilots. Existing violations are explicit removal debt
  with an owner and next action, not precedent for new changes.
- Exercise actual registered entrypoints: matched positive behavior; a
  meaningful rejection of an unregistered/unauthorized or mismatched capability
  with no side effects; and a second implementation using the same contract without core source
  changes when claiming extensibility. A synthetic fixture demonstrates
  registration mechanics only; actual multi-provider qualification requires
  evidence from the real second provider. Test
  compatibility, state transitions and recovery according to the existing
  [testing guide](testing.md). A static import check or mock-only unit test
  is not a successful end-to-end registration or provider qualification.
- Independently review the exact changed source for ownership, API/IDL
  compatibility, auth/trust, dependency direction, no vendor leakage into
  generic code, no environment-specific product logic or hardcoded runtime
  identities, and effective negative tests. Record exact
  commit/tree, evidence, unrun gates and any blocker. Follow normal CI and
  repository review/merge protections; neither a successful pilot nor a
  test-only fixture authorizes an architecture shortcut or production effect.


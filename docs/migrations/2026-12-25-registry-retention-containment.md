# DOCR/GHCR retention safety containment

Applies to the first Workflow release containing the fail-closed registry
retention change (planned next minor release; final release version is assigned
by the release process). This is an intentional behavior incompatibility, not a
new retention engine.

## Behavior change

- `wfctl registry prune` rejects any configured DigitalOcean (`do`)
  or GitHub Container Registry (`github` / `ghcr`) retention, including
  empty blocks, zero limits and `--dry-run`. Without a retention block,
  these providers remain a no-op. Direct Go provider calls also fail closed.
- The whole selected registry set is checked before dispatch so an unsupported
  retention request cannot partially prune another selected registry.
- `wfctl ci init` refuses a config containing an unsupported retention
  block before writing any generated files. Supported registry retention
  generation and selected provider behavior are unchanged.

The former DOCR registry-wide garbage collection and GHCR whole-version
deletion could remove deployed or rollback images without scoped retention,
recoverability or approval of the exact irreversible action. No bypass flag
or automatic replacement pruning is provided.

## Upgrade checklist

1. Inspect effective `ci.registries` configuration (including imports)
   and generated or customized scheduled workflows. Disable DOCR/GHCR prune
   steps before updating the CLI; an earlier pinned binary can still run
   unsafe deletion.
2. Remove the unsupported `retention` block for these providers. Preserve
   registry paths, login/push credentials, image pins and deployment/rollback
   references. Do **not** delete images as part of this migration.
3. Regenerate CI if needed, review the actual diff, and remove or disable
   obsolete scheduled prune workflows explicitly. The CLI does not modify
   existing generated files when it refuses a config, and regeneration does
   not automatically delete an obsolete schedule.
4. Validate the revised configuration and normal non-pruning CI workflows
   before deployment. If other independently supported registries still
   require retention, retain only their supported schedule or select them
   by name under existing project approval/retention rules.

Do not downgrade or use direct registry garbage collection to bypass the
containment. A future pruning design must prove deployed/rollback digest
preservation, exact deletion approval and recoverability before execution.

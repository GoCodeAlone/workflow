# Locked materialization test contract (#414)

## Scope and existing controls

The proposed operation starts at the detached `config.WfctlLockPlan` returned by
the explicit preflight in `runPluginInstallMode` or `runPluginCIMode`.
Ordinary invocations stay unchanged. There is no strict materialization entry
point, CLI activation, issuer, remote transport or plugin execution in this slice.

`TestMaterializationFixture414` exercises those preflight adapters with fresh
synthetic pairs. Private beta must refuse the entire plan even with a matching
test pin. The two mismatched deliveries check fixture properties only. The
exact pair checks existing extraction and metadata helpers in temporary
directories. The retained alpha hashes and synthetic member inputs supply
expected values independently of delivery and disk readback. Both access
settings use inert byte copies. `TestRetainedArchiveControl414` separately
checks transaction rollback and retry with a beta marker.

## Pending combined operation

1. Require a successful plan from the same invocation. A refused, missing or
   empty plan stops before resolver, byte source, staging or output. Carry its
   ordered selections, identities and explicit platform through both modes.
   Never reread the project for selection, consult host defaults or expand
   dependencies. Keep private releases refused at admission.
2. Check the plan count and all declared compressed sizes before requesting
   bytes. Capture each selection once from retained bytes or an in-memory
   public mock into bounded, exclusively owned buffers. Compare actual lengths
   with the approved decimal sizes and use `verifyChecksum` for each SHA-256.
   Verify the entire set before decoding any archive.
3. Inspect every verified buffer in memory under the limits below. Complete
   all inventories before creating any stage or calling any extractor, even
   for alpha. A failure on beta leaves the entire prior tree unchanged.
   Keep the same immutable buffers from verification through extraction.
   Forbid new source reads, re-encoding and use of mutable caller slices.
4. Extend the staging and verification flow in `plugin_install_locked.go`.
   Its current host selection, per-entry acquisition, warm shortcut and
   three-file `lockedPluginContent` comparison cannot establish this contract.
   Reuse `extractTarGz` on the owned buffers in one fresh sibling stage.
   Skip URL acquisition, executable guessing and manifest synthesis.
   Require exactly the selected directories and full inventory equality,
   including UI and config. Generate `.wfctl-install.json` separately via
   `writeLockfileInstallMetadata`. Require a regular file with exact version,
   source, target, URL and archive digest at both readbacks.
5. Use `commitPluginTransaction` once after complete stage verification.
   Repeat the independent inventory and metadata checks in its final callback
   while backups exist. On error restore every prior selection or report
   incomplete rollback and preserve the backup path. Remove stage leftovers.
   Sequential renames give no atomic visibility to readers or crash recovery.
   Rematerialize warm selections from verified bytes even with matching metadata.

## Prospective archive checks

The inclusive `fixture_limits` in `materialization_cases.json` belong to this
synthetic test contract only. Production budgets and compatibility with real
release archives require a separate decision. Check available capacity before
allocation, copying or expanding. Use overflow-safe accounting per archive
and across all selections. Charge every actual compressed byte and every
decoded byte, including tar headers and padding. Count all tar members,
including directories. Bound the complete member name in UTF-8 bytes and
components, including its root. Reject declared lengths that exceed remaining
capacity and stop at the first excess byte or member without retaining it.
For aggregate rows scale and independently approve both synthetic archives
so alpha fits and beta reaches or exceeds the total while each fits alone.
Capture overruns require observation of the first excess byte. A short read
or a length disagreement within budget proves only the size check.

Require one complete gzip member, a well-formed tar stream with complete
members and end markers, and only zero tar padding after those markers.
Finish bounded gzip readback through checksum, size and EOF even after tar
ends. Check tar header checksums independently. Any unread suffix, additional
gzip member or malformed stream fails.

Require every member under the exact target root from the plan. Accept only
directories and ordinary regular files. Require one canonical relative path
per entry and a unique installed destination after removing the root.
Check implicit parent directories as well as explicit entries. Reject repeated
entries, file/directory conflicts and ambiguous names under Windows alias
or case rules on every host. Reserve the generated receipt path and its
aliases. Reject unsupported or ambiguous representations before writing.

Require the selection's exact executable member and role, plus a single
packaged `plugin.json` with matching identity and version. Record every
directory, regular file, digest and executable status from the verified
archive. Check archive modes on every host and installed executable bits
where POSIX modes are supported. Other hosts cannot attest installed bits.

## Evidence still required

The 17 `cases`, 35 refusal rows in `archive_cases` and nine positive
`limit_controls` are pending. Each positive requires a successful replacement
at the named inclusive limit. These rows add no executions to the 32
fixture controls. Cross each row with both modes,
targets and access settings, subject to its host condition. Observe source
requests (including failed attempts), whole-set byte verification, bounded
inspection, stage creation, extraction, successful candidate renames and
readbacks in order. Compare the captured, inspected and extractor input
lengths and digests for every selection reaching extraction.

A clean final tree alone cannot prove absence of earlier work. Use deterministic
test observations at the real operation and existing transaction ops seam.
Keep a real UI mismatch distinct from an injected error after good readback.
Check prior and unrelated trees against fresh independent snapshots including
types and executable status. Require zero success output on every failure and
retain backups only for incomplete restoration. No combined result is claimed.

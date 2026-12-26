# Org-Wide Native Binary Signing & Release Verification Architecture (inert core)

Date: 2026-12-24
Issue: GoCodeAlone/workspace#322

> [!IMPORTANT]
> **Status:** Design & secret-free untrusted preflight core (inert source milestone). Zero Apple/Azure credentials, certificates, account enrollments, live signings, or publications were performed. Paid Apple Developer membership and Azure Artifact Signing accounts remain **unprovisioned/unverified**.

---

## 1. Active Release Pipeline Inventory

- **`GoCodeAlone/workflow`** (`release.yml`, `pre-release.yml`, `create-release.yml`): `workflow`, `wfctl`, `workflow-lsp-server`, `workflow-sandbox-runner`, `ko` OCI + UI tarballs (`checksums.txt` only).
- **`GoCodeAlone/workflow-compute`** (`build.yml`, `pkg/protocol/updates.go`, `docs/validation/2026-05-15-native-installer-hardening.md`): Ed25519 `SignatureEnvelope` + `NativePackageVerification` schema (`pkg`/`apple-developer-id`/`apple_notarized`, `msi`/`authenticode`). OS signing not wired.
- **Downstream Plugins & Tools:** `workflow-plugin-*` (93 `.goreleaser*`, 45 Windows), `ratchet-cli` (`internal/releaseguard`), `ratchet`, `mission-control-edge` (`actions/attest` + `gh attestation verify` + immutable tag check), `core-dump`. IDE marketplaces (`workflow-jetbrains`, `workflow-vscode`) remain separate.

---

## 2. Two-Phase Authority Split & Separate Custody Digests

1. **Untrusted Secret-Free Public Preflight (`release/signing/cmd/release-sign`; reusable workflow deferred):**
   - Zero vendor secrets, zero protected environments, and zero caller-trusted policy booleans or arbitrary tooling refs. The CLI is untrusted preflight and disabled finalization only; no GitHub workflow, OIDC/attestation authority, native signing or publication is activated by this source milestone.
   - Enforces identical strict target validation (`ValidateTargetID` opaque IDs without `..`, `OSHint == TargetOS`, `TargetArch`, `ValidateFormatSignerCompatibility`, `os.OpenRoot` regular-file copy + verified `PreSignSHA256`) in **both** `disabled` and `required` modes (`disabled` bypasses signing execution only).
   - Separates custody digests cleanly: numeric `InputArtifactID` -> fetched archive zip `InputArchiveDigest` (`extract-zip`) -> canonical sorted `ExtractedInventoryDigest` (`ComputeExtractedInventoryDigest`) -> per-subject `PreSignSHA256` entries matching `actions/attest` subject digests.
   - Uses portable canonical release/archive paths; wrapper archives contain precisely the declared regular member and are re-extracted and byte-checked again before receipt generation. ZIP ingestion hashes and extracts the same open regular archive, rejects duplicate/colliding paths and nonregular entries, and bounds entries (4,096), individual extracted files (512 MiB), and total archive/extracted bytes (2 GiB). No truncated extraction is accepted. Manifest/request JSON is bounded at 4 MiB. Input and final custody use rooted regular-file descriptor checks and bounded reads/hashes; on Unix opens use nonblocking and no-follow flags. Wrapped final assets are hashed and checked for the expected member on the same descriptor, then rehashed. Caller-owned directories must remain quiescent: this is not an atomic publication guarantee against an active privileged writer changing bytes or directory contents.
   - Extraction and each platform output require a new directory below an existing physical parent (resolve OS temporary-directory aliases first); destination writes are rooted and exclusive. The disabled finalizer's existing output base may contain its input request, but all platform output directories and receipt names must be absent before packaging. A failed extraction/platform operation removes only its newly created output; no existing artifacts are overwritten.
2. **Protected Central Private Signing Authority (Separate Protected Infra Milestone):**
   - Owns server-side `AuthorityPolicy` and `CredentialSet`, independently fetches tag SHA + artifact ID/zip + `gh attestation verify` subjects (`FetchedCustodyEvidence`) via `AuthorizeCentralRequest`. The independently fetched typed target manifest path and complete target set with computed per-target digests are mandatory; recompute both aggregate inventories and compare every target metadata field and the exact attested target subject set (manifest attestation is separate). A copied digest cannot authorize a subset or metadata substitution. Runs disjoint per-platform signing (`PackageAndVerifyPlatform`), and finalizes checksums strictly from verified on-disk bytes (`FinalizeReleaseChecksums`).

---

## 3. Activation Prerequisites (Operator Handoff)

- Provision Apple Developer Organization ($99/yr, D-U-N-S, Developer ID App + Installer certs, App Store Connect `.p8`) and Azure Artifact Signing Public Trust + Entra ID federated credential locked solely to `repo:<central-signer-repo>:environment:release-signing` in the central protected environment.
- Design and separately review a reusable workflow and central authority only after this inert core is qualified. Pin the exact approved tooling and vendor action SHAs; stage required workflow policy authority through the normal review lifecycle before activation. No placeholder workflow is included here.

package signing_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/release/signing"
)

func syntheticMachOBinary(arm64 bool) []byte {
	buf := make([]byte, 64)
	binary.LittleEndian.PutUint32(buf[0:4], 0xfeedfacf) // MH_MAGIC_64 LE
	if arm64 {
		binary.LittleEndian.PutUint32(buf[4:8], 0x0100000c)
	} else {
		binary.LittleEndian.PutUint32(buf[4:8], 0x01000007)
	}
	copy(buf[16:], "synthetic-macho-code")
	return buf
}

func syntheticPEBinary(dll bool, arch string) []byte {
	buf := make([]byte, 128)
	buf[0] = 'M'
	buf[1] = 'Z'
	binary.LittleEndian.PutUint32(buf[0x3c:0x40], 0x40)
	copy(buf[0x40:0x44], []byte{'P', 'E', 0x00, 0x00})
	machine := uint16(0x8664)
	if arch == "arm64" {
		machine = 0xaa64
	}
	binary.LittleEndian.PutUint16(buf[0x44:0x46], machine)
	if dll {
		binary.LittleEndian.PutUint16(buf[0x56:0x58], 0x2000)
	}
	copy(buf[0x58:], "synthetic-pe-code")
	return buf
}

func syntheticELF(arch string) []byte {
	buf := make([]byte, 64)
	copy(buf[0:4], []byte{0x7f, 'E', 'L', 'F'})
	buf[5] = 1
	machine := uint16(0x003e)
	if arch == "arm64" {
		machine = 0x00b7
	}
	binary.LittleEndian.PutUint16(buf[18:20], machine)
	copy(buf[24:], "synthetic-elf-code")
	return buf
}

func syntheticPkg() []byte {
	buf := make([]byte, 64)
	copy(buf[0:4], []byte{'x', 'a', 'r', '!'})
	copy(buf[8:], "synthetic-macos-pkg")
	return buf
}

func syntheticMSI() []byte {
	buf := make([]byte, 64)
	copy(buf[0:8], []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1})
	copy(buf[16:], "synthetic-win-msi")
	return buf
}

func syntheticMSIX(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("AppxManifest.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("<Package/>")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type synthSigner struct {
	calledIDs []string
}

func (s *synthSigner) Sign(spec signing.TargetSpec, insp signing.ArtifactInspection, creds signing.CredentialSet) error {
	s.calledIDs = append(s.calledIDs, spec.ID)
	data, err := os.ReadFile(insp.Path)
	if err != nil {
		return err
	}
	teamOrAcct := creds.AppleTeamID
	if spec.Signer == signing.SignerAuthenticode {
		teamOrAcct = creds.AzureSigningAccountName
	}
	sigTag := fmt.Sprintf("\n--SIG:%s:%s:%s--\n", spec.Signer, teamOrAcct, spec.ID)
	if insp.Format == signing.FormatMSIX {
		var buf bytes.Buffer
		zr, rErr := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if rErr != nil {
			return rErr
		}
		zw := zip.NewWriter(&buf)
		for _, f := range zr.File {
			rc, oErr := f.Open()
			if oErr != nil {
				return oErr
			}
			var item bytes.Buffer
			_, _ = item.ReadFrom(rc)
			_ = rc.Close()
			w, _ := zw.Create(f.Name)
			_, _ = w.Write(item.Bytes())
		}
		w, _ := zw.Create("AppxSignature.p7x")
		_, _ = w.Write([]byte(sigTag))
		_ = zw.Close()
		return os.WriteFile(insp.Path, buf.Bytes(), 0o600)
	}
	return os.WriteFile(insp.Path, append(data, []byte(sigTag)...), 0o755)
}

type synthNotarizer struct {
	returnStatus signing.NotarizationStatus
	returnTicket string
}

func (n *synthNotarizer) NotarizeAndStaple(spec signing.TargetSpec, artifactPath string, _ signing.CredentialSet) (signing.NotarizationStatus, string, error) {
	if n.returnStatus != "" {
		return n.returnStatus, n.returnTicket, nil
	}
	if _, err := os.Stat(artifactPath); err != nil {
		return "", "", err
	}
	if spec.ContainerFormat == signing.FormatPkg || spec.ContainerFormat == signing.FormatDMG {
		data, err := os.ReadFile(artifactPath)
		if err != nil {
			return "", "", err
		}
		if err := os.WriteFile(artifactPath, append(data, []byte("\n--STAPLED--\n")...), 0o600); err != nil {
			return "", "", err
		}
		return signing.NotarizationAppleStapled, "notary-ticket-" + spec.ID, nil
	}
	return signing.NotarizationAppleNotary, "notary-cdhash-" + spec.ID, nil
}

type synthVerifier struct {
	calledIDs          []string
	overrideTeamOrAcct string
	overrideDigest     string
}

func (v *synthVerifier) Verify(spec signing.TargetSpec, insp signing.ArtifactInspection) (signing.VerificationProbe, error) {
	v.calledIDs = append(v.calledIDs, spec.ID)
	data, err := os.ReadFile(insp.Path)
	if err != nil {
		return signing.VerificationProbe{}, err
	}
	expectedPrefix := fmt.Sprintf("--SIG:%s:", spec.Signer)
	if insp.Format == signing.FormatMSIX {
		zr, zErr := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if zErr != nil {
			return signing.VerificationProbe{}, zErr
		}
		foundSig := false
		for _, f := range zr.File {
			if f.Name == "AppxSignature.p7x" {
				foundSig = true
			}
		}
		if !foundSig {
			return signing.VerificationProbe{}, errors.New("MSIX AppxSignature.p7x missing")
		}
	} else if !bytes.Contains(data, []byte(expectedPrefix)) {
		return signing.VerificationProbe{}, fmt.Errorf("missing native signature for %s", spec.ID)
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	if v.overrideDigest != "" {
		digest = v.overrideDigest
	}
	teamOrAcct := "TESTTEAM01"
	publisher := "Developer ID Application: Test Org (TESTTEAM01)"
	tsa := "http://timestamp.apple.com/ts01"
	notary := signing.NotarizationStatus("")
	if insp.Format == signing.FormatPkg && bytes.Contains(data, []byte("--STAPLED--")) {
		notary = signing.NotarizationAppleStapled
	}
	if spec.Signer == signing.SignerAuthenticode {
		teamOrAcct = "test-azure-account"
		publisher = "CN=Test Org, O=Test Org"
		tsa = "http://timestamp.acs.microsoft.com"
	}
	if v.overrideTeamOrAcct != "" {
		teamOrAcct = v.overrideTeamOrAcct
	}
	return signing.VerificationProbe{
		ObservedSHA256:     digest,
		SignerType:         spec.Signer,
		TeamOrAccount:      teamOrAcct,
		Publisher:          publisher,
		HardenedRuntime:    true,
		TimestampAuthority: tsa,
		Notarization:       notary,
	}, nil
}

func testCentralAuthorityPolicy() (signing.AuthorityPolicy, signing.CredentialSet) {
	pol := signing.AuthorityPolicy{
		Authority: signing.CentralSignerAuthority{
			SignerRepository:  "GoCodeAlone/private-signer-fixture",
			SignerEnvironment: "release-signing",
			SignerWorkflowRef: "GoCodeAlone/private-signer-fixture/.github/workflows/sign.yml@refs/heads/main",
		},
		Repos: map[string]signing.ApprovedRepoPolicy{
			"GoCodeAlone/workflow": {
				Repository:               "GoCodeAlone/workflow",
				RepositoryID:             "960233419",
				Visibility:               signing.VisibilityPublic,
				Authorized:               true,
				AllowedBuildWorkflowRefs: []string{"GoCodeAlone/workflow/.github/workflows/release.yml"},
				AppleTeamID:              "TESTTEAM01",
				AzureEndpoint:            "https://eus.codesigning.azure.net/",
				AzureSigningAccount:      "test-azure-account",
				AzureCertificateProfile:  "test-public-profile",
				EnableMacOS:              true,
				EnableWindows:            true,
			},
			"GoCodeAlone/workflow-compute": {
				Repository:               "GoCodeAlone/workflow-compute",
				RepositoryID:             "1234141189",
				Visibility:               signing.VisibilityPrivate,
				Authorized:               true,
				AllowedBuildWorkflowRefs: []string{"GoCodeAlone/workflow-compute/.github/workflows/release.yml"},
				AppleTeamID:              "TESTTEAM01",
				AzureEndpoint:            "https://eus.codesigning.azure.net/",
				AzureSigningAccount:      "test-azure-account",
				AzureCertificateProfile:  "test-public-profile",
				EnableMacOS:              true,
				EnableWindows:            true,
			},
		},
	}
	creds := signing.CredentialSet{
		AppleTeamID:              "TESTTEAM01",
		AppleDeveloperIDAppCert:  "Developer ID Application: Test Org (TESTTEAM01)",
		AppleDeveloperIDInstCert: "Developer ID Installer: Test Org (TESTTEAM01)",
		AppleASCKeyID:            "KEYID123",
		AppleASCIssuerID:         "11111111-2222-3333-4444-555555555555",
		AppleASCKeyPresent:       true,
		AppleKeychainPassSet:     true,
		AzureEndpoint:            "https://eus.codesigning.azure.net/",
		AzureSigningAccountName:  "test-azure-account",
		AzureCertificateProfile:  "test-public-profile",
		AzureOIDCTokenAvailable:  true,
	}
	return pol, creds
}

func subjectDigestsMap(targets []signing.TargetSpec) map[string]string {
	m := make(map[string]string, len(targets))
	for i := range targets {
		m[targets[i].RawRelPath] = targets[i].PreSignSHA256
	}
	return m
}

func TestPublicAndPrivateContracts_WithSeparateCustodyDigests(t *testing.T) {
	pol, creds := testCentralAuthorityPolicy()
	sha := strings.Repeat("a", 40)
	archiveDigest := strings.Repeat("d", 64)

	for _, tc := range []struct {
		name   string
		repo   string
		repoID string
		wfPath string
	}{
		{"public_workflow", "GoCodeAlone/workflow", "960233419", "GoCodeAlone/workflow/.github/workflows/release.yml"},
		{"private_compute", "GoCodeAlone/workflow-compute", "1234141189", "GoCodeAlone/workflow-compute/.github/workflows/release.yml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inDir := t.TempDir()
			_ = os.WriteFile(filepath.Join(inDir, "tool-linux-amd64"), syntheticELF("amd64"), 0o755)
			_ = os.WriteFile(filepath.Join(inDir, "tool-darwin-arm64"), syntheticMachOBinary(true), 0o755)
			_ = os.WriteFile(filepath.Join(inDir, "tool.pkg"), syntheticPkg(), 0o600)
			_ = os.WriteFile(filepath.Join(inDir, "tool-win.exe"), syntheticPEBinary(false, "amd64"), 0o755)
			_ = os.WriteFile(filepath.Join(inDir, "helper.dll"), syntheticPEBinary(true, "amd64"), 0o755)
			_ = os.WriteFile(filepath.Join(inDir, "setup.msi"), syntheticMSI(), 0o600)
			_ = os.WriteFile(filepath.Join(inDir, "app.msix"), syntheticMSIX(t), 0o600)

			targets := []signing.TargetSpec{
				{ID: "linux-cli", TargetOS: "linux", TargetArch: "amd64", RawRelPath: "tool-linux-amd64", RawFormat: signing.FormatELF, AssetRelPath: "tool-linux-amd64", Signer: signing.SignerNone},
				{ID: "mac-cli", TargetOS: "darwin", TargetArch: "arm64", RawRelPath: "tool-darwin-arm64", RawFormat: signing.FormatMachO, AssetRelPath: "tool-darwin-arm64.tar.gz", ContainerFormat: signing.FormatTarGz, ArchiveMember: "tool", Signer: signing.SignerAppleDeveloperID},
				{ID: "mac-pkg", TargetOS: "darwin", TargetArch: "arm64", RawRelPath: "tool.pkg", RawFormat: signing.FormatPkg, AssetRelPath: "tool.pkg", ContainerFormat: signing.FormatPkg, Signer: signing.SignerAppleDeveloperID, Staple: true},
				{ID: "win-exe", TargetOS: "windows", TargetArch: "amd64", RawRelPath: "tool-win.exe", RawFormat: signing.FormatPEExecutable, AssetRelPath: "tool-windows-amd64.zip", ContainerFormat: signing.FormatZip, ArchiveMember: "tool.exe", Signer: signing.SignerAuthenticode},
				{ID: "win-dll", TargetOS: "windows", TargetArch: "amd64", RawRelPath: "helper.dll", RawFormat: signing.FormatPEDLL, AssetRelPath: "helper.dll", Signer: signing.SignerAuthenticode},
				{ID: "win-msi", TargetOS: "windows", TargetArch: "amd64", RawRelPath: "setup.msi", RawFormat: signing.FormatMSI, AssetRelPath: "setup.msi", ContainerFormat: signing.FormatMSI, Signer: signing.SignerAuthenticode},
				{ID: "win-msix", TargetOS: "windows", TargetArch: "amd64", RawRelPath: "app.msix", RawFormat: signing.FormatMSIX, AssetRelPath: "app.msix", ContainerFormat: signing.FormatMSIX, Signer: signing.SignerAuthenticode},
			}
			tb, _ := json.Marshal(targets)
			_ = os.WriteFile(filepath.Join(inDir, "targets.json"), tb, 0o600)

			ctx := signing.SigningContext{
				Repository:         tc.repo,
				RepositoryID:       tc.repoID,
				WorkflowRef:        tc.wfPath + "@refs/tags/v1.0.0",
				RunID:              "555001",
				RunAttempt:         "1",
				SourceRef:          "refs/tags/v1.0.0",
				SourceSHA:          sha,
				ResolvedTagSHA:     sha,
				InputArtifactID:    "777001",
				InputArchiveDigest: archiveDigest,
			}
			req, _, err := signing.PrepareSigningRequest(ctx, "targets.json", signing.ModeRequired, inDir, targets)
			if err != nil {
				t.Fatalf("PrepareSigningRequest failed: %v", err)
			}

			fetched := signing.FetchedCustodyEvidence{
				Repository:               tc.repo,
				RepositoryID:             tc.repoID,
				WorkflowRef:              ctx.WorkflowRef,
				RunID:                    "555001",
				RunAttempt:               "1",
				SourceRef:                "refs/tags/v1.0.0",
				ResolvedTagSHA:           sha,
				InputArtifactID:          "777001",
				InputArchiveDigest:       archiveDigest,
				ExtractedInventoryDigest: req.ExtractedInventoryDigest,
				TargetManifestRelPath:    req.TargetManifestRelPath, Targets: append([]signing.TargetSpec(nil), req.Targets...),
				AttestedSubjectDigests: subjectDigestsMap(req.Targets),
			}
			approved, err := signing.AuthorizeCentralRequest(pol, *req, fetched)
			if err != nil {
				t.Fatalf("AuthorizeCentralRequest failed: %v", err)
			}

			outBase := fixturePhysicalDir(t)
			platDirs := map[string]string{
				"linux":   filepath.Join(outBase, "linux"),
				"darwin":  filepath.Join(outBase, "darwin"),
				"windows": filepath.Join(outBase, "windows"),
			}
			signer := &synthSigner{}
			verifier := &synthVerifier{}
			var all []signing.SignedAssetRecord
			for _, plat := range []string{"linux", "darwin", "windows"} {
				recs, pErr := signing.PackageAndVerifyPlatform(approved, signing.ModeRequired, creds, plat, req.Targets, inDir, platDirs[plat], signer, &synthNotarizer{}, verifier)
				if pErr != nil {
					t.Fatalf("platform %s failed: %v", plat, pErr)
				}
				all = append(all, recs...)
			}
			for _, id := range signer.calledIDs {
				if id == "linux-cli" {
					t.Fatal("required ELF signer=none called Signer")
				}
			}
			for _, id := range verifier.calledIDs {
				if id == "linux-cli" {
					t.Fatal("required ELF signer=none called Verifier")
				}
			}
			receipt, err := signing.FinalizeReleaseChecksums(*req, platDirs, all)
			if err != nil {
				t.Fatalf("FinalizeReleaseChecksums failed: %v", err)
			}
			if len(receipt.Assets) != len(targets) {
				t.Fatalf("got %d assets, want %d", len(receipt.Assets), len(targets))
			}
		})
	}
}

func TestNegativeCustodyEqualityAndCLIRedGreenGuards(t *testing.T) {
	pol, creds := testCentralAuthorityPolicy()
	sha := strings.Repeat("b", 40)
	archiveDigest := strings.Repeat("e", 64)
	repoRoot, _ := filepath.Abs(filepath.Join("..", ".."))

	runCLI := func(t *testing.T, subcmd string, args []string, extraEnv ...string) (string, error) {
		t.Helper()
		cmd := exec.Command("go", append([]string{"run", "./release/signing/cmd/release-sign", subcmd}, args...)...)
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), append([]string{"GOWORK=off", "CGO_ENABLED=0"}, extraEnv...)...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	cliEnv := func(repo, repoID, ref string) []string {
		return []string{
			"GITHUB_REPOSITORY=" + repo,
			"GITHUB_REPOSITORY_ID=" + repoID,
			"GITHUB_WORKFLOW_REF=" + repo + "/.github/workflows/release.yml@" + ref,
			"GITHUB_RUN_ID=987654",
			"GITHUB_RUN_ATTEMPT=1",
			"GITHUB_REF=" + ref,
			"GITHUB_SHA=" + sha,
			"RESOLVED_TAG_SHA=" + sha,
			"INPUT_ARTIFACT_ID=8888",
			"INPUT_ARCHIVE_DIGEST=" + archiveDigest,
		}
	}

	t.Run("case1_traversal_target_id_rejected_and_sibling_sentinel_untouched", func(t *testing.T) {
		base := t.TempDir()
		distIn := filepath.Join(base, "in")
		outParent := filepath.Join(base, "out")
		outDir := filepath.Join(outParent, "sub")
		_ = os.MkdirAll(distIn, 0o755)
		_ = os.MkdirAll(outDir, 0o755)
		sentinel := filepath.Join(outParent, ".raw-..-sentinel-wfctl-linux-amd64")
		sentinelBytes := []byte("keep-sentinel-intact")
		_ = os.WriteFile(sentinel, sentinelBytes, 0o600)
		_ = os.WriteFile(filepath.Join(distIn, "wfctl-linux-amd64"), syntheticELF("amd64"), 0o755)

		for _, badID := range []string{"../sentinel", "a/b", "..", ".hidden"} {
			targets := []signing.TargetSpec{{
				ID: badID, TargetOS: "linux", TargetArch: "amd64", RawRelPath: "wfctl-linux-amd64", RawFormat: signing.FormatELF, AssetRelPath: "wfctl-linux-amd64", Signer: signing.SignerNone,
			}}
			tb, _ := json.Marshal(targets)
			_ = os.WriteFile(filepath.Join(distIn, "targets.json"), tb, 0o600)

			reqPath := filepath.Join(outDir, "req.json")
			if out, err := runCLI(t, "preflight", []string{"--mode", "disabled", "--input-dir", distIn, "--manifest-rel", "targets.json", "--out", reqPath}, cliEnv("GoCodeAlone/workflow", "960233419", "refs/heads/main")...); err == nil {
				t.Fatalf("preflight unexpectedly accepted traversal id %q:\n%s", badID, out)
			}
			// Also test PackageAndVerifyPlatform directly with badID -> fails before touching sentinel!
			if _, err := signing.PackageAndVerifyPlatform(pol.Repos["GoCodeAlone/workflow"], signing.ModeDisabled, creds, "linux", targets, distIn, outDir, nil, nil, nil); err == nil {
				t.Fatalf("PackageAndVerifyPlatform unexpectedly accepted traversal id %q", badID)
			}
		}
		got, err := os.ReadFile(sentinel)
		if err != nil || !bytes.Equal(got, sentinelBytes) {
			t.Fatalf("sibling sentinel was deleted or modified: err=%v got=%q", err, got)
		}
	})

	t.Run("case2_post_preflight_raw_replacement_fails_disabled_finalize", func(t *testing.T) {
		base := t.TempDir()
		distIn := filepath.Join(base, "in")
		distOut := filepath.Join(base, "out")
		_ = os.MkdirAll(distIn, 0o755)
		_ = os.MkdirAll(distOut, 0o755)
		_ = os.WriteFile(filepath.Join(distIn, "wfctl-linux-amd64"), syntheticELF("amd64"), 0o755)
		targets := []signing.TargetSpec{{
			ID: "linux-cli", TargetOS: "linux", TargetArch: "amd64", RawRelPath: "wfctl-linux-amd64", RawFormat: signing.FormatELF, AssetRelPath: "wfctl-linux-amd64", Signer: signing.SignerNone,
		}}
		tb, _ := json.Marshal(targets)
		_ = os.WriteFile(filepath.Join(distIn, "targets.json"), tb, 0o600)

		reqPath := filepath.Join(distOut, "signing-request.json")
		if out, err := runCLI(t, "preflight", []string{"--mode", "disabled", "--input-dir", distIn, "--manifest-rel", "targets.json", "--out", reqPath}, cliEnv("GoCodeAlone/workflow", "960233419", "refs/heads/main")...); err != nil {
			t.Fatalf("preflight failed: %v\n%s", err, out)
		}
		// Replace raw input AFTER preflight -> finalize-disabled MUST fail non-zero!
		_ = os.WriteFile(filepath.Join(distIn, "wfctl-linux-amd64"), append(syntheticELF("amd64"), []byte("-replaced")...), 0o755)
		if out, err := runCLI(t, "finalize-disabled", []string{"--request", reqPath, "--input-dir", distIn, "--out-dir", distOut}); err == nil {
			t.Fatalf("finalize-disabled unexpectedly succeeded after post-preflight raw replacement:\n%s", out)
		}
		if _, statErr := os.Stat(filepath.Join(distOut, "release-receipt.json")); !os.IsNotExist(statErr) {
			t.Fatal("failed finalize-disabled must not emit release-receipt.json")
		}
	})

	t.Run("case3_elf_declared_as_darwin_rejected_in_both_disabled_and_required", func(t *testing.T) {
		for _, tc := range []struct {
			mode   string
			ref    string
			signer signing.SignerType
		}{
			{"disabled", "refs/heads/main", signing.SignerNone},
			{"disabled", "refs/heads/main", signing.SignerAppleDeveloperID},
			{"required", "refs/tags/v1.0.0", signing.SignerNone},
		} {
			base := t.TempDir()
			distIn := filepath.Join(base, "in")
			_ = os.MkdirAll(distIn, 0o755)
			_ = os.WriteFile(filepath.Join(distIn, "elf-impostor"), syntheticELF("amd64"), 0o755)
			_ = os.WriteFile(filepath.Join(distIn, "real-win.exe"), syntheticPEBinary(false, "amd64"), 0o755)
			targets := []signing.TargetSpec{
				{ID: "impostor", TargetOS: "darwin", TargetArch: "amd64", RawRelPath: "elf-impostor", RawFormat: signing.FormatELF, AssetRelPath: "elf-impostor", Signer: tc.signer},
				{ID: "win", TargetOS: "windows", TargetArch: "amd64", RawRelPath: "real-win.exe", RawFormat: signing.FormatPEExecutable, AssetRelPath: "real-win.exe", Signer: signing.SignerAuthenticode},
			}
			tb, _ := json.Marshal(targets)
			_ = os.WriteFile(filepath.Join(distIn, "targets.json"), tb, 0o600)

			reqPath := filepath.Join(base, "req.json")
			if out, err := runCLI(t, "preflight", []string{"--mode", tc.mode, "--input-dir", distIn, "--manifest-rel", "targets.json", "--out", reqPath}, cliEnv("GoCodeAlone/workflow", "960233419", tc.ref)...); err == nil {
				t.Fatalf("preflight (%s) accepted ELF declared as darwin:\n%s", tc.mode, out)
			}
		}
	})

	t.Run("case4_negative_custody_equality_and_record_verification", func(t *testing.T) {
		inDir := t.TempDir()
		_ = os.WriteFile(filepath.Join(inDir, "tool.exe"), syntheticPEBinary(false, "amd64"), 0o755)
		targets := []signing.TargetSpec{{ID: "tool", TargetOS: "windows", TargetArch: "amd64", RawRelPath: "tool.exe", RawFormat: signing.FormatPEExecutable, AssetRelPath: "tool.zip", ContainerFormat: signing.FormatZip, Signer: signing.SignerAuthenticode}}
		_ = os.WriteFile(filepath.Join(inDir, "targets.json"), []byte("[]"), 0o600)

		ctx := signing.SigningContext{
			Repository: "GoCodeAlone/workflow", RepositoryID: "960233419",
			WorkflowRef: "GoCodeAlone/workflow/.github/workflows/release.yml@refs/tags/v1.0.0",
			RunID:       "123", RunAttempt: "1", SourceRef: "refs/tags/v1.0.0", SourceSHA: sha, ResolvedTagSHA: sha,
			InputArtifactID: "456", InputArchiveDigest: archiveDigest,
		}
		req, _, err := signing.PrepareSigningRequest(ctx, "targets.json", signing.ModeRequired, inDir, targets)
		if err != nil {
			t.Fatal(err)
		}

		// Conflating archive zip digest as subject digest or changing extracted inventory digest fails!
		for _, tc := range []struct {
			desc   string
			mutate func(*signing.FetchedCustodyEvidence)
		}{
			{"wrong_archive_digest", func(f *signing.FetchedCustodyEvidence) { f.InputArchiveDigest = strings.Repeat("0", 64) }},
			{"wrong_extracted_inventory_digest", func(f *signing.FetchedCustodyEvidence) { f.ExtractedInventoryDigest = strings.Repeat("1", 64) }},
			{"conflated_archive_digest_as_subject", func(f *signing.FetchedCustodyEvidence) { f.AttestedSubjectDigests["tool.exe"] = archiveDigest }},
			{"missing_subject_attestation", func(f *signing.FetchedCustodyEvidence) { delete(f.AttestedSubjectDigests, "tool.exe") }},
		} {
			f := signing.FetchedCustodyEvidence{
				Repository: ctx.Repository, RepositoryID: ctx.RepositoryID, WorkflowRef: ctx.WorkflowRef,
				RunID: ctx.RunID, RunAttempt: ctx.RunAttempt, SourceRef: ctx.SourceRef, ResolvedTagSHA: sha,
				InputArtifactID: ctx.InputArtifactID, InputArchiveDigest: archiveDigest,
				ExtractedInventoryDigest: req.ExtractedInventoryDigest, TargetManifestRelPath: req.TargetManifestRelPath, Targets: append([]signing.TargetSpec(nil), req.Targets...), AttestedSubjectDigests: subjectDigestsMap(req.Targets),
			}
			tc.mutate(&f)
			if _, err := signing.AuthorizeCentralRequest(pol, *req, f); err == nil {
				t.Fatalf("%s: expected AuthorizeCentralRequest failure", tc.desc)
			}
		}

		// FinalizeReleaseChecksums rejects mismatched ID/platform or empty digests!
		winOut := t.TempDir()
		_ = os.WriteFile(filepath.Join(winOut, "tool.zip"), []byte("bytes"), 0o600)
		sum := sha256.Sum256([]byte("bytes"))
		goodHash := hex.EncodeToString(sum[:])
		if _, err := signing.FinalizeReleaseChecksums(*req, map[string]string{"windows": winOut}, []signing.SignedAssetRecord{
			{ID: "wrong-id", TargetOS: "windows", TargetArch: "amd64", AssetRelPath: "tool.zip", RawSHA256: goodHash, FinalSHA256: goodHash},
		}); err == nil {
			t.Fatal("expected FinalizeReleaseChecksums record identity mismatch rejection")
		}
		if _, err := signing.FinalizeReleaseChecksums(*req, map[string]string{"windows": winOut}, []signing.SignedAssetRecord{
			{ID: "tool", TargetOS: "windows", TargetArch: "amd64", AssetRelPath: "tool.zip", RawSHA256: "", FinalSHA256: goodHash},
		}); err == nil {
			t.Fatal("expected FinalizeReleaseChecksums empty RawSHA256 rejection")
		}
	})
}

func TestInertSigningExtractZipAndGenuineCLIBothModes(t *testing.T) {
	repoRoot, _ := filepath.Abs(filepath.Join("..", ".."))
	// Build a synthetic GitHub artifact zip and run extract-zip -> preflight -> finalize-disabled.
	zipPath := filepath.Join(t.TempDir(), "artifact.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	wBin, _ := zw.Create("wfctl-linux-amd64")
	_, _ = wBin.Write(syntheticELF("amd64"))
	wMac, _ := zw.Create("wfctl-darwin-arm64")
	_, _ = wMac.Write(syntheticMachOBinary(true))
	targets := []signing.TargetSpec{
		{ID: "linux", TargetOS: "linux", TargetArch: "amd64", RawRelPath: "wfctl-linux-amd64", RawFormat: signing.FormatELF, AssetRelPath: "wfctl-linux-amd64", Signer: signing.SignerNone},
		{ID: "darwin", TargetOS: "darwin", TargetArch: "arm64", RawRelPath: "wfctl-darwin-arm64", RawFormat: signing.FormatMachO, AssetRelPath: "wfctl-darwin-arm64", Signer: signing.SignerAppleDeveloperID},
	}
	tb, _ := json.Marshal(targets)
	wMan, _ := zw.Create("targets.json")
	_, _ = wMan.Write(tb)
	_ = zw.Close()
	_ = zf.Close()

	work := fixturePhysicalDir(t)
	distIn := filepath.Join(work, "dist-in")
	distOut := filepath.Join(work, "dist-out")
	_ = os.MkdirAll(distOut, 0o755)
	archiveDigestOut := filepath.Join(work, "archive.sha256")

	extCmd := exec.Command("go", "run", "./release/signing/cmd/release-sign", "extract-zip", "--zip", zipPath, "--dest", distIn, "--digest-out", archiveDigestOut)
	extCmd.Dir = repoRoot
	extCmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if out, err := extCmd.CombinedOutput(); err != nil {
		t.Fatalf("extract-zip CLI failed: %v\n%s", err, out)
	}
	archiveDigest := strings.TrimSpace(string(mustRead(t, archiveDigestOut)))

	reqFile := filepath.Join(distOut, "signing-request.json")
	sha := strings.Repeat("f", 40)
	env := append(os.Environ(),
		"GOWORK=off", "CGO_ENABLED=0",
		"GITHUB_REPOSITORY=GoCodeAlone/workflow-compute",
		"GITHUB_REPOSITORY_ID=1234141189",
		"GITHUB_WORKFLOW_REF=GoCodeAlone/workflow-compute/.github/workflows/release.yml@refs/tags/v2.0.0",
		"GITHUB_RUN_ID=101", "GITHUB_RUN_ATTEMPT=1",
		"GITHUB_REF=refs/tags/v2.0.0", "GITHUB_SHA="+sha,
		"RESOLVED_TAG_SHA="+sha, "INPUT_ARTIFACT_ID=777", "INPUT_ARCHIVE_DIGEST="+archiveDigest,
	)
	preCmd := exec.Command("go", "run", "./release/signing/cmd/release-sign", "preflight", "--mode", "required", "--input-dir", distIn, "--manifest-rel", "targets.json", "--out", reqFile)
	preCmd.Dir = repoRoot
	preCmd.Env = env
	if out, err := preCmd.CombinedOutput(); err != nil {
		t.Fatalf("required preflight CLI failed: %v\n%s", err, out)
	}

	// Same CLI path for disabled mode -> finalize-disabled.
	disCmd := exec.Command("go", "run", "./release/signing/cmd/release-sign", "preflight", "--mode", "disabled", "--input-dir", distIn, "--manifest-rel", "targets.json", "--out", reqFile)
	disCmd.Dir = repoRoot
	disCmd.Env = env
	if out, err := disCmd.CombinedOutput(); err != nil {
		t.Fatalf("disabled preflight CLI failed: %v\n%s", err, out)
	}
	finCmd := exec.Command("go", "run", "./release/signing/cmd/release-sign", "finalize-disabled", "--request", reqFile, "--input-dir", distIn, "--out-dir", distOut)
	finCmd.Dir = repoRoot
	finCmd.Env = env
	if out, err := finCmd.CombinedOutput(); err != nil {
		t.Fatalf("finalize-disabled CLI failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(distOut, "checksums.txt")); err != nil {
		t.Fatalf("missing checksums.txt: %v", err)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

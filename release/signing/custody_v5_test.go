package signing_test

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/release/signing"
)

func fixturePhysicalDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func exactFixtureTarget(t *testing.T, in string, name string) signing.TargetSpec {
	t.Helper()
	raw := syntheticELF("amd64")
	if err := os.WriteFile(filepath.Join(in, name), raw, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return signing.TargetSpec{ID: name, TargetOS: "linux", TargetArch: "amd64", RawRelPath: name, RawFormat: signing.FormatELF, AssetRelPath: name, Signer: signing.SignerNone, PreSignSHA256: hex.EncodeToString(sum[:])}
}

func TestV5ArchiveMemberCustody(t *testing.T) {
	for _, name := range []string{"../outside", "/outside", "bin/../tool", "C:/outside", "bin//tool", "bin\\tool", "bin/NUL.exe", "COM1", "tool:stream", "tool."} {
		for _, format := range []signing.ArtifactFormat{signing.FormatTarGz, signing.FormatZip} {
			t.Run(string(format)+"/"+name, func(t *testing.T) {
				in, base := fixturePhysicalDir(t), fixturePhysicalDir(t)
				spec := exactFixtureTarget(t, in, "tool")
				spec.ContainerFormat, spec.AssetRelPath, spec.ArchiveMember = format, "asset."+string(format), name
				out := filepath.Join(base, "out")
				if _, err := signing.ValidateTargetInventory(in, "", []signing.TargetSpec{spec}, signing.ModeDisabled); err == nil {
					t.Error("preflight accepted unsafe archive member")
				}
				if _, err := signing.PackageAndVerifyPlatform(signing.ApprovedRepoPolicy{}, signing.ModeDisabled, signing.CredentialSet{}, "linux", []signing.TargetSpec{spec}, in, out, nil, nil, nil); err == nil {
					t.Error("packaging accepted unsafe archive member")
				}
				if _, err := os.Lstat(filepath.Join(out, spec.AssetRelPath)); !os.IsNotExist(err) {
					t.Error("unsafe release asset created")
				}
			})
		}
	}
	for _, format := range []signing.ArtifactFormat{signing.FormatTarGz, signing.FormatZip} {
		t.Run("valid/"+string(format), func(t *testing.T) {
			in, base := fixturePhysicalDir(t), fixturePhysicalDir(t)
			spec := exactFixtureTarget(t, in, "tool")
			spec.ContainerFormat, spec.AssetRelPath, spec.ArchiveMember = format, "asset."+string(format), "bin/tool"
			if _, err := signing.ValidateTargetInventory(in, "", []signing.TargetSpec{spec}, signing.ModeDisabled); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(base, "out")
			recs, err := signing.PackageAndVerifyPlatform(signing.ApprovedRepoPolicy{}, signing.ModeDisabled, signing.CredentialSet{}, "linux", []signing.TargetSpec{spec}, in, out, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = signing.FinalizeReleaseChecksums(signing.SigningRequest{PolicyMode: signing.ModeDisabled, Targets: []signing.TargetSpec{spec}}, map[string]string{"linux": out}, recs); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestV5OutputCustody(t *testing.T) {
	for _, tc := range []string{"existing-file-symlink", "root-symlink", "ancestor-symlink", "existing-file"} {
		t.Run(tc, func(t *testing.T) {
			in, base := fixturePhysicalDir(t), fixturePhysicalDir(t)
			spec := exactFixtureTarget(t, in, "tool")
			sibling := filepath.Join(base, "sibling")
			if err := os.Mkdir(sibling, 0700); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(sibling, "tool")
			if err := os.WriteFile(sentinel, []byte("sentinel"), 0600); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(base, "out")
			switch tc {
			case "existing-file-symlink":
				if err := os.Mkdir(out, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(sentinel, filepath.Join(out, "tool")); err != nil {
					t.Fatal(err)
				}
			case "root-symlink":
				if err := os.Symlink(sibling, out); err != nil {
					t.Fatal(err)
				}
			case "ancestor-symlink":
				if err := os.Symlink(sibling, out); err != nil {
					t.Fatal(err)
				}
				out = filepath.Join(out, "nested")
			case "existing-file":
				out = sibling
			}
			if _, err := signing.PackageAndVerifyPlatform(signing.ApprovedRepoPolicy{}, signing.ModeDisabled, signing.CredentialSet{}, "linux", []signing.TargetSpec{spec}, in, out, nil, nil, nil); err == nil {
				t.Error("preexisting or symlink destination accepted")
			}
			if got := mustRead(t, sentinel); string(got) != "sentinel" {
				t.Error("sibling sentinel overwritten")
			}
			if tc == "ancestor-symlink" {
				if _, err := os.Lstat(filepath.Join(sibling, "nested")); !os.IsNotExist(err) {
					t.Error("write through symlink ancestor")
				}
			}
		})
	}
}

func testZipWithNames(t *testing.T, names []string) string {
	t.Helper()
	p := filepath.Join(fixturePhysicalDir(t), "input.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	for _, name := range names {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(name, "/") {
			if _, err = w.Write([]byte("fixture")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestV5ZipCustody(t *testing.T) {
	for _, names := range [][]string{{"tool", "tool"}, {"dir/tool", "dir/./tool"}, {"TOOL", "tool"}, {"dir/", "dir/"}, {"dir", "dir/file"}, {"C:/tool"}, {"../tool"}} {
		t.Run(strings.Join(names, "+"), func(t *testing.T) {
			p := testZipWithNames(t, names)
			dest := filepath.Join(fixturePhysicalDir(t), "extracted")
			if _, err := signing.ExtractVerifiedArtifactZip(p, dest); err == nil {
				t.Error("unsafe or duplicate ZIP accepted")
			}
			if _, err := os.Lstat(dest); !os.IsNotExist(err) {
				t.Error("rejected archive left extraction output")
			}
		})
	}
	t.Run("existing-destination", func(t *testing.T) {
		p := testZipWithNames(t, []string{"tool"})
		dest := fixturePhysicalDir(t)
		sentinel := filepath.Join(dest, "tool")
		if err := os.WriteFile(sentinel, []byte("sentinel"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := signing.ExtractVerifiedArtifactZip(p, dest); err == nil {
			t.Error("preexisting archive destination accepted")
		}
		if got := mustRead(t, sentinel); string(got) != "sentinel" {
			t.Error("existing bytes overwritten")
		}
	})
	t.Run("valid", func(t *testing.T) {
		p := testZipWithNames(t, []string{"dir/", "dir/tool", "manifest.json"})
		dest := filepath.Join(fixturePhysicalDir(t), "extracted")
		got, err := signing.ExtractVerifiedArtifactZip(p, dest)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(mustRead(t, p))
		if got != hex.EncodeToString(sum[:]) || string(mustRead(t, filepath.Join(dest, "dir", "tool"))) != "fixture" {
			t.Fatal("archive digest or bytes differ")
		}
	})
}

func TestV5CentralExactInventory(t *testing.T) {
	pol, _ := testCentralAuthorityPolicy()
	in := fixturePhysicalDir(t)
	targets := []signing.TargetSpec{exactFixtureTarget(t, in, "tool"), exactFixtureTarget(t, in, "other")}
	// Central inventory can include ordinary Linux alongside a native target.
	raw := syntheticPEBinary(false, "amd64")
	if err := os.WriteFile(filepath.Join(in, "native.exe"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	targets = append(targets, signing.TargetSpec{ID: "native", TargetOS: "windows", TargetArch: "amd64", RawRelPath: "native.exe", RawFormat: signing.FormatPEExecutable, AssetRelPath: "native.zip", ContainerFormat: signing.FormatZip, Signer: signing.SignerAuthenticode})
	sha := strings.Repeat("a", 40)
	ctx := signing.SigningContext{Repository: "GoCodeAlone/workflow", RepositoryID: "960233419", WorkflowRef: "GoCodeAlone/workflow/.github/workflows/release.yml@refs/tags/v1.0.0", RunID: "1", RunAttempt: "1", SourceRef: "refs/tags/v1.0.0", SourceSHA: sha, ResolvedTagSHA: sha, InputArtifactID: "2", InputArchiveDigest: strings.Repeat("e", 64)}
	manifest, err := json.Marshal(targets)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(in, "targets.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	req, _, err := signing.PrepareSigningRequest(ctx, "targets.json", signing.ModeRequired, in, targets)
	if err != nil {
		t.Fatal(err)
	}
	evidence := signing.FetchedCustodyEvidence{Repository: ctx.Repository, RepositoryID: ctx.RepositoryID, WorkflowRef: ctx.WorkflowRef, RunID: ctx.RunID, RunAttempt: ctx.RunAttempt, SourceRef: ctx.SourceRef, ResolvedTagSHA: ctx.SourceSHA, InputArtifactID: ctx.InputArtifactID, InputArchiveDigest: ctx.InputArchiveDigest, ExtractedInventoryDigest: req.ExtractedInventoryDigest, AttestedSubjectDigests: subjectDigestsMap(req.Targets), TargetManifestRelPath: req.TargetManifestRelPath, Targets: append([]signing.TargetSpec(nil), req.Targets...)}
	if _, err := signing.AuthorizeCentralRequest(pol, *req, evidence); err != nil {
		t.Fatalf("valid exact inventory refused: %v", err)
	}
	t.Run("missing-fetched-manifest-path", func(t *testing.T) {
		changed := *req
		changed.TargetManifestRelPath = "."
		f := evidence
		f.TargetManifestRelPath = "."
		if _, err := signing.AuthorizeCentralRequest(pol, changed, f); err == nil {
			t.Error("central authorized no concrete manifest")
		}
	})
	t.Run("reordered-exact-set", func(t *testing.T) {
		changed := *req
		changed.Targets = append([]signing.TargetSpec(nil), req.Targets...)
		changed.Targets[0], changed.Targets[1] = changed.Targets[1], changed.Targets[0]
		if _, err := signing.AuthorizeCentralRequest(pol, changed, evidence); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("extra-attested-subject", func(t *testing.T) {
		f := evidence
		f.AttestedSubjectDigests = subjectDigestsMap(req.Targets)
		f.AttestedSubjectDigests["extra"] = strings.Repeat("a", 64)
		if _, err := signing.AuthorizeCentralRequest(pol, *req, f); err == nil {
			t.Error("extra attested target accepted")
		}
	})
	t.Run("fetched-metadata-mismatch", func(t *testing.T) {
		f := evidence
		f.Targets = append([]signing.TargetSpec(nil), evidence.Targets...)
		f.Targets[2].AssetRelPath = "other.zip"
		if _, err := signing.AuthorizeCentralRequest(pol, *req, f); err == nil {
			t.Error("mismatched independent metadata accepted")
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(*signing.SigningRequest)
	}{
		{"subset", func(r *signing.SigningRequest) { r.Targets = r.Targets[1:] }},
		{"duplicate", func(r *signing.SigningRequest) { r.Targets[0] = r.Targets[1] }},
		{"asset-change", func(r *signing.SigningRequest) { r.Targets[2].AssetRelPath = "substitute.zip" }},
		{"signer-change", func(r *signing.SigningRequest) { r.Targets[2].Signer = signing.SignerNone }},
		{"archive-member-change", func(r *signing.SigningRequest) { r.Targets[2].ArchiveMember = "different.exe" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := *req
			changed.Targets = append([]signing.TargetSpec(nil), req.Targets...)
			tc.mutate(&changed)
			if _, err := signing.AuthorizeCentralRequest(pol, changed, evidence); err == nil {
				t.Error("mismatched request obtained central signing authorization")
			}
		})
	}
}

func TestV5FinalizerOutputCustody(t *testing.T) {
	for _, name := range []string{"checksums.txt", "release-receipt.json", "windows"} {
		t.Run(name, func(t *testing.T) {
			base, in, out := fixturePhysicalDir(t), fixturePhysicalDir(t), fixturePhysicalDir(t)
			spec := exactFixtureTarget(t, in, "tool")
			manifest, err := json.Marshal([]signing.TargetSpec{spec})
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(in, "targets.json"), manifest, 0600); err != nil {
				t.Fatal(err)
			}
			req := signing.SigningRequest{PolicyMode: signing.ModeDisabled, Targets: []signing.TargetSpec{spec}, TargetManifestRelPath: "targets.json"}
			raw, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			request := filepath.Join(base, "request.json")
			if err = os.WriteFile(request, raw, 0600); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(base, "sentinel")
			if err = os.WriteFile(sentinel, []byte("sentinel"), 0600); err != nil {
				t.Fatal(err)
			}
			if err = os.Symlink(sentinel, filepath.Join(out, name)); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("go", "run", "./release/signing/cmd/release-sign", "finalize-disabled", "--request", request, "--input-dir", in, "--out-dir", out)
			cmd.Dir = filepath.Join("..", "..")
			cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
			if _, err := cmd.CombinedOutput(); err == nil {
				t.Error("occupied finalizer output accepted")
			}
			if string(mustRead(t, sentinel)) != "sentinel" {
				t.Error("finalizer overwrote sibling")
			}
			if _, err := os.Lstat(filepath.Join(out, "linux")); !os.IsNotExist(err) {
				t.Error("platform output created before finalizer refused occupied destination")
			}
		})
	}
}

func TestV5ZipExtractOversizeHeader(t *testing.T) {
	p := filepath.Join(fixturePhysicalDir(t), "oversize.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	h := &zip.FileHeader{Name: "oversize", Method: zip.Store, UncompressedSize64: (512 << 20) + 1}
	h.SetMode(0600)
	if _, err = zw.CreateRaw(h); err != nil {
		t.Fatal(err)
	}
	if err = zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(fixturePhysicalDir(t), "extract")
	if _, err = signing.ExtractVerifiedArtifactZip(p, dest); err == nil {
		t.Fatal("oversized truncated declaration accepted")
	}
	if _, err = os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatal("oversize archive created output")
	}
}

func TestV5FinalizerRejectsUnexpectedArchiveMember(t *testing.T) {
	in, out := fixturePhysicalDir(t), fixturePhysicalDir(t)
	spec := exactFixtureTarget(t, in, "tool")
	spec.ContainerFormat, spec.AssetRelPath, spec.ArchiveMember = signing.FormatZip, "asset.zip", "bin/tool"
	file := filepath.Join(out, spec.AssetRelPath)
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, name := range []string{"bin/tool", "other/tool"} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(mustRead(t, filepath.Join(in, "tool"))); err != nil {
			t.Fatal(err)
		}
	}
	if err = zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(mustRead(t, file))
	record := signing.SignedAssetRecord{ID: spec.ID, TargetOS: spec.TargetOS, TargetArch: spec.TargetArch, AssetRelPath: spec.AssetRelPath, RawSHA256: spec.PreSignSHA256, FinalSHA256: hex.EncodeToString(sum[:])}
	if _, err = signing.FinalizeReleaseChecksums(signing.SigningRequest{PolicyMode: signing.ModeDisabled, Targets: []signing.TargetSpec{spec}}, map[string]string{"linux": out}, []signing.SignedAssetRecord{record}); err == nil {
		t.Fatal("extra archive member accepted on finalization")
	}
}

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/GoCodeAlone/workflow/release/signing"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: release-sign <extract-zip|preflight|finalize-disabled> [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "extract-zip":
		err = runExtractZip(os.Args[2:])
	case "preflight":
		err = runPreflight(os.Args[2:])
	case "finalize-disabled":
		err = runFinalizeDisabled(os.Args[2:])
	default:
		err = fmt.Errorf("unknown subcommand %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func runExtractZip(args []string) error {
	fs := flag.NewFlagSet("extract-zip", flag.ContinueOnError)
	zipPath := fs.String("zip", "", "path to downloaded artifact archive zip")
	destDir := fs.String("dest", "dist-in", "extraction directory")
	digestOut := fs.String("digest-out", "", "optional path to write verified archive sha256")
	if err := fs.Parse(args); err != nil {
		return err
	}
	sha, err := signing.ExtractVerifiedArtifactZip(*zipPath, *destDir)
	if err != nil {
		return err
	}
	if *digestOut != "" {
		return os.WriteFile(*digestOut, []byte(sha+"\n"), 0o600)
	}
	fmt.Println(sha)
	return nil
}

func runPreflight(args []string) error {
	fs := flag.NewFlagSet("preflight", flag.ContinueOnError)
	mode := fs.String("mode", string(signing.ModeDisabled), "policy mode: disabled|required")
	repo := fs.String("repo", os.Getenv("GITHUB_REPOSITORY"), "github.repository")
	repoID := fs.String("repo-id", os.Getenv("GITHUB_REPOSITORY_ID"), "github.repository_id")
	wfRef := fs.String("workflow-ref", os.Getenv("GITHUB_WORKFLOW_REF"), "github.workflow_ref")
	runID := fs.String("run-id", os.Getenv("GITHUB_RUN_ID"), "github.run_id")
	runAttempt := fs.String("run-attempt", os.Getenv("GITHUB_RUN_ATTEMPT"), "github.run_attempt")
	ref := fs.String("ref", os.Getenv("GITHUB_REF"), "github.ref")
	sha := fs.String("sha", os.Getenv("GITHUB_SHA"), "github.sha")
	tagSHA := fs.String("resolved-tag-sha", os.Getenv("RESOLVED_TAG_SHA"), "git resolved tag commit sha")
	artifactID := fs.String("artifact-id", os.Getenv("INPUT_ARTIFACT_ID"), "github input artifact id")
	archiveDigest := fs.String("archive-digest", os.Getenv("INPUT_ARCHIVE_DIGEST"), "downloaded artifact archive zip sha256")
	inputDir := fs.String("input-dir", ".", "build input directory")
	manifestRel := fs.String("manifest-rel", "targets.json", "relative path to typed targets.json inside input-dir")
	outPath := fs.String("out", "signing-request.json", "output untrusted secret-free request JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if !filepath.IsLocal(*manifestRel) {
		return fmt.Errorf("manifest-rel %q must be a local relative path inside input-dir", *manifestRel)
	}
	targetsPath := filepath.Join(*inputDir, filepath.FromSlash(*manifestRel))
	raw, err := signing.ReadSigningJSON(*inputDir, *manifestRel)
	if err != nil {
		return fmt.Errorf("read targets manifest %s: %w", targetsPath, err)
	}
	var targets []signing.TargetSpec
	if err := json.Unmarshal(raw, &targets); err != nil {
		return fmt.Errorf("parse targets manifest: %w", err)
	}

	ctx := signing.SigningContext{
		Repository:         *repo,
		RepositoryID:       *repoID,
		WorkflowRef:        *wfRef,
		RunID:              *runID,
		RunAttempt:         *runAttempt,
		SourceRef:          *ref,
		SourceSHA:          *sha,
		ResolvedTagSHA:     *tagSHA,
		InputArtifactID:    *artifactID,
		InputArchiveDigest: *archiveDigest,
	}
	req, _, err := signing.PrepareSigningRequest(ctx, *manifestRel, signing.PolicyMode(*mode), *inputDir, targets)
	if err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(*outPath, append(encoded, '\n'), 0o600)
}

// The finalizer receives the existing caller-owned output base (which also
// contains its request). All generated platform directories and receipt names
// must be absent before any packaging begins; never follow an output symlink.
func openFinalizerOutput(dir string) (*os.Root, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil || real != abs {
		return nil, fmt.Errorf("finalizer output must be an existing physical directory")
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"linux", "darwin", "windows", "checksums.txt", "release-receipt.json"} {
		if _, err := root.Lstat(name); !os.IsNotExist(err) {
			_ = root.Close()
			return nil, fmt.Errorf("finalizer destination %q must be new", name)
		}
	}
	return root, nil
}

func writeNewReceipt(root *os.Root, name string, data []byte) error {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func runFinalizeDisabled(args []string) error {
	fs := flag.NewFlagSet("finalize-disabled", flag.ContinueOnError)
	reqPath := fs.String("request", "signing-request.json", "signing-request JSON")
	inputDir := fs.String("input-dir", ".", "input directory")
	outDir := fs.String("out-dir", "dist-final", "output directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw, err := signing.ReadSigningJSON(filepath.Dir(*reqPath), filepath.Base(*reqPath))
	if err != nil {
		return err
	}
	var req signing.SigningRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return err
	}
	if req.PolicyMode != signing.ModeDisabled {
		return fmt.Errorf("finalize-disabled only permits signing_mode=disabled (got %q)", req.PolicyMode)
	}
	if _, err := signing.ValidateTargetInventory(*inputDir, req.TargetManifestRelPath, req.Targets, signing.ModeDisabled); err != nil {
		return err
	}
	root, err := openFinalizerOutput(*outDir)
	if err != nil {
		return err
	}
	defer root.Close()
	var all []signing.SignedAssetRecord
	for _, osName := range []string{"linux", "darwin", "windows"} {
		recs, err := signing.PackageAndVerifyPlatform(signing.ApprovedRepoPolicy{Repository: req.Repository}, signing.ModeDisabled, signing.CredentialSet{}, osName, req.Targets, *inputDir, filepath.Join(*outDir, osName), nil, nil, nil)
		if err != nil {
			return err
		}
		all = append(all, recs...)
	}
	receipt, err := signing.FinalizeReleaseChecksums(req, map[string]string{
		"linux":   filepath.Join(*outDir, "linux"),
		"darwin":  filepath.Join(*outDir, "darwin"),
		"windows": filepath.Join(*outDir, "windows"),
	}, all)
	if err != nil {
		return err
	}
	if err := writeNewReceipt(root, "checksums.txt", []byte(receipt.ChecksumsTxt)); err != nil {
		return err
	}
	recBytes, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	return writeNewReceipt(root, "release-receipt.json", append(recBytes, '\n'))
}

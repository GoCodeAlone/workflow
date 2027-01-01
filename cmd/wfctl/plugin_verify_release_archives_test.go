package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

func TestVerifyReleaseArchivesCommandLocalProof(t *testing.T) {
	root := t.TempDir()
	write := func(name string, b []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	binary := []byte("benign fixture, never executed")
	write("built", binary)
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "tool", Mode: 0755, Size: int64(len(binary)), Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binary); err != nil {
		t.Fatal(err)
	}
	if tw.Close() != nil || gz.Close() != nil {
		t.Fatal("fixture archive close")
	}
	write("tool-linux-amd64.tar.gz", archive.Bytes())
	plan := plugincustody.ReleasePlan{
		Schema: "workflow.release-archive-plan.v1",
		Archives: []plugincustody.ReleasePlanArchive{{
			Target: "linux-amd64", Path: "tool-linux-amd64.tar.gz", Bytes: int64(archive.Len()),
			SHA256:  fmt.Sprintf("sha256:%x", sha256.Sum256(archive.Bytes())),
			Members: []plugincustody.ReleasePlanMember{{Name: "tool", Path: "built", Role: "binary", Mode: 0755}},
		}},
		Metadata: []plugincustody.ReleasePlanMetadata{},
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	write("plan.json", raw)
	var out bytes.Buffer
	if err := verifyReleaseArchivesCommand([]string{"--plan", "plan.json", root}, &out); err != nil ||
		out.String() != "{\"schema\":\"workflow.release-archive-proof.v1\",\"archives\":1,\"members\":1,\"metadata\":0}\n" {
		t.Fatalf("unexpected proof: %s %v", out.String(), err)
	}
	write("built", []byte("different fixture"))
	out.Reset()
	if err := verifyReleaseArchivesCommand([]string{"--plan", "plan.json", root}, &out); err == nil ||
		err.Error() != "release_archive_verification_refused" || out.Len() != 0 {
		t.Fatal("failed comparison emitted a proof or unsafe error")
	}
	if err := verifyReleaseArchivesCommand([]string{"--bad", "secret-value", root}, &out); err == nil || out.Len() != 0 {
		t.Fatal("invalid arguments accepted")
	}
}

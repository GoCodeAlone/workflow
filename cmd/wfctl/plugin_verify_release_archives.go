package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

func runPluginVerifyReleaseArchives(args []string) error {
	return verifyReleaseArchivesCommand(args, os.Stdout)
}

func verifyReleaseArchivesCommand(args []string, out io.Writer) error {
	if len(args) != 3 || args[0] != "--plan" || args[1] == "" || args[2] == "" || out == nil {
		return errors.New("usage: wfctl plugin verify-release-archives --plan <relative-plan.json> <owned-root>")
	}
	proof, err := plugincustody.VerifyReleasePlan(context.Background(), args[2], args[1])
	if err != nil {
		return errors.New("release_archive_verification_refused")
	}
	report := struct {
		Schema string `json:"schema"`
		plugincustody.ReleasePlanProof
	}{Schema: "workflow.release-archive-proof.v1", ReleasePlanProof: proof}
	if json.NewEncoder(out).Encode(report) != nil {
		return errors.New("release_archive_report_unavailable")
	}
	return nil
}

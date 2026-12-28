package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"

	"github.com/GoCodeAlone/workflow/plugin/external/sdk"
)

type provider struct{}
type legacyStep struct{}

func (*provider) Manifest() sdk.PluginManifest {
	return sdk.PluginManifest{Name: "record-fixture", Version: "0.1.0", Author: "workflow-tests"}
}

func (*provider) StepTypes() []string {
	return []string{"step.record_fixture", "step.record_fixture_aux"}
}

func (*provider) CreateStep(stepType, _ string, _ map[string]any) (sdk.StepInstance, error) {
	if stepType != "step.record_fixture" && stepType != "step.record_fixture_aux" {
		return nil, errors.New("unknown legacy fixture step")
	}
	return &legacyStep{}, nil
}

func (*legacyStep) Execute(_ context.Context, _ map[string]any, _ map[string]map[string]any, _, _, config map[string]any) (*sdk.StepResult, error) {
	path, _ := config["audit_path"].(string)
	if path == "" {
		return nil, errors.New("legacy fixture audit path required")
	}
	if err := writeLegacyAudit(path+".legacy-executed", "legacy-executed"); err != nil {
		return nil, err
	}
	return &sdk.StepResult{Output: map[string]any{"ready": true, "source": "legacy-sdk"}}, nil
}

func writeLegacyAudit(path, mode string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(file).Encode(map[string]any{"pid": strconv.Itoa(os.Getpid()), "mode": mode, "argv": os.Args})
	return errors.Join(err, file.Close())
}

func main() {
	if path := os.Getenv("WFCTL_RECORD_FIXTURE_STARTUP"); path != "" {
		if err := writeLegacyAudit(path, "startup"); err != nil {
			os.Exit(1)
		}
	}
	// Deliberately preserves the supported legacy default: no completion option.
	sdk.Serve(&provider{})
}

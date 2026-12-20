package main

import "github.com/GoCodeAlone/workflow/plugin/external/sdk"

type provider struct{}

func (*provider) Manifest() sdk.PluginManifest {
	return sdk.PluginManifest{Name: "record-fixture", Version: "0.1.0", Author: "workflow-tests"}
}

func main() {
	// Deliberately preserves the supported legacy default: no completion option.
	sdk.Serve(&provider{})
}

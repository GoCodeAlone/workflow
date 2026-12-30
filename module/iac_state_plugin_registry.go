package module

import (
	"fmt"

	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
)

// reservedIaCStateBackends are the in-core names a plugin may never claim.
var reservedIaCStateBackends = map[string]struct{}{
	"memory":     {},
	"filesystem": {},
	"postgres":   {},
}

// RegisterIaCStateBackend cannot admit an unscoped backend into an application.
//
// Deprecated: construct a PluginBackendRegistry, use RegisterBatch, and Bind
// it to the owning application. The old process-global registration cannot
// safely express ownership and now returns an explicit migration error.
func RegisterIaCStateBackend(name string, client pb.IaCStateBackendClient) error {
	return fmt.Errorf("iac.state backend registration %q requires an application-scoped PluginBackendRegistry", name)
}

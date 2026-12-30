package module

import (
	"fmt"

	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
)

// reservedKubernetesBackendTypes are the in-core names a plugin may never claim.
var reservedKubernetesBackendTypes = map[string]struct{}{
	"kind": {},
	"k3s":  {},
	"eks":  {},
	"aks":  {},
}

// RegisterKubernetesBackendClient cannot admit an unscoped backend into an application.
//
// Deprecated: construct a PluginBackendRegistry, use RegisterBatch, and Bind
// it to the owning application. The old process-global registration cannot
// safely express ownership and now returns an explicit migration error.
func RegisterKubernetesBackendClient(name string, client pb.ResourceDriverClient) error {
	return fmt.Errorf("kubernetes backend registration %q requires an application-scoped PluginBackendRegistry", name)
}

package plugin

import (
	"reflect"
	"strings"
	"testing"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/capability"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/deploy"
	"github.com/GoCodeAlone/workflow/schema"
)

type atomicBoundaryPlugin struct {
	fullPlugin
	contracts []capability.Contract
}

func (p *atomicBoundaryPlugin) Capabilities() []capability.Contract { return p.contracts }

func (p *atomicBoundaryPlugin) ModuleSchemas() []*schema.ModuleSchema {
	return []*schema.ModuleSchema{{Type: "atomic.candidate-module"}}
}

func (p *atomicBoundaryPlugin) StepSchemas() []*schema.StepSchema {
	return []*schema.StepSchema{{Type: "atomic.candidate-step"}}
}

func (p *atomicBoundaryPlugin) WiringHooks() []WiringHook {
	return []WiringHook{{Name: "atomic.candidate-post-init", Hook: func(modular.Application, *config.WorkflowConfig) error {
		return nil
	}}}
}

func (p *atomicBoundaryPlugin) PreInitWiringHooks() []WiringHook {
	return []WiringHook{{Name: "atomic.candidate-pre-init", Hook: func(modular.Application, *config.WorkflowConfig) error {
		return nil
	}}}
}

func (p *atomicBoundaryPlugin) ConfigTransformHooks() []ConfigTransformHook {
	return []ConfigTransformHook{{Name: "atomic.candidate-transform", Hook: func(*config.WorkflowConfig) error {
		return nil
	}}}
}

func newAtomicBoundaryCandidate() *atomicBoundaryPlugin {
	p := &atomicBoundaryPlugin{
		fullPlugin: fullPlugin{
			BaseEnginePlugin: *makeEnginePlugin("atomic-candidate", "1.0.0", nil),
			modules: map[string]ModuleFactory{
				"atomic.candidate-module": func(string, map[string]any) modular.Module { return nil },
			},
			steps: map[string]StepFactory{
				"atomic.candidate-step": func(string, map[string]any, modular.Application) (any, error) { return nil, nil },
			},
			triggers: map[string]TriggerFactory{
				"atomic.candidate-trigger": func() any { return nil },
			},
			handlers: map[string]WorkflowHandlerFactory{
				"atomic.candidate-handler": func() any { return nil },
			},
			deployTargets: map[string]deploy.DeployTarget{
				"atomic.candidate-target": &mockDeployTarget{name: "atomic.candidate-target"},
			},
			sidecarProviders: map[string]deploy.SidecarProvider{
				"atomic.candidate-sidecar": &mockSidecarProvider{typeName: "atomic.candidate-sidecar"},
			},
		},
		contracts: []capability.Contract{
			{Name: "atomic.candidate-contract", InterfaceType: reflect.TypeOf((*any)(nil)).Elem()},
		},
	}
	p.Manifest.Capabilities = []CapabilityDecl{
		{Name: "atomic.candidate-contract", Role: "provider"},
		{Name: "atomic.incumbent-contract", Role: "provider", Priority: 99},
	}
	p.Manifest.OverridableTypes = []string{"atomic.future-override"}
	p.Manifest.StepSchemas = []*schema.StepSchema{{Type: "atomic.candidate-manifest-step"}}
	return p
}

// A rejected plugin must leave no partial contributions or authority that
// changes how an unrelated plugin resolves a service, provider or factory.
// Late collisions and capability failures exercise independent failure phases.
func TestPluginLoaderRejectedPluginAtomicContributionBoundary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*atomicBoundaryPlugin, deploy.SidecarProvider)
		wantErr string
	}{
		{
			name: "late_sidecar_conflict",
			mutate: func(p *atomicBoundaryPlugin, incumbent deploy.SidecarProvider) {
				p.sidecarProviders["atomic.incumbent-sidecar"] = incumbent
			},
			wantErr: "sidecar provider",
		},
		{
			name: "unknown_capability_provider",
			mutate: func(p *atomicBoundaryPlugin, _ deploy.SidecarProvider) {
				p.Manifest.Capabilities = append(p.Manifest.Capabilities, CapabilityDecl{
					Name: "atomic.missing-contract", Role: "provider",
				})
			},
			wantErr: "not a registered capability",
		},
		{
			name: "conflicting_capability_contract",
			mutate: func(p *atomicBoundaryPlugin, _ deploy.SidecarProvider) {
				p.contracts = append(p.contracts, capability.Contract{
					Name: "atomic.incumbent-contract", InterfaceType: reflect.TypeOf((*error)(nil)).Elem(),
				})
			},
			wantErr: "different interface type",
		},
		{name: "matched_healthy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loader := newTestEngineLoader()
			inc := &mockSidecarProvider{typeName: "atomic.incumbent-sidecar"}
			incumbent := &fullPlugin{
				BaseEnginePlugin: *makeEnginePlugin("atomic-incumbent", "1.0.0", nil),
				sidecarProviders: map[string]deploy.SidecarProvider{"atomic.incumbent-sidecar": inc},
			}
			reg := loader.CapabilityRegistry()
			if err := reg.RegisterContract(capability.Contract{
				Name: "atomic.incumbent-contract", InterfaceType: reflect.TypeOf((*any)(nil)).Elem(),
			}); err != nil {
				t.Fatal(err)
			}
			incumbent.Manifest.Capabilities = []CapabilityDecl{{Name: "atomic.incumbent-contract", Role: "provider", Priority: 1}}
			if err := loader.LoadPlugin(incumbent); err != nil {
				t.Fatal(err)
			}

			if tc.mutate != nil {
				candidate := newAtomicBoundaryCandidate()
				tc.mutate(candidate, inc)
				err := loader.LoadPlugin(candidate)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("wrong refusal: %v", err)
				}
				var leaked []string
				if _, ok := reg.ContractFor("atomic.candidate-contract"); ok {
					leaked = append(leaked, "contract")
				}
				if reg.HasProvider("atomic.candidate-contract") {
					leaked = append(leaked, "provider")
				}
				if providers := reg.ListProviders("atomic.incumbent-contract"); len(providers) != 1 || providers[0].PluginName != "atomic-incumbent" {
					leaked = append(leaked, "incumbent provider")
				}
				if len(loader.ModuleFactories()) != 0 || len(loader.StepFactories()) != 0 ||
					len(loader.TriggerFactories()) != 0 || len(loader.WorkflowHandlerFactories()) != 0 ||
					len(loader.DeployTargets()) != 0 || len(loader.SidecarProviders()) != 1 {
					leaked = append(leaked, "factory")
				}
				if loader.SidecarProviders()["atomic.incumbent-sidecar"] != inc {
					leaked = append(leaked, "incumbent sidecar")
				}
				if loader.schemaRegistry.Get("atomic.candidate-module") != nil ||
					loader.StepSchemaRegistry().Get("atomic.candidate-step") != nil ||
					loader.StepSchemaRegistry().Get("atomic.candidate-manifest-step") != nil {
					leaked = append(leaked, "schema")
				}
				if len(loader.WiringHooks()) != 0 || len(loader.PreInitWiringHooks()) != 0 || len(loader.ConfigTransformHooks()) != 0 {
					leaked = append(leaked, "hook")
				}
				if len(loader.LoadedPlugins()) != 1 || loader.OverridableTypes()["atomic.future-override"] {
					leaked = append(leaked, "plugin or override")
				}
				if len(leaked) > 0 {
					t.Fatalf("rejected plugin leaked contributions: %v", leaked)
				}
			}

			// The identical healthy contribution set (without the refusal)
			// must work, including after a failed plugin registration.
			if err := loader.LoadPlugin(newAtomicBoundaryCandidate()); err != nil {
				t.Fatalf("matched healthy plugin refused: %v", err)
			}
			best, err := reg.Resolve("atomic.incumbent-contract")
			if err != nil || best.PluginName != "atomic-candidate" || !reg.HasProvider("atomic.candidate-contract") ||
				len(loader.ModuleFactories()) != 1 || len(loader.StepFactories()) != 1 ||
				len(loader.TriggerFactories()) != 1 || len(loader.WorkflowHandlerFactories()) != 1 ||
				len(loader.DeployTargets()) != 1 || len(loader.SidecarProviders()) != 2 ||
				loader.schemaRegistry.Get("atomic.candidate-module") == nil ||
				loader.StepSchemaRegistry().Get("atomic.candidate-step") == nil ||
				loader.StepSchemaRegistry().Get("atomic.candidate-manifest-step") == nil ||
				len(loader.WiringHooks()) != 1 || len(loader.PreInitWiringHooks()) != 1 || len(loader.ConfigTransformHooks()) != 1 ||
				len(loader.LoadedPlugins()) != 2 || !loader.OverridableTypes()["atomic.future-override"] {
				t.Fatal("matched healthy plugin did not commit all contributions")
			}
		})
	}
}

type atomicGetterMutationPlugin struct {
	*atomicBoundaryPlugin
	mutate func()
}

func (p *atomicGetterMutationPlugin) ModuleSchemas() []*schema.ModuleSchema {
	p.mutate()
	return p.atomicBoundaryPlugin.ModuleSchemas()
}

// The loader owns the contribution snapshots it validated. A later plugin
// getter must not alter a previously returned map, including when explicit
// override is intentionally allowed.
func TestPluginLoaderContributionCaptureBoundary(t *testing.T) {
	const key = "atomic.incumbent-factory"
	for _, override := range []bool{false, true} {
		name := "late_getter_cannot_replace_incumbent"
		if override {
			name = "explicit_override_uses_captured_factory"
		}
		t.Run(name, func(t *testing.T) {
			loader := newTestEngineLoader()
			inc := &fullPlugin{
				BaseEnginePlugin: *makeEnginePlugin("capture-incumbent", "1.0.0", nil),
				modules:          map[string]ModuleFactory{key: func(string, map[string]any) modular.Module { return nil }},
				steps: map[string]StepFactory{key: func(string, map[string]any, modular.Application) (any, error) {
					return "incumbent", nil
				}},
				triggers:         map[string]TriggerFactory{key: func() any { return "incumbent" }},
				handlers:         map[string]WorkflowHandlerFactory{key: func() any { return "incumbent" }},
				deployTargets:    map[string]deploy.DeployTarget{key: &mockDeployTarget{name: "incumbent"}},
				sidecarProviders: map[string]deploy.SidecarProvider{key: &mockSidecarProvider{typeName: "incumbent"}},
			}
			if err := loader.LoadPlugin(inc); err != nil {
				t.Fatal(err)
			}
			candidate := newAtomicBoundaryCandidate()
			// This fixture tests only map ownership, not capability failures.
			candidate.Manifest.Capabilities = nil
			wantModule := inc.modules[key]
			wantTarget := inc.deployTargets[key]
			wantSidecar := inc.sidecarProviders[key]
			want := "incumbent"
			if override {
				wantModule = func(string, map[string]any) modular.Module { return nil }
				wantTarget = &mockDeployTarget{name: "candidate"}
				wantSidecar = &mockSidecarProvider{typeName: "candidate"}
				want = "candidate"
				candidate.modules[key] = wantModule
				candidate.steps[key] = func(string, map[string]any, modular.Application) (any, error) { return "candidate", nil }
				candidate.triggers[key] = func() any { return "candidate" }
				candidate.handlers[key] = func() any { return "candidate" }
				candidate.deployTargets[key] = wantTarget
				candidate.sidecarProviders[key] = wantSidecar
			}
			mutations := 0
			mutating := &atomicGetterMutationPlugin{
				atomicBoundaryPlugin: candidate,
				mutate: func() {
					mutations++
					candidate.modules[key] = nil
					candidate.steps[key] = nil
					candidate.triggers[key] = nil
					candidate.handlers[key] = nil
					candidate.deployTargets[key] = nil
					candidate.sidecarProviders[key] = nil
				},
			}
			var err error
			if override {
				err = loader.LoadPluginWithOverride(mutating)
			} else {
				err = loader.LoadPlugin(mutating)
			}
			if err != nil {
				t.Fatalf("captured valid contributions refused: %v", err)
			}
			if mutations != 1 {
				t.Fatalf("later getter called %d times, want once", mutations)
			}
			mod := loader.ModuleFactories()[key]
			step := loader.StepFactories()[key]
			trigger := loader.TriggerFactories()[key]
			handler := loader.WorkflowHandlerFactories()[key]
			if mod == nil || reflect.ValueOf(mod).Pointer() != reflect.ValueOf(wantModule).Pointer() ||
				step == nil || trigger == nil || handler == nil ||
				loader.DeployTargets()[key] != wantTarget || loader.SidecarProviders()[key] != wantSidecar {
				t.Fatal("later getter changed a captured factory registration")
			}
			stepValue, err := step("", nil, nil)
			if err != nil || stepValue != want || trigger() != want || handler() != want {
				t.Fatalf("captured factories did not retain %q behavior", want)
			}
			if len(loader.LoadedPlugins()) != 2 ||
				len(loader.ModuleFactories()) != 2 || len(loader.StepFactories()) != 2 ||
				len(loader.TriggerFactories()) != 2 || len(loader.WorkflowHandlerFactories()) != 2 ||
				len(loader.DeployTargets()) != 2 || len(loader.SidecarProviders()) != 2 {
				t.Fatal("healthy candidate contributions did not commit from captured maps")
			}
		})
	}
}

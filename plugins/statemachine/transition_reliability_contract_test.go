package statemachine

import (
	"path/filepath"
	"testing"

	"github.com/GoCodeAlone/workflow/module"
	"gopkg.in/yaml.v3"
)

// Exercise the same lifecycle oracle through direct Go, a Go-configured module
// step, and parsed YAML resolved through the registered plugin step factory.
func TestTransitionPersistenceContractAcrossEntrypoints(t *testing.T) {
	for _, entry := range []string{"go", "go-step", "registered-yaml"} {
		for _, fail := range []bool{false, true} {
			name := entry + "/success"
			if fail {
				name = entry + "/write-refused"
			}
			t.Run(name, func(t *testing.T) {
				app := module.NewMockApplication()
				dbModule := module.NewWorkflowDatabase("fsm-db", module.DatabaseConfig{
					Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "fsm.db"), MaxOpenConns: 1,
				})
				t.Cleanup(func() { _ = dbModule.Close() })
				if err := dbModule.Init(app); err != nil {
					t.Fatal(err)
				}
				store := module.NewPersistenceStore("fsm-store", "fsm-db")
				store.SetEncryptor(nil)
				if err := store.Init(app); err != nil {
					t.Fatal(err)
				}
				engine := module.NewStateMachineEngine("fsm")
				engine.SetPersistence(store)
				if err := engine.RegisterDefinition(&module.StateMachineDefinition{
					Name: "order", InitialState: "new",
					States:      map[string]*module.State{"new": {Name: "new"}, "done": {Name: "done", IsFinal: true}},
					Transitions: map[string]*module.Transition{"finish": {Name: "finish", FromState: "new", ToState: "done"}},
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := engine.CreateWorkflow("order", "order-1", nil); err != nil {
					t.Fatal(err)
				}
				if err := app.RegisterService("fsm", engine); err != nil {
					t.Fatal(err)
				}
				if fail {
					db, err := dbModule.Open()
					if err != nil {
						t.Fatal(err)
					}
					if _, err := db.Exec(`CREATE TRIGGER refuse_transition BEFORE UPDATE OF current_state ON workflow_instances
						WHEN NEW.current_state <> OLD.current_state
						BEGIN SELECT RAISE(ABORT, 'synthetic transition refusal'); END`); err != nil {
						t.Fatal(err)
					}
				}
				var transitionErr error
				switch entry {
				case "go":
					transitionErr = engine.TriggerTransition(t.Context(), "order-1", "finish", nil)
				case "go-step":
					step, err := module.NewStateMachineTransitionStepFactory()("finish", map[string]any{
						"statemachine": "fsm", "entity_id": "order-1", "event": "finish", "fail_on_error": true,
					}, app)
					if err != nil {
						t.Fatal(err)
					}
					_, transitionErr = step.Execute(t.Context(), module.NewPipelineContext(nil, nil))
				case "registered-yaml":
					var cfg struct {
						Type   string         `yaml:"type"`
						Config map[string]any `yaml:"config"`
					}
					if err := yaml.Unmarshal([]byte("type: step.statemachine_transition\nconfig:\n  statemachine: fsm\n  entity_id: order-1\n  event: finish\n  fail_on_error: true\n"), &cfg); err != nil {
						t.Fatal(err)
					}
					factory := New().StepFactories()[cfg.Type]
					if factory == nil {
						t.Fatal("registered YAML step factory missing")
					}
					raw, err := factory("finish", cfg.Config, app)
					if err != nil {
						t.Fatal(err)
					}
					step, ok := raw.(module.PipelineStep)
					if !ok {
						t.Fatal("registered factory did not return PipelineStep")
					}
					_, transitionErr = step.Execute(t.Context(), module.NewPipelineContext(nil, nil))
				}
				if (transitionErr != nil) != fail {
					t.Errorf("transition error = %v, want failure=%t", transitionErr, fail)
				}
				want := "done"
				if fail {
					want = "new"
				}
				instance, err := engine.GetInstance("order-1")
				if err != nil || instance.CurrentState != want || instance.Completed == fail {
					t.Errorf("memory state mismatch: %+v err=%v", instance, err)
				}
				rows, err := store.LoadWorkflowInstances("order")
				if err != nil || len(rows) != 1 || rows[0].CurrentState != want || rows[0].Completed == fail {
					t.Errorf("durable state mismatch: %+v err=%v", rows, err)
				}
			})
		}
	}
}

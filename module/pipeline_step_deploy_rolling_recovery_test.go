package module_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/module"
	"github.com/GoCodeAlone/workflow/plugins/cicd"
)

const rollingPreviousImage = "catalog:previous"

type rollingRecoveryDriver struct {
	calls     []string
	updates   []error
	healthErr error
}

func (d *rollingRecoveryDriver) CurrentImage(context.Context) (string, error) {
	d.calls = append(d.calls, "current")
	return rollingPreviousImage, nil
}

func (d *rollingRecoveryDriver) ReplicaCount(context.Context) (int, error) {
	d.calls = append(d.calls, "replicas")
	return 2, nil
}

func (d *rollingRecoveryDriver) Update(_ context.Context, image string) error {
	d.calls = append(d.calls, "update "+image)
	if len(d.updates) == 0 {
		return errors.New("unexpected extra update")
	}
	err := d.updates[0]
	d.updates = d.updates[1:]
	return err
}

func (d *rollingRecoveryDriver) HealthCheck(_ context.Context, path string) error {
	d.calls = append(d.calls, "health "+path)
	return d.healthErr
}

type rollingRecoveryApp struct {
	*module.MockApplication
	driver *rollingRecoveryDriver
}

func (a *rollingRecoveryApp) SvcRegistry() modular.ServiceRegistry {
	a.driver.calls = append(a.driver.calls, "registry")
	return a.MockApplication.SvcRegistry()
}

func TestDeployRollingRecovery(t *testing.T) {
	factory := cicd.New().StepFactories()["step.deploy_rolling"]
	if factory == nil {
		t.Fatal("missing registered step.deploy_rolling factory")
	}
	const service = "catalog-blue"
	const target = "catalog:candidate"
	const path = "/ready/catalog"
	const update = "update " + target
	const check = "health " + path
	const restore = "update " + rollingPreviousImage
	updateErr := errors.New("candidate update refused")
	healthErr := errors.New("candidate unhealthy")
	restoreErr := errors.New("previous image refused")

	for _, tc := range []struct {
		name                    string
		rollback, missing       bool
		initial, health, second error
		afterUpdate             []string
	}{
		{name: "health-and-restore-fail", rollback: true, health: healthErr, second: restoreErr, afterUpdate: []string{check, restore}},
		{name: "update-and-restore-fail", rollback: true, initial: updateErr, second: restoreErr, afterUpdate: []string{restore}},
		{name: "health-restored", rollback: true, health: healthErr, afterUpdate: []string{check, restore}},
		{name: "update-restored", rollback: true, initial: updateErr, afterUpdate: []string{restore}},
		{name: "health-rollback-disabled", health: healthErr, afterUpdate: []string{check}},
		{name: "update-rollback-disabled", initial: updateErr},
		{name: "healthy-two-batches", rollback: true, afterUpdate: []string{check, update, check}},
		{name: "missing-exact-service", rollback: true, missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver := &rollingRecoveryDriver{updates: []error{tc.initial, tc.second}, healthErr: tc.health}
			app := &rollingRecoveryApp{MockApplication: module.NewMockApplication(), driver: driver}
			registered := service
			if tc.missing {
				registered += "-other"
			}
			if err := app.RegisterService(registered, driver); err != nil {
				t.Fatal(err)
			}
			raw, err := factory("roll", map[string]any{
				"service":             service,
				"image":               target,
				"max_surge":           1,
				"health_check":        map[string]any{"path": path},
				"rollback_on_failure": tc.rollback,
			}, app)
			if err != nil {
				t.Fatal(err)
			}
			step, ok := raw.(module.PipelineStep)
			if !ok {
				t.Fatalf("registered factory returned %T", raw)
			}
			result, err := step.Execute(t.Context(), module.NewPipelineContext(nil, nil))
			want := []string{"registry"}
			if !tc.missing {
				want = append(want, "current", "replicas", update)
				want = append(want, tc.afterUpdate...)
			}
			if !slices.Equal(driver.calls, want) {
				t.Errorf("calls %q, want %q", driver.calls, want)
			}
			if tc.missing {
				if result != nil || err == nil || !strings.Contains(err.Error(), "service \""+service+"\" not found") {
					t.Errorf("missing service: result=%v err=%v", result, err)
				}
				return
			}
			primary := tc.initial
			if primary == nil {
				primary = tc.health
			}
			if primary == nil {
				if err != nil || result == nil {
					t.Fatalf("healthy deployment: result=%v err=%v", result, err)
				}
				for key, value := range map[string]any{
					"success": true, "service": service, "image": target,
					"previous_image": rollingPreviousImage, "replicas_updated": 2, "batches": 2,
				} {
					if got := result.Output[key]; got != value {
						t.Errorf("output %s = %v, want %v", key, got, value)
					}
				}
				return
			}
			if result != nil {
				t.Errorf("unexpected deployment result: %v", result)
			}
			if !errors.Is(err, primary) {
				t.Errorf("missing primary cause %v in %v", primary, err)
			}
			if errors.Is(err, restoreErr) != (tc.second != nil) {
				t.Errorf("restoration cause mismatch: %v", err)
			}
			if err == nil {
				return
			}
			msg := strings.ToLower(err.Error())
			if tc.second != nil || !tc.rollback {
				for _, claim := range []string{"rolled back", "rollback succeeded", "rollback successful", "successfully restored"} {
					if strings.Contains(msg, claim) {
						t.Errorf("false recovery claim %q in %v", claim, err)
					}
				}
			} else if tc.health != nil && !strings.Contains(msg, "rolled back") {
				t.Errorf("lost successful rollback report: %v", err)
			}
		})
	}
}

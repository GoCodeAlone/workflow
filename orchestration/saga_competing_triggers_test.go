package orchestration

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSagaCompetingTimeoutAndExplicitTrigger(t *testing.T) {
	for _, order := range []string{"explicit-first", "timeout-first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkSagaCompetingTriggers(t, order)
			})
		})
	}
}

func checkSagaCompetingTriggers(t *testing.T, order string) {
	t.Helper()
	const id = "order-429"
	c := NewCoordinator(newTestLogger())
	cfg := SagaConfig{Enabled: true, Timeout: time.Minute, CompensationOrder: "reverse", TrackCompensation: true}
	start := c.StartSaga(id, "checkout", cfg)
	steps := []CompletedStep{
		{Name: "reserve", Output: map[string]any{"item": "book"}, CompletedAt: time.Now()},
		{Name: "charge", Output: map[string]any{"amount": 10}, CompletedAt: time.Now()},
	}
	release := CompensationStep{StepName: "reserve", Type: "release"}
	refund := CompensationStep{StepName: "charge", Type: "refund"}
	require.NoError(t, c.RecordStepCompleted(id, steps[0], &release))
	require.NoError(t, c.RecordStepCompleted(id, steps[1], &refund))
	wantPlan := &CompensationPlan{SagaID: id, Steps: []CompensationAction{
		{StepName: "charge", Compensation: refund, StepOutput: steps[1].Output},
		{StepName: "reserve", Compensation: release, StepOutput: steps[0].Output},
	}}
	want := &SagaState{
		ID: id, PipelineName: "checkout", Config: cfg, StartedAt: start.StartedAt,
		Status: SagaRunning, CompletedSteps: steps,
	}
	checkState := func() {
		t.Helper()
		state, err := c.GetState(id)
		require.NoError(t, err)
		require.Equal(t, want, state)
	}

	// Advance virtual time past the configured timeout. The caller still
	// explicitly requests compensation in both paths.
	<-time.After(cfg.Timeout + time.Nanosecond)
	expired, err := c.IsTimedOut(id)
	require.NoError(t, err)
	require.True(t, expired)
	checkState()

	ctx := t.Context()
	triggers := [...]func() (*CompensationPlan, error){
		func() (*CompensationPlan, error) {
			return c.TriggerCompensation(ctx, id, "ship", errors.New("shipment failed"))
		},
		func() (*CompensationPlan, error) { return c.TimeoutSaga(ctx, id) },
	}
	var plans [2]*CompensationPlan
	var errs [2]error
	invoke := func(i int) { plans[i], errs[i] = triggers[i]() }
	checkWinner := func(i int) {
		t.Helper()
		require.NoError(t, errs[i])
		require.Equal(t, wantPlan, plans[i])
		want.Status = SagaCompensating
		if i == 0 {
			want.FailedStep, want.FailureError = "ship", "shipment failed"
		} else {
			want.FailedStep, want.FailureError = "", "saga timed out after 1m0s"
		}
		checkState()
	}

	winner := 0
	if order == "concurrent" {
		gate := make(chan struct{})
		var callers sync.WaitGroup
		for i := range triggers {
			callers.Go(func() {
				<-gate
				invoke(i)
			})
		}
		synctest.Wait() // Both callers are blocked on the same gate.
		close(gate)
		callers.Wait()
		if errs[0] != nil {
			winner = 1
		}
	} else {
		if order == "timeout-first" {
			winner = 1
		}
		invoke(winner)
		checkWinner(winner)
		invoke(1 - winner)
	}
	checkWinner(winner)
	require.Nil(t, plans[1-winner])
	require.ErrorContains(t, errs[1-winner], "is not running (status: compensating)")
	require.ErrorContains(t, c.CompleteSaga(id), "is not running (status: compensating)")
	checkState()

	for i, name := range []string{"charge", "reserve"} {
		require.ErrorContains(t, c.FinishCompensation(id), fmt.Sprintf("incomplete compensation evidence (%d of 2)", i))
		checkState()
		<-time.After(time.Second)
		require.NoError(t, c.RecordCompensation(id, name, nil))
		want.CompensatedSteps = append(want.CompensatedSteps, CompensatedStep{Name: name, CompensatedAt: time.Now()})
		checkState()
	}
	<-time.After(time.Second)
	require.NoError(t, c.FinishCompensation(id))
	finished := time.Now()
	want.Status, want.CompletedAt = SagaCompensated, &finished
	checkState()
	<-time.After(time.Second)
	require.ErrorContains(t, c.FinishCompensation(id), "is not compensating (status: compensated)")
	checkState()
	require.Equal(t, wantPlan, plans[winner])
}

package workflow

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/modular/scheduler"
	"github.com/GoCodeAlone/workflow/config"
	modcompat "github.com/GoCodeAlone/workflow/plugins/modularcompat"
	"github.com/stretchr/testify/require"
)

// This tests the same public registered in-memory scheduler service through Go
// and parsed YAML engine configuration. Job callbacks are supplied through
// the service, not YAML. The module has no shared JobStore injection API:
// concurrent ResumeJob here tests revision custody in one scheduler, not a
// competing claim across independent schedulers or durable restart recovery.
func TestRegisteredModularSchedulerGoYAML(t *testing.T) {
	for _, mode := range []string{"Go", "YAML"} {
		t.Run(mode, func(t *testing.T) {
			cfg := &config.WorkflowConfig{Modules: []config.ModuleConfig{
				{Name: scheduler.ModuleName, Type: "scheduler.modular", Config: map[string]any{}},
			}}
			if mode == "YAML" {
				var err error
				cfg, err = config.LoadFromString("modules:\n  - name: scheduler\n    type: scheduler.modular\n    config: {}\n")
				require.NoError(t, err)
			}
			logger := slog.Default()
			app := modular.NewObservableApplication(modular.NewStdConfigProvider(nil), logger)
			type observed struct{ job, kind string }
			events := make(chan observed, 64)
			observer := modular.NewFunctionalObserver("registered-scheduler-parity", func(_ context.Context, event modular.CloudEvent) error {
				var data struct {
					JobID string `json:"job_id"`
				}
				if err := event.DataAs(&data); err != nil {
					return err
				}
				select {
				case events <- observed{data.JobID, event.Type()}:
					return nil
				default:
					return errors.New("test observer buffer full")
				}
			})
			require.NoError(t, app.RegisterObserver(observer, scheduler.EventTypeJobScheduled,
				scheduler.EventTypeJobStarted, scheduler.EventTypeJobCompleted,
				scheduler.EventTypeJobCancelled, scheduler.EventTypeJobFailed))
			t.Cleanup(func() { require.NoError(t, app.UnregisterObserver(observer)) })
			engine := NewStdEngine(app, logger)
			require.NoError(t, engine.LoadPlugin(modcompat.New()))
			require.NoError(t, engine.BuildFromConfig(cfg))
			var service *scheduler.SchedulerModule
			require.NoError(t, app.GetService(scheduler.ServiceName, &service))
			require.NotNil(t, service)
			require.Same(t, service, app.GetModule(scheduler.ModuleName))

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			get := func(id string) scheduler.Job {
				t.Helper()
				job, err := service.GetJob(id)
				require.NoError(t, err)
				return job
			}
			history := func(id string) []scheduler.JobExecution {
				t.Helper()
				rows, err := service.GetJobHistory(id)
				require.NoError(t, err)
				return rows
			}
			awaitTerminal := func(id string, state scheduler.JobStatus, count int) scheduler.Job {
				t.Helper()
				require.Eventually(t, func() bool {
					job, err := service.GetJob(id)
					if err != nil || job.Status != state {
						return false
					}
					rows, err := service.GetJobHistory(id)
					return err == nil && len(rows) == count &&
						rows[count-1].Status == string(state) && !rows[count-1].EndTime.IsZero()
				}, 8*time.Second, 10*time.Millisecond, "terminal state and execution missing: %s", id)
				return get(id)
			}
			schedule := func(id string, callback scheduler.JobFunc) {
				t.Helper()
				actual, err := service.ScheduleJob(scheduler.Job{
					ID: id, Name: id, RunAt: time.Now().Add(-time.Second), JobFunc: callback,
				})
				require.NoError(t, err)
				require.Equal(t, id, actual)
			}
			var pendingCalls, runningCalls, completedCalls, failedCalls, resumedCalls atomic.Int32
			schedule("pending", func(context.Context) error { pendingCalls.Add(1); return nil })
			pending := get("pending")
			require.Equal(t, scheduler.JobStatusPending, pending.Status)
			require.NoError(t, service.CancelJob(pending.ID))
			pendingCancelled := get(pending.ID)
			require.Equal(t, scheduler.JobStatusCancelled, pendingCancelled.Status)
			require.Empty(t, pendingCancelled.AttemptID)
			require.Greater(t, pendingCancelled.Revision, pending.Revision)

			require.NoError(t, engine.Start(ctx))
			stopped := false
			defer func() {
				if !stopped {
					require.NoError(t, engine.Stop(ctx))
				}
			}()
			entered := make(chan struct{}, 1)
			cancelSeen := make(chan error, 1)
			schedule("running", func(callbackCtx context.Context) error {
				if runningCalls.Add(1) != 1 {
					return errors.New("unexpected callback replay")
				}
				entered <- struct{}{}
				<-callbackCtx.Done()
				cancelSeen <- callbackCtx.Err()
				return callbackCtx.Err()
			})
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("running callback did not enter")
			}
			running := get("running")
			require.Equal(t, scheduler.JobStatusRunning, running.Status)
			require.NotEmpty(t, running.AttemptID)
			open := history(running.ID)
			require.Len(t, open, 1)
			require.Equal(t, running.AttemptID, open[0].AttemptID)
			require.Equal(t, string(scheduler.JobStatusRunning), open[0].Status)
			require.True(t, open[0].EndTime.IsZero())
			require.NoError(t, service.CancelJob(running.ID))
			select {
			case err := <-cancelSeen:
				require.ErrorIs(t, err, context.Canceled)
			case <-ctx.Done():
				t.Fatal("callback did not observe cancellation")
			}
			cancelled := awaitTerminal(running.ID, scheduler.JobStatusCancelled, 1)
			require.Equal(t, running.AttemptID, cancelled.AttemptID)
			require.Greater(t, cancelled.Revision, running.Revision)
			cancelledHistory := history(running.ID)
			require.Equal(t, open[0].StartTime, cancelledHistory[0].StartTime)
			require.Equal(t, running.AttemptID, cancelledHistory[0].AttemptID)
			require.NoError(t, service.CancelJob(running.ID))
			_, err := service.ResumeJob(cancelled)
			require.ErrorIs(t, err, scheduler.ErrJobTransition)
			require.Equal(t, cancelled.Revision, get(running.ID).Revision)
			require.Equal(t, cancelledHistory, history(running.ID))

			schedule("positive", func(context.Context) error { completedCalls.Add(1); return nil })
			completed := awaitTerminal("positive", scheduler.JobStatusCompleted, 1)
			require.NotEmpty(t, completed.AttemptID)
			require.Equal(t, completed.AttemptID, history(completed.ID)[0].AttemptID)
			_, err = service.ResumeJob(completed)
			require.ErrorIs(t, err, scheduler.ErrJobTransition)

			schedule("recover", func(context.Context) error { failedCalls.Add(1); return errors.New("synthetic failure") })
			failed := awaitTerminal("recover", scheduler.JobStatusFailed, 1)
			before := history(failed.ID)
			require.Equal(t, failed.AttemptID, before[0].AttemptID)
			require.Equal(t, "synthetic failure", before[0].Error)

			// Keep the winner pending while both calls race the exact same
			// failed revision. This avoids mistaking a subsequent worker
			// claim/terminal transition for rejection of the stale revision.
			future := time.Now().Add(time.Hour)
			resume := failed
			resume.NextRun = &future
			resume.JobFunc = func(context.Context) error { resumedCalls.Add(1); return nil }
			start := make(chan struct{})
			type result struct {
				id  string
				err error
			}
			results := make(chan result, 2)
			for range 2 {
				go func() {
					<-start
					id, err := service.ResumeJob(resume)
					results <- result{id, err}
				}()
			}
			close(start)
			accepted, refused := 0, 0
			for range 2 {
				select {
				case r := <-results:
					if r.err == nil {
						require.Equal(t, failed.ID, r.id)
						accepted++
					} else {
						require.Empty(t, r.id)
						require.ErrorIs(t, r.err, scheduler.ErrJobRevisionConflict)
						refused++
					}
				case <-ctx.Done():
					t.Fatal("same-revision resume did not finish")
				}
			}
			require.Equal(t, 1, accepted)
			require.Equal(t, 1, refused)
			winner := get(failed.ID)
			require.Equal(t, scheduler.JobStatusPending, winner.Status)
			require.Greater(t, winner.Revision, failed.Revision)
			require.Empty(t, winner.AttemptID)
			require.Equal(t, before, history(failed.ID))
			// Explicitly rebind the now-current revision as immediately due.
			now := time.Now()
			winner.NextRun = &now
			_, err = service.ResumeJob(winner)
			require.NoError(t, err)
			recovered := awaitTerminal(failed.ID, scheduler.JobStatusCompleted, 2)
			after := history(failed.ID)
			require.Equal(t, before[0], after[0])
			require.NotEmpty(t, recovered.AttemptID)
			require.NotEqual(t, failed.AttemptID, recovered.AttemptID)
			require.Equal(t, recovered.AttemptID, after[1].AttemptID)

			// Async observer delivery is evidence of actual emitted events,
			// not a pre-callback synchronization mechanism.
			expected := map[observed]bool{
				{"pending", scheduler.EventTypeJobScheduled}:  false,
				{"pending", scheduler.EventTypeJobCancelled}:  false,
				{"running", scheduler.EventTypeJobScheduled}:  false,
				{"running", scheduler.EventTypeJobStarted}:    false,
				{"running", scheduler.EventTypeJobCancelled}:  false,
				{"positive", scheduler.EventTypeJobScheduled}: false,
				{"positive", scheduler.EventTypeJobStarted}:   false,
				{"positive", scheduler.EventTypeJobCompleted}: false,
				{"recover", scheduler.EventTypeJobFailed}:     false,
				{"recover", scheduler.EventTypeJobCompleted}:  false,
			}
			remaining := len(expected)
			for remaining > 0 {
				select {
				case event := <-events:
					if seen, ok := expected[event]; ok && !seen {
						expected[event] = true
						remaining--
					}
				case <-ctx.Done():
					t.Fatalf("missing registered scheduler events: %v", expected)
				}
			}
			require.NoError(t, engine.Stop(ctx))
			stopped = true
			require.Zero(t, pendingCalls.Load())
			require.EqualValues(t, 1, runningCalls.Load())
			require.EqualValues(t, 1, completedCalls.Load())
			require.EqualValues(t, 1, failedCalls.Load())
			require.EqualValues(t, 1, resumedCalls.Load())
			require.Equal(t, pendingCancelled.Revision, get(pending.ID).Revision)
			empty, err := service.GetJobHistory(pending.ID)
			require.NoError(t, err)
			require.Empty(t, empty)
			require.Equal(t, cancelledHistory, history(running.ID))
			require.Equal(t, after, history(failed.ID))
		})
	}
}

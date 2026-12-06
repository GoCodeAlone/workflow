package main

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func recordPhaseTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestPipelineRecordPhaseNormalAndFailure(t *testing.T) {
	ctx := recordPhaseTestContext(t)
	value, err := runPipelineRecordPhaseValue(ctx, func() (int, error) { return 17, nil })
	if value != 17 || err != nil {
		t.Fatal(value, err)
	}
	want := errors.New("benign sink refusal")
	p := newPipelineRecordPhase(func() (int, error) { return 17, want })
	if value, err := p.wait(ctx); value != 0 || !errors.Is(err, want) {
		t.Fatal("operation error yielded a receipt", value, err)
	}
	if value, err := p.wait(ctx); value != 0 || !errors.Is(err, want) {
		t.Fatal("repeated join repaired operation error", value, err)
	}
}

type recordPhaseHeldCloser struct {
	entered chan struct{}
	release chan struct{}
}

func (c recordPhaseHeldCloser) Close() error {
	close(c.entered)
	<-c.release
	return nil
}

func TestPipelineRecordPhaseCancelledCloseCannotRecover(t *testing.T) {
	type receipt struct { Complete bool }
	type reply struct { value receipt; err error }
	for _, name := range []string{"connection-close", "fallback-kill-wait", "cleanup-once"} {
		t.Run(name, func(t *testing.T) {
			ctx := recordPhaseTestContext(t)
			phaseCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			ownerDone := make(chan struct{})
			close(ownerDone)
			var work func() (receipt, error)
			var p *pipelineRecordPhase[receipt]
			t.Cleanup(func() {
				unblock()
				if p != nil {
					select {
					case <-p.done:
					case <-time.After(5*time.Second):
						t.Error("owned phase work was not joined")
					}
				}
				select {
				case <-ownerDone:
				case <-time.After(5*time.Second):
					t.Error("owned once callback was not joined")
				}
			})
			switch name {
			case "connection-close":
				closer := recordPhaseHeldCloser{entered: entered, release: release}
				work = func() (receipt, error) { return receipt{Complete: true}, closer.Close() }
			case "fallback-kill-wait":
				var group sync.WaitGroup
				group.Add(1)
				unblock = func() { releaseOnce.Do(group.Done) }
				work = func() (receipt, error) {
					defer group.Wait()
					close(entered)
					return receipt{Complete: true}, nil
				}
			case "cleanup-once":
				var once sync.Once
				ownerDone = make(chan struct{})
				go func() {
					defer close(ownerDone)
					once.Do(func() { close(entered); <-release })
				}()
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("once owner did not start")
				}
				work = func() (receipt, error) {
					once.Do(func() {})
					return receipt{Complete: true}, nil
				}
			}
			p = newPipelineRecordPhase(work)
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("owned work did not start")
			}
			replies := make(chan reply, 1)
			waiterDone := make(chan struct{})
			go func() {
				defer close(waiterDone)
				value, err := p.wait(phaseCtx)
				replies <- reply{value, err}
			}()
			cancel()
			var got reply
			select {
			case got = <-replies:
			case <-ctx.Done():
				t.Fatal("cancelled owner waited for blocked cleanup")
			}
			select {
			case <-waiterDone:
			case <-ctx.Done():
				t.Fatal("waiter goroutine was not joined")
			}
			if got.value.Complete || !errors.Is(got.err, context.Canceled) {
				t.Fatal("cancelled join credited completion", got)
			}
			select {
			case <-p.done:
				t.Fatal("join cancellation was mislabeled as finished cleanup")
			default:
			}
			unblock()
			select {
			case <-p.done:
			case <-ctx.Done():
				t.Fatal("test did not join its owned work")
			}
			value, err := p.wait(ctx)
			if value.Complete || !errors.Is(err, context.Canceled) {
				t.Fatal("late complete receipt repaired failed join", value, err)
			}
		})
	}
}

func TestPipelineRecordPhaseAbnormalReturnFails(t *testing.T) {
	for _, name := range []string{"panic", "goexit"} {
		t.Run(name, func(t *testing.T) {
			ctx := recordPhaseTestContext(t)
			value, err := runPipelineRecordPhaseValue(ctx, func() (bool, error) {
				if name == "panic" {
					panic("inert phase panic")
				}
				runtime.Goexit()
				return true, nil
			})
			if value || !errors.Is(err, errPipelineRecordPhaseExit) {
				t.Fatal("abnormal work returned success", value, err)
			}
		})
	}
}

func TestPipelineRecordPhaseRequiresLiveDeadlineBeforeStarting(t *testing.T) {
	live := recordPhaseTestContext(t)
	cancelled, cancel := context.WithCancel(live)
	cancel()
	for _, ctx := range []context.Context{nil, context.Background(), cancelled} {
		var called atomic.Bool
		_, err := runPipelineRecordPhaseValue(ctx, func() (bool, error) {
			called.Store(true)
			return true, nil
		})
		if err == nil || called.Load() {
			t.Fatal("unbounded/cancelled admission started work")
		}
	}
}

func TestPipelineRecordPhaseDeadlineDoesNotCreditPendingWork(t *testing.T) {
	ctx := recordPhaseTestContext(t)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	p := newPipelineRecordPhase(func() (bool, error) { <-release; return true, nil })
	phaseCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	value, err := p.wait(phaseCtx)
	if value || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("phase deadline did not reject pending work", value, err)
	}
	unblock()
	select {
	case <-p.done:
	case <-ctx.Done():
		t.Fatal("owned pending work was not joined")
	}
	if value, err := p.wait(ctx); value || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("late success repaired deadline failure", value, err)
	}
}

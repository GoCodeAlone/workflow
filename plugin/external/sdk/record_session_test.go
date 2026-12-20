package sdk

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func requireRecordSessionError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func admitRecordSessionProducer(t *testing.T, s *recordSession, id string) *recordSessionProducer {
	t.Helper()
	p, err := s.admit(id)
	if err != nil || p == nil {
		t.Fatalf("admit %q: producer=%t error=%v", id, p != nil, err)
	}
	t.Cleanup(func() { _ = p.finish(nil) })
	return p
}

// Done is observed only when join reaches its wait select. No sleep or
// scheduling delay supplies the ordering assertion; timers below are guards.
type recordSessionWaitContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *recordSessionWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

type recordSessionJoinAttempt struct {
	ctx    *recordSessionWaitContext
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

func startRecordSessionJoin(t *testing.T, s *recordSession) *recordSessionJoinAttempt {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	a := &recordSessionJoinAttempt{
		ctx:    &recordSessionWaitContext{Context: ctx, entered: make(chan struct{})},
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go func() {
		a.err = s.join(a.ctx)
		close(a.done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-a.done:
		case <-time.After(5 * time.Second):
			t.Error("join goroutine did not stop")
		}
	})
	return a
}

func waitRecordSessionJoinPending(t *testing.T, a *recordSessionJoinAttempt) {
	t.Helper()
	select {
	case <-a.ctx.entered:
	case <-a.done:
		t.Fatalf("join returned before outstanding producer finished: %v", a.err)
	case <-time.After(5 * time.Second):
		t.Fatal("join did not reach its wait")
	}
	select {
	case <-a.done:
		t.Fatalf("join returned with outstanding ownership: %v", a.err)
	default:
	}
}

func awaitRecordSessionJoin(t *testing.T, a *recordSessionJoinAttempt) error {
	t.Helper()
	select {
	case <-a.done:
		return a.err
	case <-time.After(5 * time.Second):
		t.Fatal("join did not finish")
		return nil
	}
}

func TestRecordSessionNormalCompletion(t *testing.T) {
	s := newRecordSession()
	requireRecordSessionError(t, s.join(context.Background()), errRecordSessionOpen)
	p := admitRecordSessionProducer(t, s, "normal")
	requireRecordSessionError(t, p.finish(nil), nil)
	s.seal()
	s.seal()
	requireRecordSessionError(t, s.join(context.Background()), nil)
	requireRecordSessionError(t, s.join(context.Background()), nil)
	if p, err := s.admit("after-seal"); p != nil || !errors.Is(err, errRecordSessionSealed) {
		t.Fatalf("sealed admission = %v, %v", p, err)
	}
}

func TestRecordSessionRetirementRetainsLateProducer(t *testing.T) {
	s := newRecordSession()
	late := admitRecordSessionProducer(t, s, "retired-handle")
	normal := admitRecordSessionProducer(t, s, "normal")
	requireRecordSessionError(t, normal.finish(nil), nil)
	requireRecordSessionError(t, s.retire("retired-handle"), nil)
	requireRecordSessionError(t, s.retire("retired-handle"), nil)
	if p, err := s.admit("retired-handle"); p != nil || !errors.Is(err, errRecordSessionRetired) {
		t.Fatalf("retired identity admitted = %v, %v", p, err)
	}
	s.seal()
	a := startRecordSessionJoin(t, s)
	waitRecordSessionJoinPending(t, a)
	requireRecordSessionError(t, late.finish(nil), nil)
	requireRecordSessionError(t, awaitRecordSessionJoin(t, a), nil)
}

func TestRecordSessionCancelledJoinCannotRecover(t *testing.T) {
	s := newRecordSession()
	late := admitRecordSessionProducer(t, s, "late")
	requireRecordSessionError(t, s.retire("late"), nil)
	s.seal()
	a := startRecordSessionJoin(t, s)
	waitRecordSessionJoinPending(t, a)
	a.cancel()
	requireRecordSessionError(t, awaitRecordSessionJoin(t, a), context.Canceled)
	requireRecordSessionError(t, late.finish(nil), nil)
	s.seal()
	requireRecordSessionError(t, s.join(context.Background()), context.Canceled)
}

func TestRecordSessionPrecancelledJoinCannotSucceed(t *testing.T) {
	s := newRecordSession()
	p := admitRecordSessionProducer(t, s, "finished")
	requireRecordSessionError(t, p.finish(nil), nil)
	s.seal()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	requireRecordSessionError(t, s.join(ctx), context.Canceled)
	requireRecordSessionError(t, s.join(context.Background()), context.Canceled)
}

func TestRecordSessionProducerErrorCannotRecover(t *testing.T) {
	s := newRecordSession()
	first := admitRecordSessionProducer(t, s, "failed")
	late := admitRecordSessionProducer(t, s, "still-owned")
	failure := errors.New("inert producer failure")
	requireRecordSessionError(t, first.finish(failure), nil)
	requireRecordSessionError(t, s.join(context.Background()), failure)
	requireRecordSessionError(t, late.finish(nil), nil)
	requireRecordSessionError(t, first.finish(nil), errRecordSessionFinished)
	s.seal()
	requireRecordSessionError(t, s.join(context.Background()), failure)
	if p, err := s.admit("after-error"); p != nil || !errors.Is(err, errRecordSessionSealed) {
		t.Fatalf("failed session admitted = %v, %v", p, err)
	}
}

func TestRecordSessionFirstFailureWins(t *testing.T) {
	s := newRecordSession()
	first := admitRecordSessionProducer(t, s, "first")
	second := admitRecordSessionProducer(t, s, "second")
	one, two := errors.New("first inert failure"), errors.New("second inert failure")
	requireRecordSessionError(t, first.finish(one), nil)
	requireRecordSessionError(t, second.finish(two), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	requireRecordSessionError(t, s.join(ctx), one)
}

func TestRecordSessionAdmissionIdentity(t *testing.T) {
	s := newRecordSession()
	if p, err := s.admit(""); p != nil || !errors.Is(err, errRecordSessionOwner) {
		t.Fatalf("empty identity admitted = %v, %v", p, err)
	}
	requireRecordSessionError(t, s.retire("unknown"), errRecordSessionUnknown)
	p := admitRecordSessionProducer(t, s, "one")
	if duplicate, err := s.admit("one"); duplicate != nil || !errors.Is(err, errRecordSessionDuplicate) {
		t.Fatalf("duplicate identity admitted = %v, %v", duplicate, err)
	}
	requireRecordSessionError(t, p.finish(nil), nil)
	if duplicate, err := s.admit("one"); duplicate != nil || !errors.Is(err, errRecordSessionDuplicate) {
		t.Fatalf("finished identity reused = %v, %v", duplicate, err)
	}
	requireRecordSessionError(t, p.finish(nil), errRecordSessionFinished)
	requireRecordSessionError(t, s.retire("one"), nil)
	s.seal()
	if duplicate, err := s.admit("one"); duplicate != nil || !errors.Is(err, errRecordSessionSealed) {
		t.Fatalf("sealed phase did not take precedence = %v, %v", duplicate, err)
	}
	requireRecordSessionError(t, s.join(context.Background()), nil)
}

func TestRecordSessionJoinersShareCompletion(t *testing.T) {
	s := newRecordSession()
	p := admitRecordSessionProducer(t, s, "shared-owner")
	s.seal()
	first := startRecordSessionJoin(t, s)
	second := startRecordSessionJoin(t, s)
	waitRecordSessionJoinPending(t, first)
	waitRecordSessionJoinPending(t, second)
	requireRecordSessionError(t, p.finish(nil), nil)
	requireRecordSessionError(t, awaitRecordSessionJoin(t, first), nil)
	requireRecordSessionError(t, awaitRecordSessionJoin(t, second), nil)
}

func TestRecordSessionNilContextRefused(t *testing.T) {
	s := newRecordSession()
	requireRecordSessionError(t, s.join(nil), errRecordSessionContext) //nolint:staticcheck // SA1012: intentionally test nil-context rejection.
	p := admitRecordSessionProducer(t, s, "normal")
	requireRecordSessionError(t, p.finish(nil), nil)
	s.seal()
	requireRecordSessionError(t, s.join(context.Background()), nil)
}

func TestRecordSessionCancellationWakesOtherJoiners(t *testing.T) {
	s := newRecordSession()
	late := admitRecordSessionProducer(t, s, "late")
	s.seal()
	first := startRecordSessionJoin(t, s)
	second := startRecordSessionJoin(t, s)
	waitRecordSessionJoinPending(t, first)
	waitRecordSessionJoinPending(t, second)
	first.cancel()
	requireRecordSessionError(t, awaitRecordSessionJoin(t, first), context.Canceled)
	requireRecordSessionError(t, awaitRecordSessionJoin(t, second), context.Canceled)
	requireRecordSessionError(t, late.finish(errors.New("late inert failure")), nil)
	requireRecordSessionError(t, s.join(context.Background()), context.Canceled)
}

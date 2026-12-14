package main

import (
	"context"
	"errors"
	"sync"
)

var errPipelineRecordPhaseExit = errors.New("recorded operation did not return normally")

// A phase belongs to the isolated record child, whose parent retains process
// group custody. A failed join does not mean its work stopped or cleanup finished.
// In particular, grpc.ClientConn.Close cannot be made cancellable by a context.
// Success is available only after work and its defers returned normally.
type pipelineRecordPhase[T any] struct {
	done chan struct{}
	mu sync.Mutex
	workValue T
	workErr error
	terminal bool
	failure error
}

func pipelineRecordPhaseContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("recorded operation context is required")
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("recorded operation deadline is required")
	}
	return ctx.Err()
}

func newPipelineRecordPhase[T any](work func() (T, error)) *pipelineRecordPhase[T] {
	p := &pipelineRecordPhase[T]{done: make(chan struct{})}
	go func() {
		var value T
		var failure error
		returned := false
		defer func() {
			if recovered := recover(); recovered != nil || !returned {
				failure = errPipelineRecordPhaseExit
			}
			p.mu.Lock()
			p.workValue, p.workErr = value, failure
			p.mu.Unlock()
			close(p.done)
		}()
		value, failure = work()
		returned = true
	}()
	return p
}

// wait selects a terminal outcome once. A timeout/cancellation stays failed even
// when the owned operation later returns a complete receipt or nil cleanup error.
func (p *pipelineRecordPhase[T]) wait(ctx context.Context) (T, error) {
	var zero T
	p.mu.Lock()
	if p.terminal {
		value, err := p.workValue, p.failure
		p.mu.Unlock()
		if err != nil {
			return zero, err
		}
		return value, nil
	}
	p.mu.Unlock()

	failure := pipelineRecordPhaseContext(ctx)
	if failure == nil {
		select {
		case <-p.done:
		case <-ctx.Done():
			failure = ctx.Err()
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.terminal {
		p.failure = errors.Join(failure, p.workErr)
		if p.failure == nil {
			p.failure = ctx.Err()
		}
		p.terminal = true
	}
	if p.failure != nil {
		return zero, p.failure
	}
	return p.workValue, nil
}

func runPipelineRecordPhaseValue[T any](ctx context.Context, work func() (T, error)) (T, error) {
	if err := pipelineRecordPhaseContext(ctx); err != nil {
		var zero T
		return zero, err
	}
	return newPipelineRecordPhase(work).wait(ctx)
}

func runPipelineRecordPhase(ctx context.Context, work func() error) error {
	_, err := runPipelineRecordPhaseValue(ctx, func() (struct{}, error) {
		return struct{}{}, work()
	})
	return err
}

//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoCodeAlone/workflow/plugin/external/sdk"
)

const completionStderr = "fixture-record-completion-stderr\n"

type recordCompletionFixture struct {
	producers *sdk.RecordProducers
	armed     atomic.Bool
	started   chan struct{}
	release   chan struct{}
	once      sync.Once
}

func (p *provider) BindRecordProducers(ctx context.Context, producers *sdk.RecordProducers) error {
	if ctx == nil || producers == nil {
		return errors.New("record fixture requires a producer session")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p.recordMu.Lock()
	defer p.recordMu.Unlock()
	if p.recording != nil {
		return errors.New("record fixture was already bound")
	}
	p.recording = &recordCompletionFixture{
		producers: producers, started: make(chan struct{}), release: make(chan struct{}),
	}
	return nil
}

func (f *recordCompletionFixture) execute(ctx context.Context, mode, auditPath string, prior map[string]map[string]any) (*sdk.StepResult, error, bool) {
	switch mode {
	case "completion-arm":
		if !f.armed.CompareAndSwap(false, true) {
			return nil, errors.New("completion producer already armed"), true
		}
		err := f.producers.Go("benign-late-stderr", func() error {
			// Begin is an RPC-scoped context. This admitted producer owns its
			// own bounded work context; the SDK session retains its ownership.
			workCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			close(f.started)
			select {
			case <-f.release:
			case <-workCtx.Done():
				return workCtx.Err()
			}
			if err := workCtx.Err(); err != nil {
				return err
			}
			n, err := io.WriteString(os.Stderr, completionStderr)
			if err != nil {
				return err
			}
			if n != len(completionStderr) {
				return io.ErrShortWrite
			}
			if err := workCtx.Err(); err != nil {
				return err
			}
			return writeAuditData(auditPath+".producer", "completion-producer-wrote", map[string]string{"bytes": strconv.Itoa(n)})
		})
		if err != nil {
			return nil, err, true
		}
		select {
		case <-f.started:
			return &sdk.StepResult{Output: map[string]any{"armed": true}}, nil, true
		case <-ctx.Done():
			return nil, ctx.Err(), true
		}
	case "completion-finish":
		if !f.armed.Load() || prior["arm"]["armed"] != true {
			return nil, errors.New("completion release requires the prior RPC response"), true
		}
		f.once.Do(func() { close(f.release) })
		// Do not join here. The SDK Finish RPC owns producer completion.
		return &sdk.StepResult{Output: map[string]any{"ready": true, "source": "real-sdk-completion"}}, nil, true
	case "success", "descriptors", "stdout", "stdout-overflow", "stderr", "stderr-overflow",
		"error", "stopped-error", "number", "result-overflow", "invalid-utf8", "stop", "wait",
		"composite", "composite-flaky", "composite-error", "composite-compensate", "composite-while",
		"arm-late-stdout", "late-stdout", "late-stdout-overflow", "term-resistant":
		// Existing synchronous outcomes keep their actual bodies. The late
		// and descendant modes explicitly admit producers before starting
		// detached work in recordStep.Execute.
		return nil, nil, false
	default:
		return nil, errors.New("fixture mode has not adopted producer ownership"), true
	}
}

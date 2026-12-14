package copilotai

import (
	"context"
	"errors"

	copilot "github.com/github/copilot-sdk/go"
)

var errPermissionPolicyUnavailable = errors.New("copilot permission policy is unavailable; no session was created")

// SessionWrapper wraps the methods we use from copilot.Session so they can be mocked.
type SessionWrapper interface {
	SendAndWait(ctx context.Context, opts copilot.MessageOptions) (*copilot.SessionEvent, error)
	Disconnect() error
}

// ClientWrapper wraps the methods we use from copilot.Client so they can be mocked.
type ClientWrapper interface {
	CreateSession(ctx context.Context, cfg *copilot.SessionConfig) (SessionWrapper, error)
}

// realClientWrapper delegates to a real copilot.Client.
type realClientWrapper struct {
	cli *copilot.Client
}

func (w *realClientWrapper) CreateSession(ctx context.Context, cfg *copilot.SessionConfig) (SessionWrapper, error) {
	// Preserve SDK v0.3.0's missing-handler refusal before any connection.
	if cfg == nil || cfg.OnPermissionRequest == nil {
		return nil, errPermissionPolicyUnavailable
	}

	sess, err := w.cli.CreateSession(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &realSessionWrapper{sess: sess}, nil
}

// realSessionWrapper delegates to a real copilot.Session.
type realSessionWrapper struct {
	sess *copilot.Session
}

func (w *realSessionWrapper) SendAndWait(ctx context.Context, opts copilot.MessageOptions) (*copilot.SessionEvent, error) {
	return w.sess.SendAndWait(ctx, opts)
}

func (w *realSessionWrapper) Disconnect() error {
	return w.sess.Disconnect()
}

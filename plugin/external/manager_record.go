package external

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"

	goplugin "github.com/GoCodeAlone/go-plugin"
	"github.com/GoCodeAlone/workflow/plugin/external/recordsession"
	"google.golang.org/grpc"
)

type recordProcessEntry struct {
	connection *grpc.ClientConn
	session    *recordsession.Client
	receipt    goplugin.ProcessStdioShutdownReceipt
}

type recordProcessMode struct {
	ctx      context.Context
	stdout   io.Writer
	stderr   io.Writer
	entries  []*recordProcessEntry
	finished bool
	failure  error
}

// EnableRecordCompletion is default-off and must precede loading. Both output
// sinks must be host-owned, bounded, concurrency-safe and nonblocking. This
// manager is dedicated to one recorded run and rejects unload/reload.
func (m *ExternalPluginManager) EnableRecordCompletion(ctx context.Context) error {
	if ctx == nil {
		return errors.New("record completion context is required")
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("record completion deadline is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.opsMu.Lock()
	defer m.opsMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recordProcess != nil || len(m.clients) != 0 || m.startPlugin != nil ||
		m.processStdout == nil || m.processStderr == nil {
		return errors.New("record completion requires a fresh real-process manager and explicit sinks")
	}
	m.recordProcess = &recordProcessMode{ctx: ctx, stdout: m.processStdout, stderr: m.processStderr}
	return nil
}

// open is called under the manager's exclusive operation lock, before Dispense,
// GetManifest, CreateStep or any other recorded PluginService call.
func (mode *recordProcessMode) open(client *goplugin.Client, protocol goplugin.ClientProtocol) error {
	rpc, ok := protocol.(*goplugin.GRPCClient)
	if !ok {
		return errors.New("record completion requires the original gRPC connection")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		_ = rpc.Conn.Close()
		return err
	}
	entry := &recordProcessEntry{connection: rpc.Conn}
	session, err := recordsession.Open(mode.ctx, rpc.Conn, hex.EncodeToString(nonce[:]), func(ctx context.Context) error {
		receipt, err := client.ShutdownProcessStdio(ctx)
		entry.receipt = receipt
		return err
	})
	if err != nil {
		_ = rpc.Conn.Close()
		return err
	}
	entry.session = session
	mode.entries = append(mode.entries, entry)
	return nil
}

// FinishRecordCompletion seals all admitted producer sessions before their
// delivery callback shuts down and joins the corresponding exact process.
// It must run after whole-pipeline execution, never inside ExecuteStep.
// A failed first attempt stays failed. Entries remain owned through shutdown.
func (m *ExternalPluginManager) FinishRecordCompletion(ctx context.Context) error {
	m.opsMu.Lock()
	defer m.opsMu.Unlock()
	mode := m.recordProcess
	if mode == nil {
		return errors.New("record completion was not enabled")
	}
	if mode.finished {
		return mode.failure
	}
	mode.finished = true
	if ctx == nil {
		mode.failure = errors.New("record completion context is required")
		return mode.failure
	}
	if _, ok := ctx.Deadline(); !ok {
		mode.failure = errors.New("record completion deadline is required")
		return mode.failure
	}
	if err := ctx.Err(); err != nil {
		mode.failure = err
		return mode.failure
	}
	for _, entry := range mode.entries {
		err := entry.session.Finish(ctx)
		if err == nil && !entry.receipt.Complete {
			err = errors.New("recorded plugin delivery receipt is absent")
		}
		mode.failure = errors.Join(mode.failure, err)
	}
	return mode.failure
}

// closeConnections is failure cleanup only, never evidence of completion.
// Closing before legacy Kill bounds its otherwise unbounded controller RPC.
func (mode *recordProcessMode) closeConnections() {
	for _, entry := range mode.entries {
		_ = entry.connection.Close()
	}
}

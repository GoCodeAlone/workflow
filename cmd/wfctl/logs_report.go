package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/GoCodeAlone/workflow/interfaces"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const logCaptureReportSchema = "workflow.logs.capture-report.v1"

// This is diagnostic only: successful return, a chunk's EOF flag, or a
// count does not establish provider-side completeness or authorization.
type logCaptureReportData struct {
	Schema     string `json:"schema"`
	Stage      string `json:"stage"`
	Result     string `json:"result"`
	GRPCCode   string `json:"grpc_code"`
	ChunksSeen uint64 `json:"chunks_seen"`
	BytesSeen  uint64 `json:"bytes_seen"`
	EOFSeen    bool   `json:"eof_seen"`
	Saturated  bool   `json:"saturated"`
}

type logCaptureReport struct {
	mu   sync.Mutex
	data logCaptureReportData
}

type logCaptureReportKey struct{}

func newLogCaptureReport() *logCaptureReport {
	return &logCaptureReport{data: logCaptureReportData{Schema: logCaptureReportSchema, Stage: "arguments"}}
}

// The caller supplies a fresh filename in an owned directory. Hold the
// exclusive file through completion; never replace existing output, follow
// a final-component symlink, or reopen by name. A crash can leave an
// incomplete file, which is not a report.
func openLogCaptureReport(path string) (*os.File, error) {
	if !filepath.IsAbs(path) && !filepath.IsLocal(path) {
		return nil, fmt.Errorf("logs capture: invalid report path")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- explicit fresh caller-owned output
	if err != nil {
		return nil, fmt.Errorf("logs capture: cannot create fresh report")
	}
	return file, nil
}

func (r *logCaptureReport) setStage(stage string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.data.Stage = stage
	r.mu.Unlock()
}

func logCaptureStage(ctx context.Context, stage string) {
	if ctx == nil {
		return
	}
	if r, ok := ctx.Value(logCaptureReportKey{}).(*logCaptureReport); ok {
		r.setStage(stage)
	}
}

const logCaptureCounterMax = uint64(1<<53 - 1)

func (r *logCaptureReport) count(chunk interfaces.LogChunk) {
	r.mu.Lock()
	defer r.mu.Unlock()
	add := func(dst *uint64, n uint64) {
		if n > logCaptureCounterMax-*dst {
			*dst = logCaptureCounterMax
			r.data.Saturated = true
			return
		}
		*dst += n
	}
	add(&r.data.ChunksSeen, 1)
	add(&r.data.BytesSeen, uint64(len(chunk.Data)))
	r.data.EOFSeen = r.data.EOFSeen || chunk.EOF
}

type reportedLogSink struct {
	sink   interfaces.LogCaptureSink
	report *logCaptureReport
}

func (s *reportedLogSink) WriteLogChunk(chunk interfaces.LogChunk) error {
	s.report.count(chunk)
	if err := s.sink.WriteLogChunk(chunk); err != nil {
		s.report.setStage("capture_output")
		return err
	}
	return nil
}

func logCaptureGRPCCode(err error) string {
	if err == nil {
		return "none"
	}
	// Status text and error values are never serialized or classified by
	// substring. Expose only the closed gRPC code, when actually present.
	st, ok := status.FromError(err)
	if !ok {
		return "none"
	}
	code := st.Code()
	if code < codes.Canceled || code > codes.Unauthenticated {
		return "Unknown"
	}
	return code.String()
}

func (r *logCaptureReport) finish(file *os.File, operationErr error) error {
	r.mu.Lock()
	data := r.data
	r.mu.Unlock()
	data.Result = "failed"
	if operationErr == nil {
		data.Result = "returned"
		data.Stage = "complete"
	}
	data.GRPCCode = logCaptureGRPCCode(operationErr)
	err := json.NewEncoder(file).Encode(data)
	closeErr := file.Close()
	if errors.Join(err, closeErr) != nil {
		return fmt.Errorf("logs capture: cannot complete report")
	}
	return nil
}

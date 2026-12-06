package main

import (
	"bytes"
	"errors"
	"io"
	"sync"
)

// Nonblocking bounded intake. No OS-pipe write occurs on a plugin intake
// goroutine. Flush follows process completion or failure cleanup.
type pipelineRecordPluginOutput struct {
	mu      sync.Mutex
	data    bytes.Buffer
	failure error
	flushed bool
}

func (w *pipelineRecordPluginOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failure != nil {
		return 0, w.failure
	}
	if w.flushed || len(p) > maxPipelineRecordBytes-w.data.Len() {
		w.failure = errors.New("recorded plugin output is incomplete or exceeds its bound")
		return 0, w.failure
	}
	return w.data.Write(p)
}

func (w *pipelineRecordPluginOutput) flush(destination io.Writer) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.flushed {
		return w.failure
	}
	w.flushed = true
	n, err := destination.Write(w.data.Bytes())
	if err == nil && n != w.data.Len() {
		err = io.ErrShortWrite
	}
	w.failure = errors.Join(w.failure, err)
	return w.failure
}

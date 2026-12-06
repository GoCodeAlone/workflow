package main

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

type pipelineRecordShortSink struct{}

func (pipelineRecordShortSink) Write(p []byte) (int, error) {
	return len(p) - 1, nil
}

func TestPipelineRecordPluginOutputCompletion(t *testing.T) {
	t.Run("normal", func(t *testing.T) {
		var capture pipelineRecordPluginOutput
		var output bytes.Buffer
		if n, err := capture.Write([]byte("benign")); n != 6 || err != nil {
			t.Fatal(n, err)
		}
		if err := capture.flush(&output); err != nil || output.String() != "benign" {
			t.Fatal(err, output.String())
		}
		if err := capture.flush(&output); err != nil || output.String() != "benign" {
			t.Fatal("flush repeated output")
		}
		if _, err := capture.Write([]byte("late")); err == nil {
			t.Fatal("post-completion output accepted")
		}
	})
	t.Run("short-flush-stays-failed", func(t *testing.T) {
		var capture pipelineRecordPluginOutput
		_, _ = capture.Write([]byte("benign"))
		if !errors.Is(capture.flush(pipelineRecordShortSink{}), io.ErrShortWrite) {
			t.Fatal("short write was accepted")
		}
		if !errors.Is(capture.flush(io.Discard), io.ErrShortWrite) {
			t.Fatal("later flush repaired the failure")
		}
	})
	t.Run("overflow-stays-failed", func(t *testing.T) {
		var capture pipelineRecordPluginOutput
		_, _ = capture.Write([]byte("prefix"))
		if _, err := capture.Write(make([]byte, maxPipelineRecordBytes)); err == nil {
			t.Fatal("overflow accepted")
		}
		var output bytes.Buffer
		if capture.flush(&output) == nil || output.String() != "prefix" {
			t.Fatal("overflow was lost or prefix accounting changed")
		}
	})
}

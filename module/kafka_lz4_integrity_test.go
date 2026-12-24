package module

import (
	"bytes"
	"io"
	"testing"

	"github.com/pierrec/lz4/v4"
)

// Ensure the compression dependency preserves the unread bytes when a caller
// switches from partial Read to WriteTo, including the end of the same block.
func TestKafkaLZ4PartialReadThenWriteTo(t *testing.T) {
	source := bytes.Repeat([]byte("workflow-kafka-message\n"), 1024)
	var compressed bytes.Buffer
	writer := lz4.NewWriter(&compressed)
	if _, err := writer.Write(source); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reader := lz4.NewReader(bytes.NewReader(compressed.Bytes()))
	first := make([]byte, 17)
	if _, err := io.ReadFull(reader, first); err != nil {
		t.Fatal(err)
	}
	var rest bytes.Buffer
	n, err := reader.WriteTo(&rest)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(source)-len(first)) || !bytes.Equal(first, source[:len(first)]) || !bytes.Equal(rest.Bytes(), source[len(first):]) {
		t.Fatalf("lost data after partial read: got %d remaining bytes, want %d", n, len(source)-len(first))
	}
}

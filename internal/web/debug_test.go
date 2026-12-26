package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestDebugStore(t *testing.T) *debugStore {
	t.Helper()
	return &debugStore{path: filepath.Join(t.TempDir(), "debug.jsonl")}
}

func bigDebugRecord(id string, bodyBytes int) debugRecord {
	return debugRecord{
		ID:     id,
		Level:  "error",
		Path:   "/v1/chat/completions",
		Method: "POST",
		Status: 500,
		Client: strings.Repeat("a", bodyBytes),
	}
}

func TestDebugStoreEvictsByByteBudget(t *testing.T) {
	d := newTestDebugStore(t)
	defer d.close()

	body := 1 << 20 // 1 MiB per record; 64 records exceed the 32 MiB budget.
	for i := 0; i < 64; i++ {
		d.appendRecord(bigDebugRecord(string(rune('a'+i%26))+string(rune(i)), body))
	}

	d.mu.RLock()
	retained, bytes := len(d.entries), d.bytes
	d.mu.RUnlock()

	if bytes > maxDebugStoreBytes {
		t.Fatalf("retained bytes %d exceed budget %d", bytes, maxDebugStoreBytes)
	}
	if retained == 0 {
		t.Fatal("store retained nothing")
	}
	if retained >= 64 {
		t.Fatalf("expected eviction, retained all %d records", retained)
	}

	list := d.list()
	if len(list) != retained {
		t.Fatalf("list returned %d records, store holds %d", len(list), retained)
	}
	if got := list[0].Client.(string); len(got) != body {
		t.Fatalf("newest record truncated: %d bytes", len(got))
	}
}

func TestDebugStoreKeepsRecordCountCap(t *testing.T) {
	d := newTestDebugStore(t)
	defer d.close()

	for i := 0; i < maxDebugRecords+50; i++ {
		d.appendRecord(debugRecord{ID: "id", Level: "error", Status: 500})
	}
	if got := len(d.list()); got != maxDebugRecords {
		t.Fatalf("retained %d records, want %d", got, maxDebugRecords)
	}
}

func TestDebugStoreAddDoesNotBlockWhenQueueFull(t *testing.T) {
	d := newTestDebugStore(t)
	d.enqueue([]byte("warm\n")) // starts the background writer

	// Swap in a saturated queue that nobody drains: appendRecord must drop the
	// line instead of blocking the request path on the writer.
	full := make(chan []byte, 1)
	full <- []byte("stuck\n")
	d.queue = full

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < debugWriteQueueSize*4; i++ {
			d.appendRecord(bigDebugRecord("id", 4096))
		}
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("appendRecord blocked on disk I/O")
	}
}

func TestDebugStoreEnqueueAfterCloseDoesNotPanic(t *testing.T) {
	d := newTestDebugStore(t)
	d.appendRecord(debugRecord{ID: "dbg_before_close", Level: "error", Status: 500})
	d.close()
	// These used to panic with "send on closed channel".
	d.appendRecord(debugRecord{ID: "dbg_after_close", Level: "error", Status: 500})
	d.enqueue([]byte("late\n"))
}

func TestDebugStoreCountsDroppedLines(t *testing.T) {
	d := newTestDebugStore(t)
	d.enqueue([]byte("warm\n"))
	full := make(chan []byte, 1)
	full <- []byte("stuck\n")
	d.queueMu.Lock()
	d.queue = full
	d.queueMu.Unlock()
	for i := 0; i < 3; i++ {
		d.enqueue([]byte("drop\n"))
	}
	if got := d.droppedCount(); got != 3 {
		t.Fatalf("dropped count = %d, want 3", got)
	}
}

func TestDebugStorePersistsAsynchronously(t *testing.T) {
	d := newTestDebugStore(t)
	d.appendRecord(debugRecord{ID: "dbg_async", Level: "error", Status: 500})
	d.close()

	b, err := os.ReadFile(d.path)
	if err != nil {
		t.Fatalf("read debug log: %v", err)
	}
	if !strings.Contains(string(b), "dbg_async") {
		t.Fatalf("record not persisted: %q", string(b))
	}
	if !strings.HasSuffix(string(b), "\n") {
		t.Fatal("persisted line is not newline terminated")
	}
}

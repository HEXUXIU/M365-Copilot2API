package web

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newTestUsageLog(t *testing.T) *usageLog {
	t.Helper()
	s := &usageLog{Path: filepath.Join(t.TempDir(), "usage.jsonl")}
	s.persist = &persistStore{flush: func() error { return nil }}
	return s
}

func TestUsageLogsReturnsCorrectWindow(t *testing.T) {
	s := newTestUsageLog(t)
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 25; i++ {
		s.records = append(s.records, UsageRecord{Time: base.Add(time.Duration(i) * time.Minute), Model: "m", InputTokens: int64(i)})
	}

	got := s.logs(10, 0)
	if total := got["total"].(int); total != 25 {
		t.Fatalf("total=%d want 25", total)
	}
	logs := got["logs"].([]UsageRecord)
	if len(logs) != 10 {
		t.Fatalf("len(logs)=%d want 10", len(logs))
	}
	// Newest first: indices 24..15.
	for i, rec := range logs {
		want := int64(24 - i)
		if rec.InputTokens != want {
			t.Fatalf("logs[%d].InputTokens=%d want %d", i, rec.InputTokens, want)
		}
	}

	second := s.logs(10, 10)
	logs2 := second["logs"].([]UsageRecord)
	if second["total"].(int) != 25 || len(logs2) != 10 {
		t.Fatalf("second page total=%v len=%d", second["total"], len(logs2))
	}
	for i, rec := range logs2 {
		want := int64(14 - i)
		if rec.InputTokens != want {
			t.Fatalf("page2 logs[%d].InputTokens=%d want %d", i, rec.InputTokens, want)
		}
	}

	tail := s.logs(10, 20)
	logs3 := tail["logs"].([]UsageRecord)
	if len(logs3) != 5 {
		t.Fatalf("tail page len=%d want 5", len(logs3))
	}
	for i, rec := range logs3 {
		want := int64(4 - i)
		if rec.InputTokens != want {
			t.Fatalf("tail logs[%d].InputTokens=%d want %d", i, rec.InputTokens, want)
		}
	}

	beyond := s.logs(10, 100)
	if beyond["total"].(int) != 25 || len(beyond["logs"].([]UsageRecord)) != 0 {
		t.Fatalf("offset past end must be empty with intact total: %#v", beyond)
	}
}

func TestUsageRecordEvictsBeyondMemoryCap(t *testing.T) {
	s := newTestUsageLog(t)
	base := time.Now()
	for i := 0; i < maxUsageRecords+50; i++ {
		s.record(UsageRecord{Time: base.Add(time.Duration(i) * time.Second), InputTokens: int64(i)})
	}
	if len(s.records) != maxUsageRecords {
		t.Fatalf("len(records)=%d want %d", len(s.records), maxUsageRecords)
	}
	if s.records[0].InputTokens != 50 {
		t.Fatalf("oldest surviving record=%d want 50", s.records[0].InputTokens)
	}
	if s.records[len(s.records)-1].InputTokens != int64(maxUsageRecords+49) {
		t.Fatalf("newest record=%d", s.records[len(s.records)-1].InputTokens)
	}
}

func TestUsageLogRotatesAndKeepsBackups(t *testing.T) {
	prevMax := maxUsageLogBytes
	maxUsageLogBytes = 512
	t.Cleanup(func() { maxUsageLogBytes = prevMax })

	dir := t.TempDir()
	s := &usageLog{Path: filepath.Join(dir, "usage.jsonl")}
	s.persist = &persistStore{flush: s.flush}

	base := time.Now()
	for i := 0; i < 150; i++ {
		s.mu.Lock()
		s.pending = append(s.pending, UsageRecord{Time: base.Add(time.Duration(i) * time.Second), Model: "rotate-me", InputTokens: int64(i)})
		s.mu.Unlock()
		if err := s.flush(); err != nil {
			t.Fatalf("flush: %v", err)
		}
	}

	if _, err := os.Stat(s.Path); err != nil {
		t.Fatalf("current log missing: %v", err)
	}
	for i := 1; i <= usageLogBackups; i++ {
		if _, err := os.Stat(s.rotatedPath(i)); err != nil {
			t.Fatalf("backup %d missing: %v", i, err)
		}
	}
	if _, err := os.Stat(s.rotatedPath(usageLogBackups + 1)); !os.IsNotExist(err) {
		t.Fatalf("backup %d must be cleaned up, stat err=%v", usageLogBackups+1, err)
	}
	info, err := os.Stat(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > maxUsageLogBytes {
		t.Fatalf("current log grew to %d bytes without rotating", info.Size())
	}

	// Reloading must reconstruct the newest records across rotated files.
	reloaded := &usageLog{Path: s.Path}
	reloaded.load()
	if len(reloaded.records) == 0 {
		t.Fatal("reload produced no records")
	}
	if len(reloaded.records) > maxUsageRecords {
		t.Fatalf("reload kept %d records, cap is %d", len(reloaded.records), maxUsageRecords)
	}
	last := reloaded.records[len(reloaded.records)-1]
	if last.InputTokens != 149 {
		t.Fatalf("newest reloaded record=%d want 149", last.InputTokens)
	}
	for i := 1; i < len(reloaded.records); i++ {
		if reloaded.records[i].InputTokens < reloaded.records[i-1].InputTokens {
			t.Fatalf("reload order broken at %d", i)
		}
	}
}

func TestUsageSnapshotIgnoresRecordsOutsideWindow(t *testing.T) {
	s := newTestUsageLog(t)
	now := time.Now()
	s.records = []UsageRecord{
		{Time: now.AddDate(0, 0, -30), Model: "old", Endpoint: "/e", InputTokens: 100},
		{Time: now.Add(-time.Hour), Model: "new", Endpoint: "/e", InputTokens: 3, OutputTokens: 2},
	}
	summary := s.snapshot(7)["summary"].(map[string]any)
	if got := summary["requests"]; got != int64(1) {
		t.Fatalf("requests=%v want 1", got)
	}
	if got := summary["tokens"]; got != int64(5) {
		t.Fatalf("tokens=%v want 5", got)
	}
}

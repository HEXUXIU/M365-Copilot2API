package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestLongToolResultPreservedInPrompt(t *testing.T) {
	result := strings.Repeat("文件正文 markdown\n", 1000) + "MIDDLE_SENTINEL" + strings.Repeat("tail\n", 1000) + "END_SENTINEL"
	msgs := []oaiMsg{
		{Role: "user", Content: "read task.md"},
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "call_1", "function": map[string]any{"name": "read_file", "arguments": "{}"}}}},
		{Role: "tool", ToolCallID: "call_1", Content: result},
	}
	text, _, truncated, err := flattenPromptMessagesBudgeted(msgs, nil, 100000)
	if err != nil || truncated || !strings.Contains(text, result) || strings.Contains(text, "[truncated") {
		t.Fatalf("tool result not preserved: length=%d truncated=%v err=%v", len(text), truncated, err)
	}
	ledger := buildAgentLedger(msgs)
	if len(ledger.Completed) != 1 || !strings.Contains(ledger.RouterContext(), "full tool results") {
		t.Fatal("ledger missing completed tool evidence")
	}
	for n := 200; n < 230; n++ {
		if !utf8.ValidString(compactToolResult(result, n)) {
			t.Fatalf("invalid UTF-8 for limit %d", n)
		}
	}
}

func TestUsageMasksKeyBeforePersist(t *testing.T) {
	t.Setenv("M365_USAGE_LOG", filepath.Join(t.TempDir(), "usage.jsonl"))
	u := openUsageLog()
	for _, key := range []string{"m365_example_secret", "a", "short", "m365_abc..."} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.Header.Set("X-API-Key", key)
		u.record(UsageRecord{APIKeyPrefix: extractAPIKey(req)})
	}
	if err := u.persist.flushNowBlocking(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(u.Path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var r UsageRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		got = append(got, r.APIKeyPrefix)
	}
	if !slices.Equal(got, []string{"m365_exa...", "***", "s***", "m365_abc..."}) {
		t.Fatalf("unexpected prefixes: %v", got)
	}
}

func TestCleanupRepeatedPagesAndConfirmedDeletes(t *testing.T) {
	now := float64(time.Now().UnixMilli())
	a := map[string]any{"conversationId": "keep", "createTimeUtc": now}
	b := map[string]any{"conversationId": "delete", "createTimeUtc": now}
	c := map[string]any{"conversationId": "blocked", "createTimeUtc": now}
	var deleted, unbound []string
	calls := 0
	n, err := cleanupCloudConversations(func() ([]map[string]any, error) {
		calls++
		if calls == 1 {
			return []map[string]any{a, b}, nil
		}
		return []map[string]any{a, c}, nil
	}, func(id string) error {
		if id == "blocked" {
			return errors.New("upstream refused")
		}
		deleted = append(deleted, id)
		return nil
	}, func(id string) { unbound = append(unbound, id) }, time.Hour, 1, false)
	if err == nil || n != 1 || !slices.Equal(deleted, []string{"delete"}) || !slices.Equal(deleted, unbound) {
		t.Fatalf("unexpected partial cleanup: n=%d err=%v deleted=%v unbound=%v", n, err, deleted, unbound)
	}
}

func TestCleanupAllRequiresExplicitFlag(t *testing.T) {
	// A missing creation time cannot justify age-based deletion.
	unknown := map[string]any{"conversationId": "unknown"}
	for _, all := range []bool{false, true} {
		n, err := cleanupCloudConversations(func() ([]map[string]any, error) {
			return []map[string]any{unknown}, nil
		}, func(string) error { return nil }, nil, time.Hour, 5, all)
		if err != nil || (n == 1) != all {
			t.Fatalf("all=%t deleted=%d err=%v", all, n, err)
		}
	}
	prev := m365CloudClient
	m365CloudClient = nil
	defer func() { m365CloudClient = prev }()
	for _, body := range []string{"{", `{"keep_n":-1}`, `{"clean_all":true,"keep_n":5}`} {
		w := httptest.NewRecorder()
		(&Server{}).handleM365Cleanup(w, httptest.NewRequest(http.MethodPost, "/api/m365/conversations/cleanup", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("body %s status=%d", body, w.Code)
		}
	}
}

func TestResponsesIncludeRequestAccepted(t *testing.T) {
	var r responsesRequest
	if err := json.Unmarshal([]byte(`{"model":"m365-copilot","input":"hello","include":["reasoning.encrypted_content"]}`), &r); err != nil {
		t.Fatal(err)
	}
	got, err := r.openAI()
	if err != nil || len(got.Messages) != 1 || got.Messages[0].Content != "hello" {
		t.Fatalf("request conversion failed: %v", err)
	}
}

package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestMaskAPIKeyPrefixAndUsageRecord(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"short", "s***"},
		{"m365_abcdef12...", "m365_abcdef12..."},
		{"m365_aadcd1d2640b7c9f3b9923e0303c9f7e1a9f02f2", "m365_aad..."},
	}
	for _, tc := range cases {
		if got := maskAPIKeyPrefix(tc.in); got != tc.want {
			t.Fatalf("maskAPIKeyPrefix(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	t.Setenv("M365_USAGE_LOG", filepath.Join(t.TempDir(), "usage.jsonl"))
	u := openUsageLog()
	u.record(UsageRecord{APIKeyPrefix: "m365_secretkey1234567890"})
	if len(u.records) != 1 || u.records[0].APIKeyPrefix != "m365_sec..." {
		t.Fatalf("unexpected recorded prefix: %+v", u.records)
	}
}

func TestHandleM365CleanupAllClearsLocalSessions(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))
	t.Setenv("M365_CONVERSATION_CACHE", filepath.Join(dir, "conversations.json"))
	t.Setenv("M365_USER_SESSION_CACHE", filepath.Join(dir, "users.json"))

	prevCloud := m365CloudClient
	m365CloudClient = nil
	t.Cleanup(func() { m365CloudClient = prevCloud })

	sr := openSessionResolver()
	cm := openConversationManager()
	sr.Bind("", "conv-1", "acc1", &oaiReq{User: "u1", Messages: []oaiMsg{{Role: "user", Content: "hi"}}}, "gpt-5", httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	sr.Bind("", "conv-2", "acc1", &oaiReq{User: "u2", Messages: []oaiMsg{{Role: "user", Content: "yo"}}}, "gpt-5", httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))

	s := &Server{sessionResolver: sr, conversationManager: cm}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/m365/conversations/cleanup", bytes.NewBufferString(`{}`))
	s.handleM365Cleanup(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Status  string `json:"status"`
		Deleted int    `json:"deleted"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != "cleaned" || resp.Deleted != 2 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if got := len(sr.ListSessions()); got != 0 {
		t.Fatalf("expected 0 remaining sessions, got %d", got)
	}
}

package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/chathub"

	"github.com/gorilla/websocket"
)

const entitlementNoticeText = "This model requires a Premium license. Choose another model and try again."

// newEntitlementTestServer returns a Server whose ChatHub client talks to a
// local websocket that answers every prompt with the given notice as a normal
// assistant snapshot. That reproduces the upstream bug without a real tenant.
func newEntitlementTestServer(t *testing.T, notice string) *Server {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("M365_SESSION_CACHE", filepath.Join(dir, "sessions.json"))
	t.Setenv("M365_CONVERSATION_CACHE", filepath.Join(dir, "conversations.json"))
	t.Setenv("M365_USER_SESSION_CACHE", filepath.Join(dir, "users.json"))
	t.Setenv("M365_DATA_DIR", dir)

	store, err := auth.OpenStore(filepath.Join(dir, "accounts.json"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := store.Upsert(auth.TokenSet{
		HomeOID:      "u-1",
		TenantID:     "t-1",
		Email:        "one@example.com",
		AccessToken:  "tok",
		RefreshToken: "r",
		ExpiresAt:    time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	up := websocket.Upgrader{}
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte("{}\x1e")); err != nil {
			return
		}
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if bytes.Contains(msg, []byte(`"type":6`)) {
				continue
			}
			frame, _ := json.Marshal(map[string]any{
				"type": 1, "target": "update",
				"arguments": []any{map[string]any{"messages": []any{map[string]any{"author": "bot", "text": notice}}}},
			})
			_ = conn.WriteMessage(websocket.TextMessage, append(frame, '\x1e'))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":3}`+"\x1e"))
			return
		}
	}))
	t.Cleanup(ws.Close)

	return &Server{
		tokens:             store,
		accountPool:        newAccountHealth(),
		accountConcurrency: newAccountConcurrency(),
		chat: &chathub.Client{
			HTTPHeader: http.Header{},
			HTTPClient: http.DefaultClient,
			Dialer:     &websocket.Dialer{},
			WSBase:     "ws" + strings.TrimPrefix(ws.URL, "http"),
		},
		settings:        &settingsStore{v: defaultRuntimeSettings()},
		sessionResolver: openSessionResolver(),
		convCache:       newConversationCache(),
		sessions:        openSessionStore(),
		userSessions:    openUserSessionStore(30 * time.Minute),
	}
}

func assertEntitlementErrorBody(t *testing.T, body string, wantModel ...string) {
	t.Helper()
	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("decode error body %q: %v", body, err)
	}
	if parsed.Error.Code != modelNotEntitledCode {
		t.Fatalf("code = %q, want %q (body %q)", parsed.Error.Code, modelNotEntitledCode, body)
	}
	if !strings.Contains(parsed.Error.Message, "requires a Premium license") {
		t.Fatalf("message does not preserve upstream notice: %q", parsed.Error.Message)
	}
	if len(wantModel) > 0 && wantModel[0] != "" && !strings.Contains(parsed.Error.Message, `model "`+wantModel[0]+`"`) {
		t.Fatalf("message does not name model %q: %q", wantModel[0], parsed.Error.Message)
	}
}

func TestOpenAIChatNonStreamReturnsModelNotEntitled(t *testing.T) {
	s := newEntitlementTestServer(t, entitlementNoticeText)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.5","messages":[{"role":"user","content":"hello"}]}`))
	w := httptest.NewRecorder()

	s.openaiChat(w, r)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", w.Code, w.Body.String())
	}
	assertEntitlementErrorBody(t, w.Body.String(), "gpt-5.5")
}

func TestOpenAIChatStreamReturnsModelNotEntitled(t *testing.T) {
	s := newEntitlementTestServer(t, entitlementNoticeText)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.5","stream":true,"messages":[{"role":"user","content":"hello"}]}`))
	w := httptest.NewRecorder()

	s.openaiChat(w, r)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", w.Code, w.Body.String())
	}
	assertEntitlementErrorBody(t, w.Body.String(), "gpt-5.5")
}

func TestAnthropicMessagesReturnsModelNotEntitled(t *testing.T) {
	s := newEntitlementTestServer(t, entitlementNoticeText)
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-sonnet","max_tokens":100,"messages":[{"role":"user","content":"hello"}]}`))
	w := httptest.NewRecorder()

	s.anthropicMessages(w, r)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"code":"`+modelNotEntitledCode+`"`) {
		t.Fatalf("body missing entitlement code: %s", body)
	}
	if !strings.Contains(body, "requires a Premium license") {
		t.Fatalf("body does not preserve upstream notice: %s", body)
	}
	if !strings.Contains(body, `"type":"permission_error"`) {
		t.Fatalf("anthropic error type is not permission_error: %s", body)
	}
	if !strings.Contains(body, `model \"claude-sonnet\"`) {
		t.Fatalf("body does not name the requested model: %s", body)
	}
}

func TestResponsesReturnsModelNotEntitled(t *testing.T) {
	s := newEntitlementTestServer(t, entitlementNoticeText)
	r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-5.5","input":"hello"}`))
	w := httptest.NewRecorder()

	s.responses(w, r)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", w.Code, w.Body.String())
	}
	assertEntitlementErrorBody(t, w.Body.String(), "gpt-5.5")
}

func TestResponsesStreamReturnsModelNotEntitled(t *testing.T) {
	s := newEntitlementTestServer(t, entitlementNoticeText)
	r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-5.5","input":"hello","stream":true}`))
	w := httptest.NewRecorder()

	s.responses(w, r)

	body := w.Body.String()
	for _, want := range []string{"event: response.failed", `"code":"` + modelNotEntitledCode + `"`, "requires a Premium license", `model \"gpt-5.5\"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "event: response.completed") {
		t.Fatalf("unexpected completion event: %s", body)
	}
}

func TestWriteUpstreamErrorPreservesNotice(t *testing.T) {
	err := &chathub.ModelEntitlementError{Notice: entitlementNoticeText}
	w := httptest.NewRecorder()

	writeUpstreamError(w, err)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	assertEntitlementErrorBody(t, w.Body.String())
	if got := upstreamError(err); got != entitlementNoticeText {
		t.Fatalf("upstreamError = %q, want %q", got, entitlementNoticeText)
	}
	if got := streamErrorCode(err); got != modelNotEntitledCode {
		t.Fatalf("streamErrorCode = %q, want %q", got, modelNotEntitledCode)
	}
}

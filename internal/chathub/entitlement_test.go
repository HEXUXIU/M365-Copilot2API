package chathub

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func TestEntitlementNoticeDetectsVariants(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{"premium", "This model requires a Premium license. Choose another model and try again."},
		{"claude", "Claude isn't available with your current license. Choose another model and try again."},
		{"uppercase and whitespace", "  THIS MODEL REQUIRES A PREMIUM LICENSE!  "},
		{"is not available", "Claude is not available with your current license"},
		{"wording", "This model requires premium license to use this model."},
		{"leading apology", "Sorry, this model requires a Premium license."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			notice, ok := entitlementNotice(tc.text)
			if !ok {
				t.Fatalf("entitlementNotice(%q) did not match", tc.text)
			}
			if notice != strings.TrimSpace(tc.text) {
				t.Fatalf("notice = %q, want %q", notice, strings.TrimSpace(tc.text))
			}
		})
	}
}

// A model that quotes or explains the notice is answering the user, not asking
// for a license. Treating that as a failure would turn ordinary answers into
// 403s.
func TestEntitlementNoticeIgnoresExplanations(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{"quoted with explanation", `The message "This model requires a Premium license. Choose another model and try again." means your account needs a higher tier.`},
		{"same sentence explanation", "This model requires a premium license, which means you need Copilot Pro."},
		{"quoted claude", "When Copilot says 'Claude isn't available with your current license', it means your subscription does not include that model."},
		{"continuation then explanation", "GPT-5 requires a premium license to use this model, but you can ask a simpler question."},
		{"positive availability", "Claude is available with your current license."},
		{"unrelated", "A premium license is required for some models."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if notice, ok := entitlementNotice(tc.text); ok {
				t.Fatalf("entitlementNotice(%q) matched %q", tc.text, notice)
			}
		})
	}
}

func writeChatFrame(t *testing.T, conn *websocket.Conn, frame map[string]any) {
	t.Helper()
	b, err := json.Marshal(frame)
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, append(b, rs...)); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func TestChatRejectsPremiumLicenseNotice(t *testing.T) {
	const notice = "This model requires a Premium license. Choose another model and try again."
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		serveAny(conn, nil, func(conn *websocket.Conn) {
			writeChatFrame(t, conn, map[string]any{
				"type": 1, "target": "update",
				"arguments": []any{map[string]any{"messages": []any{map[string]any{"author": "bot", "text": notice}}}},
			})
			writeChatFrame(t, conn, map[string]any{"type": 3})
			drain(conn)
		})
	})
	c := newTestClient(t, srv)

	_, err := c.Chat(context.Background(), testAccount, Request{Text: "hello"})
	if !errors.Is(err, ErrModelNotEntitled) {
		t.Fatalf("Chat error = %v, want ErrModelNotEntitled", err)
	}
	var entitlement *ModelEntitlementError
	if !errors.As(err, &entitlement) || entitlement.Notice != notice {
		t.Fatalf("notice = %#v, want %q", entitlement, notice)
	}
}

func TestChatRejectsClaudeLicenseNoticeInFinalFrame(t *testing.T) {
	const notice = "Claude isn't available with your current license. Choose another model and try again."
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		serveAny(conn, nil, func(conn *websocket.Conn) {
			writeChatFrame(t, conn, map[string]any{
				"type": 2,
				"item": map[string]any{"result": map[string]any{"value": "success", "message": notice}},
			})
			writeChatFrame(t, conn, map[string]any{"type": 3})
			drain(conn)
		})
	})
	c := newTestClient(t, srv)

	_, err := c.Chat(context.Background(), testAccount, Request{Text: "hello"})
	if !errors.Is(err, ErrModelNotEntitled) {
		t.Fatalf("Chat error = %v, want ErrModelNotEntitled", err)
	}
}

func TestChatAcceptsExplanationOfNotice(t *testing.T) {
	const answer = "This model requires a premium license, which means you need Copilot Pro."
	srv := newWSTestServer(t, func(conn *websocket.Conn, dial int) {
		serveAny(conn, nil, func(conn *websocket.Conn) {
			writeChatFrame(t, conn, map[string]any{
				"type": 1, "target": "update",
				"arguments": []any{map[string]any{"messages": []any{map[string]any{"author": "bot", "text": answer}}}},
			})
			writeChatFrame(t, conn, map[string]any{"type": 3})
			drain(conn)
		})
	})
	c := newTestClient(t, srv)

	res, err := c.Chat(context.Background(), testAccount, Request{Text: "what does this notice mean?"})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Text != answer {
		t.Fatalf("text = %q, want %q", res.Text, answer)
	}
}

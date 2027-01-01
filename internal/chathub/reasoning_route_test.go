package chathub

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestReasoningNeverContaminatesVisibleSnapshots(t *testing.T) {
	const reasoning = `{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","messageType":"","text":"thinking","contentOrigin":"ChainOfThoughtSummary"}]}]}`
	const cot = `{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"more thinking","addToChainOfThought":true}]}]}`
	const progress = `{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"searching","contentType":"SearchResults"}]}]}`
	const answer = `{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"The answer."}]}]}`
	const finalAnswer = `{"type":2,"item":{"messages":[{"author":"bot","text":"thinking","contentOrigin":"ChainOfThoughtSummary"},{"author":"bot","text":"The answer."}],"result":{"value":"Success"}}}`
	const end = `{"type":3}`
	for _, tc := range []struct {
		name string
		frames []string
		want string
		wantErr error
	}{
		{"reasoning_then_answer", []string{reasoning, cot, progress, answer, end}, "The answer.", nil},
		{"answer_only_in_final_messages", []string{reasoning, cot, finalAnswer, end}, "The answer.", nil},
		{"reasoning_only", []string{reasoning, cot, end}, "", ErrEmptyCompletion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) {
				serveAny(conn, nil, func(conn *websocket.Conn) {
					if err := conn.WriteMessage(websocket.TextMessage, []byte(strings.Join(tc.frames, rs)+rs)); err != nil {
						t.Errorf("write fixture: %v", err)
						return
					}
					drain(conn)
				})
			})
			c := &Client{WSBase: srv.wsURL(), Dialer: &websocket.Dialer{}, HTTPHeader: http.Header{}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var visible, thinking strings.Builder
			res, err := c.ChatWithEvents(ctx, testAccount, Request{Text: "test", Tone: "magic"}, func(ev StreamEvent) error {
				switch ev.Kind {
				case "text":
					visible.WriteString(ev.Text)
				case "reasoning":
					thinking.WriteString(ev.Text)
				}
				return nil
			})
			if !errors.Is(err, tc.wantErr) || res.Text != tc.want || visible.String() != tc.want {
				t.Fatalf("got result=%q visible=%q err=%v; want text=%q err=%v", res.Text, visible.String(), err, tc.want, tc.wantErr)
			}
			if thinking.String() != "thinkingmore thinking" {
				t.Fatalf("reasoning not isolated: %q", thinking.String())
			}
		})
	}
}

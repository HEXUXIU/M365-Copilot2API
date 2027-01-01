package chathub

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestImageCompletionFrames(t *testing.T) {
	const image = "https://designerapp.officeapps.live.com/designerapp/document.ashx?path=%2Ftest%2FDallEGeneratedImages%2Fsample.png&speType=Image"
	const msg = `{"author":"bot","text":"","contentType":"GraphicArt","contentOrigin":"ImageGeneration","contentGenerationProgressList":[{"contentType":"image","ImageReferenceUrls":["` + image + `"]}]}`
	const graphic = `{"type":1,"target":"update","arguments":[{"messages":[` + msg + `]}]}`
	const success = `{"type":2,"item":{"messages":[{"author":"bot","text":""}],"result":{"value":"Success"}}}`
	const end = `{"type":3}`
	const hi = `{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","text":"hi"}]}]}`
	const search = `{"type":1,"target":"update","arguments":[{"messages":[{"messageType":"Progress","contentType":"SearchResults","text":"searching","image":{"downloadUrl":"https://cdn.example.com/image/1.png"}}]}]}`
	const final = `{"type":2,"item":{"result":{"value":"Success"},"messages":[` + msg + `]}}`

	withRef := func(ref string) string {
		return strings.Replace(graphic, `"`+image+`"`, ref, 1)
	}
	withStatus := func(status string) string {
		return strings.Replace(graphic, `"ImageReferenceUrls"`, `"status":`+status+`,"ImageReferenceUrls"`, 1)
	}
	for _, tc := range []struct {
		name    string
		frames  []string
		mode    string
		wantErr error
		errText string
		text    string
		images  []string
	}{
		{"designer_pr_fixture", []string{graphic, success, end}, "", nil, "", "", []string{image}},
		{"duplicate_images", []string{graphic, graphic, success, end}, "", nil, "", "", []string{image}},
		{"malformed_then_image", []string{`{bad`, graphic, success, end}, "", nil, "", "", []string{image}},
		{"only_completion", []string{end}, "", ErrEmptyCompletion, "", "", nil},
		{"empty_success", []string{success, end}, "", ErrEmptyCompletion, "", "", nil},
		{"ping_malformed_unknown", []string{`{"type":6}`, `{bad`, `{"type":44}`, end}, "", ErrEmptyCompletion, "", "", nil},
		{"wrong_url_type", []string{withRef(`17`), end}, "", ErrEmptyCompletion, "", "", nil},
		{"http_image", []string{withRef(`"http://designerapp.officeapps.live.com/designerapp/document.ashx?path=%2Ftest%2FDallEGeneratedImages%2Fsample.png&speType=Image"`), end}, "", ErrEmptyCompletion, "", "", nil},
		{"bad_base64", []string{withRef(`"data:image/png;base64,%%%"`), end}, "", ErrEmptyCompletion, "", "", nil},
		{"text_only", []string{hi, success, end}, "", nil, "", "hi", nil},
		{"text_with_image", []string{hi, graphic, success, end}, "", nil, "", "hi", []string{image}},
		{"existing_mixed", []string{hi, `{"type":6}`, search, end}, "", nil, "", "hi", []string{"https://cdn.example.com/image/1.png"}},
		{"type2_text", []string{`{"type":2,"item":{"result":{"value":"Success","message":"你好"}}}`, end}, "", nil, "", "你好", nil},
		{"throttled_with_image", []string{graphic, `{"type":2,"item":{"result":{"value":"Throttled"}}}`, end}, "", ErrRateLimitNotice, "", "", nil},
		{"quota_with_image", []string{graphic, `{"type":2,"item":{"result":{"value":"Success","message":"unable to generate more images"}}}`, end}, "", ErrImageLimit, "", "", nil},
		{"license_with_image", []string{graphic, `{"type":2,"item":{"result":{"value":"Success","message":"This model requires a premium license"}}}`, end}, "", ErrModelNotEntitled, "", "", nil},
		{"policy_with_image", []string{graphic, `{"type":2,"item":{"result":{"value":"Success","message":"I'm sorry, I can't respond"}}}`, end}, "", ErrOffensiveContent, "", "", nil},
		{"offense_with_image", []string{graphic, `{"type":1,"target":"update","arguments":[{"messages":[{"author":"bot","offense":"Blocked"}]}]}`, end}, "", ErrOffensiveContent, "", "", nil},
		{"object_error_image", []string{graphic, `{"type":3,"error":{"message":"failed"}}`}, "", nil, "failed", "", nil},
		{"search_progress_only", []string{search, end}, "", ErrEmptyCompletion, "", "", nil},
		{"user_echo_only", []string{`{"type":1,"target":"update","arguments":[{"messages":[{"author":"user","imageUrl":"https://cdn.example.com/image/1.png"}]}]}`, success, end}, "", ErrEmptyCompletion, "", "", nil},
		{"unknown_with_thumbnail", []string{`{"type":44,"thumbnailUrl":"https://cdn.example.com/image/1.png"}`, end}, "", ErrEmptyCompletion, "", "", nil},
		{"empty_data_uri", []string{withRef(`"data:image/png;base64,"`), success, end}, "", ErrEmptyCompletion, "", "", nil},
		{"string_error_image", []string{graphic, `{"type":3,"invocationId":"0","error":"failed"}`}, "", nil, "failed", "", nil},
		{"type2_failure_image", []string{graphic, `{"type":2,"item":{"result":{"value":"InternalError"}}}`, end}, "", nil, "InternalError", "", nil},
		{"search_before_generation", []string{search, graphic, success, end}, "", nil, "", "", []string{image}},
		{"final_only", []string{final, end}, "", nil, "", "", []string{image}},
		{"dedup_final_update", []string{graphic, final, end}, "", nil, "", "", []string{image}},
		{"old_before_index", []string{`{"type":2,"item":{"result":{"value":"Success"},"messages":[` + msg + `],"firstNewMessageIndex":1}}`, end}, "", ErrEmptyCompletion, "", "", nil},
		{"old_before_user", []string{`{"type":2,"item":{"result":{"value":"Success"},"messages":[` + msg + `,{"author":"user"}]}}`, end}, "", ErrEmptyCompletion, "", "", nil},
		{"new_after_index", []string{`{"type":2,"item":{"result":{"value":"Success"},"messages":[{"author":"user"},` + msg + `],"firstNewMessageIndex":1}}`, end}, "", nil, "", "", []string{image}},
		{"bad_index", []string{`{"type":2,"item":{"result":{"value":"Success"},"messages":[` + msg + `],"firstNewMessageIndex":-1}}`, end}, "", ErrEmptyCompletion, "", "", nil},
		{"pending", []string{withStatus(`1`), end}, "", ErrEmptyCompletion, "", "", nil},
		{"status_null", []string{withStatus(`null`), end}, "", ErrEmptyCompletion, "", "", nil},
		{"status_done", []string{withStatus(`2`), end}, "", nil, "", "", []string{image}},
		{"progress_done", []string{strings.Replace(withStatus("2"), "GraphicArt", "image", 1), end}, "", nil, "", "", []string{image}},
		{"user_with_generation_fields", []string{strings.Replace(graphic, `"bot"`, `"user"`, 1), end}, "", ErrEmptyCompletion, "", "", nil},
		{"search_with_generation_fields", []string{strings.Replace(graphic, "GraphicArt", "SearchResults", 1), end}, "", ErrEmptyCompletion, "", "", nil},
		{"data_nonempty", []string{withRef(`"data:image/png;base64,aGVsbG8="`), end}, "", nil, "", "", []string{"data:image/png;base64,aGVsbG8="}},
		{"data_newlines", []string{withRef(`"data:image/png;base64,\r\n"`), end}, "", ErrEmptyCompletion, "", "", nil},
		{"bare_extension", []string{withRef(`"https://cdn.example.org/1.png"`), end}, "", nil, "", "", []string{"https://cdn.example.org/1.png"}},
		{"missing_host", []string{withRef(`"https:///image/1.png"`), end}, "", ErrEmptyCompletion, "", "", nil},
		{"quota_soft_denial", []string{graphic, `{"type":2,"item":{"result":{"value":"Success","meteringInformation":[{"meterError":"ImageGenInsufficientTokensThrottled","hasAccess":false}]}}}`, end}, "", ErrImageLimit, "", "", nil},
		{"capacity_soft_denial", []string{graphic, `{"type":2,"item":{"result":{"value":"Success","meteringInformation":[{"meterError":"ImageGenSystemCapacityThrottled","hasAccess":false}]}}}`, end}, "", ErrRateLimitNotice, "", "", nil},
		{"meter_allowed", []string{graphic, `{"type":2,"item":{"result":{"value":"Success","meteringInformation":[{"meterError":"ImageGenSystemCapacityThrottled","hasAccess":true}]}}}`, end}, "", nil, "", "", []string{image}},
		{"failure_with_message", []string{graphic, `{"type":2,"item":{"result":{"value":"InternalError","message":"not a response"}}}`, end}, "", nil, "InternalError", "", nil},
		{"delta_stream", []string{graphic, success, end}, "delta", ErrEmptyCompletion, "", "", nil},
		{"event_stream", []string{graphic, success, end}, "events", ErrEmptyCompletion, "", "", nil},
		{"unknown_result", []string{graphic, `{"type":2,"item":{"result":{"value":"UnknownStatus"}}}`, end}, "", ErrEmptyCompletion, "", "", nil},
		{"two_ordered", []string{graphic, withRef(`"https://cdn.example.org/image/2.png"`), graphic, end}, "", nil, "", "", []string{image, "https://cdn.example.org/image/2.png"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newWSTestServer(t, func(conn *websocket.Conn, _ int) {
				serveAny(conn, nil, func(conn *websocket.Conn) {
					payload := strings.Join(tc.frames, rs) + rs
					if err := conn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
						t.Errorf("write fixture: %v", err)
						return
					}
					drain(conn)
				})
			})
			c := &Client{WSBase: srv.wsURL(), Dialer: &websocket.Dialer{}, HTTPHeader: http.Header{}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req := Request{Text: "Generate an image", Tone: "magic"}
			var res Result
			var err error
			switch tc.mode {
			case "delta":
				res, err = c.ChatWithDelta(ctx, testAccount, req, func(string) error { return nil })
			case "events":
				res, err = c.ChatWithEvents(ctx, testAccount, req, func(StreamEvent) error { return nil })
			default:
				res, err = c.Chat(ctx, testAccount, req)
			}
			if tc.errText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errText) {
					t.Fatalf("got %v, want error containing %q", err, tc.errText)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if res.Text == "" && (res.derived == nil || !res.derived.imgDone) {
				t.Fatal("image-only result should reuse validated images")
			}
			if res.Text != tc.text || !slices.Equal(res.ImageURLs(), tc.images) {
				t.Fatalf("got %q %v, want %q %v", res.Text, res.ImageURLs(), tc.text, tc.images)
			}
		})
	}
}

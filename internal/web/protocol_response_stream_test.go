package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// legacyChunkFrame reproduces the pre-change per-delta encoding: a nested map
// tree marshalled with mustJSON and framed as "data: ...\n\n".
func legacyChunkFrame(id, model string, created int64, delta map[string]any) string {
	chunk := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}},
	}
	return "data: " + mustJSON(chunk) + "\n\n"
}

func TestStreamChunkMatchesLegacyMapEncoding(t *testing.T) {
	id := "chatcmpl-1"
	model := "m365-copilot"
	const created = int64(1700000000)

	cases := []struct {
		name    string
		delta   streamDelta
		legacy  map[string]any
		content string
	}{
		{
			name:    "first text delta",
			delta:   streamDelta{Content: strPtr("hi"), Role: "assistant"},
			legacy:  map[string]any{"content": "hi", "role": "assistant"},
			content: "hi",
		},
		{
			name:    "later text delta",
			delta:   streamDelta{Content: strPtr("there")},
			legacy:  map[string]any{"content": "there"},
			content: "there",
		},
		{
			name:    "first reasoning delta",
			delta:   streamDelta{ReasoningContent: strPtr("think"), Role: "assistant"},
			legacy:  map[string]any{"reasoning_content": "think", "role": "assistant"},
			content: "think",
		},
		{
			name:    "later reasoning delta",
			delta:   streamDelta{ReasoningContent: strPtr("more")},
			legacy:  map[string]any{"reasoning_content": "more"},
			content: "more",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chunk := streamChunk{
				ID:      id,
				Object:  "chat.completion.chunk",
				Model:   model,
				Created: created,
				Choices: []streamChoice{{Delta: tc.delta, Index: 0}},
			}
			rec := httptest.NewRecorder()
			sw := newSSEWriter(rec, rec)
			if err := sw.dataJSON(&chunk); err != nil {
				t.Fatalf("dataJSON: %v", err)
			}
			want := legacyChunkFrame(id, model, created, tc.legacy)
			if got := rec.Body.String(); got != want {
				t.Fatalf("frame mismatch\n got: %q\nwant: %q", got, want)
			}
		})
	}
}

// A reused chunk must not leak the previous delta's role, content or reasoning
// fields, and frames must reach the client in emission order.
func TestReusedStreamChunkKeepsFrameOrder(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := newSSEWriter(rec, rec)

	chunk := streamChunk{
		ID:      "chatcmpl-2",
		Object:  "chat.completion.chunk",
		Model:   "m365-copilot",
		Choices: make([]streamChoice, 1),
	}

	emitText := func(part string, first bool) {
		chunk.Created = 1700000000
		chunk.Choices[0].Delta.Content = &part
		chunk.Choices[0].Delta.ReasoningContent = nil
		if first {
			chunk.Choices[0].Delta.Role = "assistant"
		} else {
			chunk.Choices[0].Delta.Role = ""
		}
		if err := sw.dataJSON(&chunk); err != nil {
			t.Fatalf("dataJSON text: %v", err)
		}
	}
	emitReasoning := func(part string, first bool) {
		chunk.Created = 1700000000
		chunk.Choices[0].Delta.Content = nil
		chunk.Choices[0].Delta.ReasoningContent = &part
		if first {
			chunk.Choices[0].Delta.Role = "assistant"
		} else {
			chunk.Choices[0].Delta.Role = ""
		}
		if err := sw.dataJSON(&chunk); err != nil {
			t.Fatalf("dataJSON reasoning: %v", err)
		}
	}

	emitText("a", true)
	emitReasoning("b", false)
	emitText("c", false)
	if err := sw.data("[DONE]"); err != nil {
		t.Fatalf("data: %v", err)
	}

	want := legacyChunkFrame("chatcmpl-2", "m365-copilot", 1700000000, map[string]any{"content": "a", "role": "assistant"}) +
		legacyChunkFrame("chatcmpl-2", "m365-copilot", 1700000000, map[string]any{"reasoning_content": "b"}) +
		legacyChunkFrame("chatcmpl-2", "m365-copilot", 1700000000, map[string]any{"content": "c"}) +
		"data: [DONE]\n\n"
	if got := rec.Body.String(); got != want {
		t.Fatalf("stream mismatch\n got: %q\nwant: %q", got, want)
	}
	if n := strings.Count(rec.Body.String(), "data: "); n != 4 {
		t.Fatalf("expected 4 frames, got %d", n)
	}
}

// The raw framing helpers other handlers call must keep their exact bytes.
func TestSSEFrameHelpersUnchanged(t *testing.T) {
	rec := httptest.NewRecorder()
	f := http.Flusher(rec)
	if err := sseWriteFrame(rec, f, "message_stop", map[string]any{"type": "message_stop"}); err != nil {
		t.Fatalf("sseWriteFrame: %v", err)
	}
	if want := "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"; rec.Body.String() != want {
		t.Fatalf("sseWriteFrame got %q want %q", rec.Body.String(), want)
	}

	rec = httptest.NewRecorder()
	if err := sseDataRaw(rec, rec, "{\"a\":1}"); err != nil {
		t.Fatalf("sseDataRaw: %v", err)
	}
	if want := "data: {\"a\":1}\n\n"; rec.Body.String() != want {
		t.Fatalf("sseDataRaw got %q want %q", rec.Body.String(), want)
	}

	rec = httptest.NewRecorder()
	if err := sseSafeRaw(rec, rec, ": connected\n\n"); err != nil {
		t.Fatalf("sseSafeRaw: %v", err)
	}
	if want := ": connected\n\n"; rec.Body.String() != want {
		t.Fatalf("sseSafeRaw got %q want %q", rec.Body.String(), want)
	}
}

func strPtr(s string) *string { return &s }

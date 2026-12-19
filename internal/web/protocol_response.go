package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const maxPooledBufferCapacity = 64 << 10
const maxPooledBuffers = 64

var responseBufferPool = make(chan *bytes.Buffer, maxPooledBuffers)

func getResponseBuffer() *bytes.Buffer {
	select {
	case b := <-responseBufferPool:
		b.Reset()
		return b
	default:
		return new(bytes.Buffer)
	}
}

func putResponseBuffer(b *bytes.Buffer) {
	if b == nil || b.Cap() > maxPooledBufferCapacity {
		return
	}
	b.Reset()
	select {
	case responseBufferPool <- b:
	default:
	}
}

func openAIChoice(v map[string]any) (map[string]any, string) {
	choices, _ := v["choices"].([]any)
	if len(choices) == 0 {
		return nil, ""
	}
	c, _ := choices[0].(map[string]any)
	m, _ := c["message"].(map[string]any)
	finish, _ := c["finish_reason"].(string)
	return m, finish
}

func writeAnthropicResult(w http.ResponseWriter, model string, stream bool, src map[string]any) {
	id := "msg_" + uuid.NewString()
	msg, finish := openAIChoice(src)
	sanitizePublicAssistantMessage(msg, model)
	blocks := []any{}
	stop := "end_turn"
	if reasoning, _ := msg["reasoning_content"].(string); reasoning != "" {
		blocks = append(blocks, map[string]any{"type": "thinking", "thinking": reasoning, "signature": ""})
	}
	if calls, ok := msg["tool_calls"].([]any); ok {
		stop = "tool_use"
		for _, raw := range calls {
			tc, _ := raw.(map[string]any)
			fn, _ := tc["function"].(map[string]any)
			var input any = map[string]any{}
			if a, ok := fn["arguments"].(string); ok {
				_ = json.Unmarshal([]byte(a), &input)
			}
			blocks = append(blocks, map[string]any{"type": "tool_use", "id": tc["id"], "name": fn["name"], "input": input})
		}
	} else {
		switch content := msg["content"].(type) {
		case []any:
			for _, raw := range content {
				part, _ := raw.(map[string]any)
				switch part["type"] {
				case "text":
					if t, _ := part["text"].(string); t != "" {
						blocks = append(blocks, map[string]any{"type": "text", "text": t})
					}
				case "image_url":
					img, _ := part["image_url"].(map[string]any)
					if u, _ := img["url"].(string); u != "" {
						if strings.HasPrefix(u, "data:") {
							parts := strings.SplitN(u, ",", 2)
							meta := parts[0]
							b64 := ""
							if len(parts) == 2 {
								b64 = parts[1]
							}
							media := strings.TrimPrefix(meta, "data:")
							media = strings.SplitN(media, ";", 2)[0]
							blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": media, "data": b64}})
						} else {
							blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": u}})
						}
					}
				}
			}
		default:
			blocks = append(blocks, map[string]any{"type": "text", "text": fmt.Sprint(content)})
		}
		if len(blocks) == 0 {
			blocks = append(blocks, map[string]any{"type": "text", "text": ""})
		}
	}
	_ = finish
	inputTokens := int64(0)
	outputTokens := int64(0)
	if u, ok := src["usage"].(map[string]any); ok {
		if v, ok := u["prompt_tokens"]; ok {
			if n, ok := v.(int64); ok {
				inputTokens = n
			}
			if n, ok := v.(float64); ok {
				inputTokens = int64(n)
			}
		}
		if v, ok := u["completion_tokens"]; ok {
			if n, ok := v.(int64); ok {
				outputTokens = n
			}
			if n, ok := v.(float64); ok {
				outputTokens = int64(n)
			}
		}
	}
	out := map[string]any{"id": id, "type": "message", "role": "assistant", "model": model, "content": blocks, "stop_reason": stop, "stop_sequence": nil, "usage": map[string]any{"input_tokens": inputTokens, "output_tokens": outputTokens}}
	if !stream {
		jsonOut(w, out)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	f, _ := w.(http.Flusher)
	aborted := false
	emitter := newSSEEmitter(w, f)
	emit := func(n string, v any) {
		if aborted {
			return
		}
		if err := emitter.frame(n, v); err != nil {
			aborted = true
		}
	}
	emit("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": id, "type": "message", "role": "assistant", "model": model, "content": []any{}, "stop_reason": nil, "usage": map[string]any{"input_tokens": inputTokens, "output_tokens": 0}}})
	for i, b := range blocks {
		m, _ := b.(map[string]any)
		startBlock := b
		blockType := ""
		if t, _ := m["type"].(string); t != "" {
			blockType = t
		}
		switch blockType {
		case "tool_use":
			startBlock = map[string]any{"type": "tool_use", "id": m["id"], "name": m["name"], "input": map[string]any{}}
		case "thinking":
			startBlock = map[string]any{"type": "thinking", "thinking": "", "signature": ""}
		case "image":
			startBlock = map[string]any{"type": "image", "source": m["source"]}
		}
		emit("content_block_start", map[string]any{"type": "content_block_start", "index": i, "content_block": startBlock})
		switch blockType {
		case "text":
			emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "text_delta", "text": m["text"]}})
		case "tool_use":
			partial, _ := json.Marshal(m["input"])
			emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(partial)}})
		case "thinking":
			emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "thinking_delta", "thinking": m["thinking"]}})
		}
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
	}
	emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": outputTokens}})
	emit("message_stop", map[string]any{"type": "message_stop"})
}

// sseEmitter writes SSE frames to one response. It keeps a single
// ResponseController and a pooled buffer for the whole stream so that a
// per-delta frame costs one marshal plus one write.
type sseEmitter struct {
	w  http.ResponseWriter
	f  http.Flusher
	rc *http.ResponseController
}

func newSSEEmitter(w http.ResponseWriter, f http.Flusher) *sseEmitter {
	return &sseEmitter{w: w, f: f, rc: http.NewResponseController(w)}
}

func (e *sseEmitter) writeBytes(p []byte) error {
	_ = e.rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if _, err := e.w.Write(p); err != nil {
		return err
	}
	if e.f != nil {
		e.f.Flush()
	}
	return nil
}

func (e *sseEmitter) writeString(payload string) error {
	_ = e.rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.WriteString(e.w, payload); err != nil {
		return err
	}
	if e.f != nil {
		e.f.Flush()
	}
	return nil
}

// encodeJSONInto appends the JSON form of v to b. It matches json.Marshal
// byte for byte; the trailing newline json.Encoder adds is dropped.
func encodeJSONInto(b *bytes.Buffer, v any) {
	if err := json.NewEncoder(b).Encode(v); err != nil {
		return
	}
	if n := b.Len(); n > 0 && b.Bytes()[n-1] == '\n' {
		b.Truncate(n - 1)
	}
}

func (e *sseEmitter) frame(name string, value any) error {
	b := getResponseBuffer()
	b.WriteString("event: ")
	b.WriteString(name)
	b.WriteString("\ndata: ")
	encodeJSONInto(b, value)
	b.WriteString("\n\n")
	err := e.writeBytes(b.Bytes())
	putResponseBuffer(b)
	return err
}

func (e *sseEmitter) data(data string) error {
	b := getResponseBuffer()
	b.WriteString("data: ")
	b.WriteString(data)
	b.WriteString("\n\n")
	err := e.writeBytes(b.Bytes())
	putResponseBuffer(b)
	return err
}

func (e *sseEmitter) dataJSON(value any) error {
	b := getResponseBuffer()
	b.WriteString("data: ")
	encodeJSONInto(b, value)
	b.WriteString("\n\n")
	err := e.writeBytes(b.Bytes())
	putResponseBuffer(b)
	return err
}

// sseWriteFrame writes one SSE frame and flushes; a write error (client gone,
// deadline exceeded) aborts the stream instead of leaving the handler blocked.
func sseWriteFrame(w http.ResponseWriter, f http.Flusher, name string, value any) error {
	return newSSEEmitter(w, f).frame(name, value)
}

// sseDataRaw writes a raw "data: ..." frame with the same write deadline.
func sseDataRaw(w http.ResponseWriter, f http.Flusher, data string) error {
	return newSSEEmitter(w, f).data(data)
}

// sseSafeRaw writes a pre-formatted frame (e.g. ": connected" or "[DONE]").
func sseSafeRaw(w http.ResponseWriter, f http.Flusher, payload string) error {
	return newSSEEmitter(w, f).writeString(payload)
}

// sseWriter serializes all writes to one streaming response. Keepalive
// goroutines and the main emit loop would otherwise interleave partial
// frames on the shared ResponseWriter (net/http writes are not goroutine-safe).
type sseWriter struct {
	e         *sseEmitter
	mu        sync.Mutex
	committed bool
}

func newSSEWriter(w http.ResponseWriter, f http.Flusher) *sseWriter {
	return &sseWriter{e: newSSEEmitter(w, f)}
}

func (s *sseWriter) commitLocked() {
	if s.committed {
		return
	}
	s.e.w.Header().Set("Content-Type", "text/event-stream")
	s.e.w.Header().Set("Cache-Control", "no-cache")
	s.e.w.Header().Set("Connection", "keep-alive")
	s.e.w.Header().Set("X-Accel-Buffering", "no")
	s.committed = true
}

func (s *sseWriter) raw(payload string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commitLocked()
	return s.e.writeString(payload)
}

func (s *sseWriter) isCommitted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.committed
}

func (s *sseWriter) data(data string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commitLocked()
	return s.e.data(data)
}

func (s *sseWriter) dataJSON(value any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commitLocked()
	return s.e.dataJSON(value)
}

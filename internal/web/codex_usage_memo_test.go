package web

import (
	"encoding/json"
	"testing"

	"m365-copilot2api/internal/chathub"
)

func memoTestMessages() []oaiMsg {
	return []oaiMsg{
		{Role: "system", Content: "you are a helpful assistant with a fairly long system preamble"},
		{Role: "user", Content: "请帮我分析这段代码的性能问题，并给出优化建议。"},
		{Role: "assistant", ToolCalls: []map[string]any{{"id": "call_1", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"path":"internal/web/usage.go"}`}}}},
		{Role: "tool", ToolCallID: "call_1", Content: "package web\nfunc main() {}\n"},
		{Role: "assistant", Content: "这段代码的问题在于每次查询都复制了全量切片。"},
	}
}

// The memoized estimator must return exactly what an unmemoized estimator
// returns, including when the budget pass already encoded the same history.
func TestTokenMemoMatchesUncachedEstimate(t *testing.T) {
	for _, model := range []string{"gpt-5.5", "claude-sonnet"} {
		msgs := memoTestMessages()
		tools := []chathub.Tool{{Type: "function", Function: json.RawMessage(`{"name":"read_file"}`)}}
		toolChoice := map[string]any{"type": "function", "name": "read_file"}
		output := "优化方式是只复制需要的窗口。"

		rawCount, rawSource := rawTokenEstimator(model)
		want := estimateResponsesUsageWith(rawCount, rawSource, msgs, tools, toolChoice, output)

		// Prime the memo the way a real request does: budget pass first.
		buildAtoms(msgs)

		got := estimateResponsesUsage(model, msgs, tools, toolChoice, output)
		if got.Source != want.Source {
			t.Fatalf("model=%s source=%q want %q", model, got.Source, want.Source)
		}
		for _, k := range []string{"input_tokens", "output_tokens", "total_tokens"} {
			if got.Values[k] != want.Values[k] {
				t.Fatalf("model=%s %s=%v want %v", model, k, got.Values[k], want.Values[k])
			}
		}
	}
}

func TestTokenMemoKeepsSourcesSeparate(t *testing.T) {
	text := "mixed 中文 and ascii text for token counting"
	tik, _ := rawTokenEstimator("gpt-4")
	heur, _ := rawTokenEstimator("claude-sonnet")
	if tik(text) == heur(text) {
		t.Skip("tiktoken and heuristic agree on this sample; nothing to separate")
	}
	memoTik := memoizedTokenCounter(usageSourceTiktoken, tik)
	memoHeur := memoizedTokenCounter(usageSourceHeuristic, heur)
	if memoTik(text) != tik(text) {
		t.Fatalf("tiktoken memo drifted: %d want %d", memoTik(text), tik(text))
	}
	if memoHeur(text) != heur(text) {
		t.Fatalf("heuristic memo drifted: %d want %d", memoHeur(text), heur(text))
	}
	if memoTik(text) == memoHeur(text) {
		t.Fatal("memoized counters must not share entries across sources")
	}
}

func TestTokenMemoEvictsWhenOverBudget(t *testing.T) {
	prev := tokenMemo
	tokenMemo = &tokenCountMemo{}
	t.Cleanup(func() { tokenMemo = prev })

	count := func(string) int { return 7 }
	memo := memoizedTokenCounter("test-source", count)
	payload := make([]byte, 4096)
	for i := range payload {
		payload[i] = 'a'
	}
	for i := 0; i < 4000; i++ {
		if got := memo(string(payload) + string(rune('a'+i%26))); got != 7 {
			t.Fatalf("unexpected count %d", got)
		}
	}
	tokenMemo.mu.Lock()
	bytes := tokenMemo.bytes
	entries := len(tokenMemo.counts)
	tokenMemo.mu.Unlock()
	if bytes > tokenMemoMaxBytes {
		t.Fatalf("memo grew past budget: %d > %d", bytes, tokenMemoMaxBytes)
	}
	if entries == 0 {
		t.Fatal("memo must stay usable after eviction")
	}
}

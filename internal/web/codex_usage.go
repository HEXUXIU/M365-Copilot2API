package web

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"unicode"

	tiktoken "github.com/tiktoken-go/tokenizer"

	"m365-copilot2api/internal/chathub"
)

const (
	usageSourceTiktoken  = "tiktoken_o200k_base_estimate"
	usageSourceHeuristic = "heuristic_character_estimate"

	// These cover visible request framing not represented by literal message text.
	// They are conservative estimates, not ChatHub billing-token claims.
	requestProtocolTokens    = 4
	messageProtocolTokens    = 4
	toolProtocolTokens       = 6
	toolChoiceProtocolTokens = 2
	replyPrimingTokens       = 3
	outputProtocolTokens     = 3
)

var (
	gptTokenizerOnce sync.Once
	gptTokenizer     tiktoken.Codec
	gptTokenizerErr  error
)

func getGPTTokenizer() (tiktoken.Codec, error) {
	gptTokenizerOnce.Do(func() {
		// The vocabulary is embedded in the binary, so this never needs network or cache state.
		gptTokenizer, gptTokenizerErr = tiktoken.Get(tiktoken.O200kBase)
	})
	return gptTokenizer, gptTokenizerErr
}

func heuristicTokenCount(text string) int {
	ascii, other := 0, 0
	for _, r := range text {
		if unicode.IsSpace(r) {
			continue
		}
		if r <= 0x7f {
			ascii++
		} else {
			other++
		}
	}
	if ascii == 0 && other == 0 {
		return 0
	}
	return (ascii+3)/4 + other
}

type responsesUsageEstimate struct {
	Values map[string]any
	Source string
}

// rawTokenEstimator returns the unmemoized counter for a model.
func rawTokenEstimator(model string) (func(string) int, string) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "gpt-") {
		if enc, err := getGPTTokenizer(); err == nil {
			return func(text string) int {
				ids, _, err := enc.Encode(text)
				if err != nil {
					return heuristicTokenCount(text)
				}
				return len(ids)
			}, usageSourceTiktoken
		}
	}
	return heuristicTokenCount, usageSourceHeuristic
}

// tokenEstimator memoizes text->token counts so the budget pass and the usage
// pass, which walk the same history within one request, encode each string once.
// Keys carry the estimator source, so tiktoken and heuristic counts never mix.
func tokenEstimator(model string) (func(string) int, string) {
	count, source := rawTokenEstimator(model)
	return memoizedTokenCounter(source, count), source
}

const (
	tokenMemoMaxBytes = 8 << 20
	tokenMemoMaxText  = 1 << 20
)

type tokenCountMemo struct {
	mu     sync.Mutex
	counts map[string]int
	bytes  int
}

var tokenMemo = &tokenCountMemo{}

func memoizedTokenCounter(source string, count func(string) int) func(string) int {
	return func(text string) int {
		if len(text) > tokenMemoMaxText {
			return count(text)
		}
		key := source + "\x00" + text
		tokenMemo.mu.Lock()
		v, ok := tokenMemo.counts[key]
		tokenMemo.mu.Unlock()
		if ok {
			return v
		}
		v = count(text)
		tokenMemo.mu.Lock()
		if tokenMemo.counts == nil {
			tokenMemo.counts = make(map[string]int)
		}
		if _, dup := tokenMemo.counts[key]; !dup {
			tokenMemo.counts[key] = v
			tokenMemo.bytes += len(key) + 8
			if tokenMemo.bytes > tokenMemoMaxBytes {
				tokenMemo.counts = make(map[string]int)
				tokenMemo.bytes = 0
			}
		}
		tokenMemo.mu.Unlock()
		return v
	}
}

func serializedTokenCount(v any, count func(string) int) int {
	if s, ok := v.(string); ok {
		return count(s)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return count(fmt.Sprint(v))
	}
	return count(string(b))
}

// estimateResponsesUsage is a local Codex context estimate, never billing data.
func estimateResponsesUsage(model string, input []oaiMsg, tools []chathub.Tool, toolChoice any, output string) responsesUsageEstimate {
	count, source := tokenEstimator(model)
	return estimateResponsesUsageWith(count, source, input, tools, toolChoice, output)
}

func estimateResponsesUsageWith(count func(string) int, source string, input []oaiMsg, tools []chathub.Tool, toolChoice any, output string) responsesUsageEstimate {
	in := requestProtocolTokens + replyPrimingTokens
	for _, message := range input {
		in += messageProtocolTokens
		in += count(message.Role)
		in += serializedTokenCount(message.Content, count)
		in += count(message.Name)
		in += count(message.ToolCallID)
		for _, call := range message.ToolCalls {
			in += serializedTokenCount(call, count)
		}
	}
	for _, tool := range tools {
		in += toolProtocolTokens + serializedTokenCount(tool, count)
	}
	if toolChoice != nil {
		in += toolChoiceProtocolTokens + serializedTokenCount(toolChoice, count)
	}
	out := count(output)
	if output != "" {
		out += outputProtocolTokens
	}
	return responsesUsageEstimate{Values: map[string]any{"input_tokens": in, "output_tokens": out, "total_tokens": in + out}, Source: source}
}

func localUsageMetadata(source string) map[string]any {
	return map[string]any{
		"usage_source":               source,
		"usage_values_are_estimates": true,
		"usage_estimate_scope":       "visible_request_and_completion",
		"usage_includes":             []string{"message_content", "message_framing", "tool_schemas", "tool_choice", "tool_calls", "completion_framing"},
	}
}

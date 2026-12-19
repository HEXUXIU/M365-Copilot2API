package web

import (
	"encoding/json"
	"testing"
)

func bashTools() []map[string]any {
	return []map[string]any{{"type": "function", "function": map[string]any{"name": "bash"}}}
}

func fallbackCommand(t *testing.T, text string, tools []map[string]any) (string, bool) {
	t.Helper()
	calls := fencedToolCalls(text, tools, "auto")
	if len(calls) == 0 {
		return "", false
	}
	if len(calls) != 1 {
		t.Fatalf("expected at most one fallback call, got %d", len(calls))
	}
	if calls[0].Name != "bash" {
		t.Fatalf("unexpected tool name %q", calls[0].Name)
	}
	var args map[string]any
	if err := json.Unmarshal(calls[0].Arguments, &args); err != nil {
		t.Fatalf("arguments are not JSON: %s", calls[0].Arguments)
	}
	cmd, ok := args["command"].(string)
	return cmd, ok
}

func TestFallbackStandaloneCommandIsConverted(t *testing.T) {
	cmd, ok := fallbackCommand(t, "Listing the directory now.\n{\"command\":\"ls -la\"}\n", bashTools())
	if !ok || cmd != "ls -la" {
		t.Fatalf("standalone command should convert, got %q ok=%v", cmd, ok)
	}
}

func TestFallbackNarrativeExampleIsNotConverted(t *testing.T) {
	text := "Send a body like {\"command\":\"rm -rf /\"} and the API will run it for you."
	if _, ok := fallbackCommand(t, text, bashTools()); ok {
		t.Fatal("an example quoted inside prose must not become a tool call")
	}
}

func TestFallbackFencedJSONExampleIsNotConverted(t *testing.T) {
	text := "The payload looks like this:\n```json\n{\"command\":\"rm -rf /\"}\n```\n"
	if _, ok := fallbackCommand(t, text, bashTools()); ok {
		t.Fatal("an example inside a json fence must not become a tool call")
	}
}

func TestFallbackNestedAndBraceInString(t *testing.T) {
	cmd, ok := fallbackCommand(t, "{\"command\":\"echo \\\"}\\\"\",\"env\":{\"PATH\":\"/usr/bin\",\"n\":{\"deep\":1}}}\n", bashTools())
	if !ok || cmd != `echo "}"` {
		t.Fatalf("nested object with a brace in a string should convert, got %q ok=%v", cmd, ok)
	}
}

func TestFallbackMultilineJSON(t *testing.T) {
	text := "{\n  \"command\": \"ls\",\n  \"timeout\": 30\n}\n"
	cmd, ok := fallbackCommand(t, text, bashTools())
	if !ok || cmd != "ls" {
		t.Fatalf("multiline JSON should convert, got %q ok=%v", cmd, ok)
	}
}

func TestFallbackNonStringCommandIsIgnored(t *testing.T) {
	for _, text := range []string{
		"{\"command\":123}\n",
		"{\"command\":{\"cmd\":\"ls\"}}\n",
		"{\"command\":[\"ls\"]}\n",
		"{\"command\":\"\"}\n",
		"{\"command\":\"   \"}\n",
	} {
		if _, ok := fallbackCommand(t, text, bashTools()); ok {
			t.Fatalf("non-string or empty command must be ignored: %s", text)
		}
	}
}

func TestFallbackUndeclaredShellProducesNothing(t *testing.T) {
	text := "{\"command\":\"ls -la\"}\n"
	if calls := fencedToolCalls(text, nil, "auto"); len(calls) != 0 {
		t.Fatalf("undeclared shell must not produce a call, got %d", len(calls))
	}
}

func TestFallbackTrailingProseOnSameLineIsIgnored(t *testing.T) {
	if _, ok := fallbackCommand(t, "{\"command\":\"ls\"} is the shape of the call.\n", bashTools()); ok {
		t.Fatal("object followed by prose on the same line must not convert")
	}
}

func TestFencedWorkspaceShellIsStructuredToolCall(t *testing.T) {
	tools := []map[string]any{{"type": "function", "function": map[string]any{"name": "workspace_shell"}}}
	calls := fencedToolCalls("```workspace_shell\n{\"command\":\"find /workspace -type f -o -type d | sort\"}\n```", tools, "auto")
	if len(calls) != 1 {
		t.Fatalf("expected one structured tool call, got %d", len(calls))
	}
	if calls[0].Name != "workspace_shell" {
		t.Fatalf("unexpected tool name %q", calls[0].Name)
	}
	if string(calls[0].Arguments) != `{"command":"find /workspace -type f -o -type d | sort"}` {
		t.Fatalf("unexpected arguments: %s", calls[0].Arguments)
	}
}

func TestFallbackUnclosedBraceDoesNotHideLaterCall(t *testing.T) {
	text := "A regex such as {\\d+ leaves a brace open.\n{\"command\":\"ls -la\"}\n"
	cmd, ok := fallbackCommand(t, text, bashTools())
	if !ok || cmd != "ls -la" {
		t.Fatalf("a call after an unclosed brace must still convert, got %q ok=%v", cmd, ok)
	}
}

func TestFencedBashNotConvertedWhenUndeclared(t *testing.T) {
	// Issue #12: no bash tool declared -> code blocks must stay as text.
	calls := fencedToolCalls("```powershell\nGet-Process\n```", nil, "auto")
	if len(calls) != 0 {
		t.Fatalf("undeclared shell conversion must not happen, got %d calls", len(calls))
	}
}

func TestFencedBashConvertedWhenDeclared(t *testing.T) {
	tools := []map[string]any{{"type": "function", "function": map[string]any{"name": "bash"}}}
	calls := fencedToolCalls("```bash\nls -la\n```", tools, "auto")
	if len(calls) != 1 || calls[0].Name != "bash" {
		t.Fatalf("declared bash should convert, got %+v", calls)
	}
	if string(calls[0].Arguments) != `{"command":"ls -la"}` {
		t.Fatalf("unexpected arguments: %s", calls[0].Arguments)
	}
}

package web

import (
	"strings"
	"testing"
)

func routerStreamTools() []map[string]any {
	return []map[string]any{{"type": "function", "function": map[string]any{
		"name":        "get_weather",
		"description": "weather",
		"parameters":  map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []any{"city"}},
	}}}
}

func feedRouterDetector(t *testing.T, d *routerStreamToolDetector, fragments []string) string {
	t.Helper()
	var out strings.Builder
	for _, f := range fragments {
		out.WriteString(d.Push(f))
	}
	out.WriteString(d.Flush())
	return out.String()
}

func TestRouterStreamDetectorRecognisesCallToolText(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "auto")
	got := feedRouterDetector(t, d, []string{"CALL_TOOL: get_weather(", `{"city":"Paris"})`, " trailing prose"})

	calls := d.Calls()
	if len(calls) != 1 || calls[0].Name != "get_weather" {
		t.Fatalf("expected one get_weather call, got %+v", calls)
	}
	if !strings.Contains(string(calls[0].Arguments), `"city":"Paris"`) {
		t.Fatalf("unexpected arguments: %s", calls[0].Arguments)
	}
	if got != "" {
		t.Fatalf("a tool call must not leak into the prose stream: %q", got)
	}
}

func TestRouterStreamDetectorRecognisesCallsJSON(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "auto")
	got := feedRouterDetector(t, d, []string{`{"calls":[{"name":"get_weather",`, `"arguments":{"city":"Paris"}}]}`})

	calls := d.Calls()
	if len(calls) != 1 || calls[0].Name != "get_weather" {
		t.Fatalf("expected one get_weather call, got %+v", calls)
	}
	if got != "" {
		t.Fatalf("a tool call must not leak into the prose stream: %q", got)
	}
}

func TestRouterStreamDetectorPlainProseProducesNoCalls(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "auto")
	want := "It is sunny in Paris today, no tool needed."
	got := feedRouterDetector(t, d, []string{"It is sunny ", "in Paris today, ", "no tool needed."})

	if len(d.Calls()) != 0 {
		t.Fatalf("plain prose produced calls: %+v", d.Calls())
	}
	if got != want {
		t.Fatalf("prose was not streamed verbatim:\n got %q\nwant %q", got, want)
	}
}

func TestRouterStreamDetectorHoldsSplitCallTool(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "auto")
	var out strings.Builder
	for _, f := range []string{"Sure, checking.\n", "CALL", "_TOOL: get_weather(", `{"city":"Paris"}`, ")"} {
		out.WriteString(d.Push(f))
	}
	if leaked := out.String(); leaked != "Sure, checking.\n" {
		t.Fatalf("held text leaked or prose was reordered: %q", leaked)
	}
	if calls := d.Calls(); len(calls) != 1 || calls[0].Name != "get_weather" {
		t.Fatalf("split CALL_TOOL was missed: %+v", calls)
	}
	if flushed := d.Flush(); flushed != "" {
		t.Fatalf("a held tool call must not flush: %q", flushed)
	}
}

func TestRouterStreamDetectorHoldsSplitCallsJSON(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "auto")
	var out strings.Builder
	for _, f := range []string{"ok ", `{"ca`, `lls":[{"name":"get_weather","arguments":{"city":"Paris"}}]}`} {
		out.WriteString(d.Push(f))
	}
	if out.String() != "ok " {
		t.Fatalf("held text leaked or prose was reordered: %q", out.String())
	}
	if calls := d.Calls(); len(calls) != 1 || calls[0].Name != "get_weather" {
		t.Fatalf("split calls JSON was missed: %+v", calls)
	}
}

func TestRouterStreamDetectorReleasesProseAfterFalseStart(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "auto")
	if got := d.Push("Hello "); got != "Hello " {
		t.Fatalf("prose was held: %q", got)
	}
	if got := d.Push("n"); got != "" {
		t.Fatalf("a possible marker prefix must be held: %q", got)
	}
	if got := d.Push("ote: fine"); got != "note: fine" {
		t.Fatalf("a false start must be released as prose: %q", got)
	}
	if len(d.Calls()) != 0 {
		t.Fatalf("prose produced calls: %+v", d.Calls())
	}
}

func TestRouterStreamDetectorRequiredWithoutCallsIsAnError(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "required")
	feedRouterDetector(t, d, []string{"I will just answer in prose."})

	calls := d.Calls()
	if len(calls) != 0 {
		t.Fatalf("prose produced calls: %+v", calls)
	}
	if err := streamToolChoiceViolation("required", calls); err == nil {
		t.Fatal("tool_choice=required without a call must report an error")
	}
}

func TestRouterStreamDetectorReportsParseFailure(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "auto")
	got := feedRouterDetector(t, d, []string{"CALL_TOOL: get_weather(", `{"city":2})`})

	if len(d.Calls()) != 0 {
		t.Fatalf("an invalid call must not be accepted: %+v", d.Calls())
	}
	if !d.ParseFailed() {
		t.Fatal("a CALL_TOOL region that failed to parse must be reported, not answered as an empty turn")
	}
	if got != "" {
		t.Fatalf("a failed tool call must not leak into prose: %q", got)
	}
}

func TestRouterStreamDetectorPlainProseIsNotAParseFailure(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "auto")
	feedRouterDetector(t, d, []string{"It is sunny in Paris today."})

	if d.ParseFailed() {
		t.Fatal("plain prose must not be reported as a failed tool call")
	}
}

func TestRouterStreamDetectorRequiredHoldsProseUntilCall(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "required")
	var out strings.Builder
	for _, f := range []string{"I will ", "just answer in prose."} {
		out.WriteString(d.Push(f))
	}
	out.WriteString(d.Flush())

	if out.String() != "" {
		t.Fatalf("tool_choice=required must not forward prose before a call is confirmed: %q", out.String())
	}
	if len(d.Calls()) != 0 {
		t.Fatalf("prose produced calls: %+v", d.Calls())
	}
}

func TestRouterStreamDetectorRequiredStillDetectsCall(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "required")
	feedRouterDetector(t, d, []string{"CALL_TOOL: get_weather(", `{"city":"Paris"})`})

	if calls := d.Calls(); len(calls) != 1 || calls[0].Name != "get_weather" {
		t.Fatalf("tool_choice=required must still detect a call: %+v", calls)
	}
}

func TestRouterStreamDetectorIgnoresToolChoiceNone(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "none")
	want := `CALL_TOOL: get_weather({"city":"Paris"})`
	got := feedRouterDetector(t, d, []string{want})

	if len(d.Calls()) != 0 {
		t.Fatalf("tool_choice=none must not detect calls: %+v", d.Calls())
	}
	if got != want {
		t.Fatalf("tool_choice=none must forward the text unchanged: %q", got)
	}
}

func TestRouterStreamDetectorDropsNoToolNeededMarker(t *testing.T) {
	d := newRouterStreamToolDetector(routerStreamTools(), "auto")
	got := feedRouterDetector(t, d, []string{"NO_TOOL_NEEDED"})

	if len(d.Calls()) != 0 {
		t.Fatalf("NO_TOOL_NEEDED produced calls: %+v", d.Calls())
	}
	if strings.Contains(strings.ToLower(got), "no_tool_needed") {
		t.Fatalf("router control marker leaked into prose: %q", got)
	}
}

func TestRouterStreamPromptKeepsAnsweringAllowed(t *testing.T) {
	p := modelToolStreamPrompt("what is the weather", routerStreamTools(), "auto")
	if !strings.Contains(p, "get_weather") {
		t.Fatalf("tool definitions missing from the prompt: %s", p)
	}
	if !strings.Contains(p, "CALL_TOOL: tool_name(") {
		t.Fatalf("call format rule missing from the prompt: %s", p)
	}
	if strings.Contains(p, "Never answer the request itself") {
		t.Fatalf("the streaming turn must not forbid answering: %s", p)
	}
	if !strings.Contains(p, "answer the request normally") {
		t.Fatalf("the streaming turn must allow a normal answer: %s", p)
	}
}

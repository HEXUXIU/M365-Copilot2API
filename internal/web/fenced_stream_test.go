package web

import (
	"strings"
	"testing"
)

func streamDetectorTools() []map[string]any {
	return []map[string]any{{"type": "function", "function": map[string]any{"name": "bash"}}}
}

func feedStreamDetector(t *testing.T, d *streamToolDetector, fragments []string) string {
	t.Helper()
	var out strings.Builder
	for _, f := range fragments {
		out.WriteString(d.Push(f))
	}
	out.WriteString(d.Flush())
	return out.String()
}

func TestStreamToolDetectorPlainTextProducesNoCalls(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "auto")
	got := feedStreamDetector(t, d, []string{"Hello ", "world, ", "no tools here."})

	if got != "Hello world, no tools here." {
		t.Fatalf("plain text was not streamed verbatim: %q", got)
	}
	if len(d.Calls()) != 0 {
		t.Fatalf("plain text produced calls: %+v", d.Calls())
	}
}

func TestStreamToolDetectorRecognisesFencedToolCall(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "auto")
	got := feedStreamDetector(t, d, []string{
		"Running it now.\n```bash\n",
		"{\"command\":\"echo hi\"}\n```",
		"trailing prose",
	})

	calls := d.Calls()
	if len(calls) != 1 || calls[0].Name != "bash" {
		t.Fatalf("expected one bash call, got %+v", calls)
	}
	if !strings.Contains(string(calls[0].Arguments), `"command":"echo hi"`) {
		t.Fatalf("unexpected arguments: %s", calls[0].Arguments)
	}
	if !strings.Contains(got, "Running it now.") {
		t.Fatalf("prose before the call was dropped: %q", got)
	}
	if strings.Contains(got, "echo hi") {
		t.Fatalf("tool call leaked into the prose stream: %q", got)
	}
	if strings.Contains(got, "trailing prose") {
		t.Fatalf("text after a tool fence was released out of order: %q", got)
	}
	if !strings.Contains(d.Raw(), "echo hi") {
		t.Fatalf("raw fragment for logging is missing: %q", d.Raw())
	}
}

func TestStreamToolDetectorUnclosedFenceStaysText(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "auto")
	got := feedStreamDetector(t, d, []string{"look:\n```bash\n", "{\"command\":\"echo hi\"}"})

	if len(d.Calls()) != 0 {
		t.Fatalf("an unclosed fence must not become a call: %+v", d.Calls())
	}
	if !strings.Contains(got, "```bash") || !strings.Contains(got, "echo hi") {
		t.Fatalf("unclosed fence was not released as prose: %q", got)
	}
}

func TestStreamToolDetectorScansEachFenceOnce(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "auto")
	fence := "```bash\n{\"command\":\"echo hi\"}\n```"
	for i := 0; i < len(fence); i++ {
		d.Push(fence[i : i+1])
	}
	if calls := d.Calls(); len(calls) != 1 {
		t.Fatalf("byte-by-byte delivery produced %d calls: %+v", len(calls), calls)
	}

	d.Push("\n```bash\n{\"command\":\"ls\"}\n```")
	if calls := d.Calls(); len(calls) != 1 {
		t.Fatalf("a held stream must not keep producing calls: %+v", calls)
	}
	if out := d.Flush(); out != "" {
		t.Fatalf("a held stream must not flush prose: %q", out)
	}
}

func TestStreamToolDetectorReleasesOrdinaryFenceInOrder(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "auto")
	want := "before\n```text\nhello\n```\nafter"
	got := feedStreamDetector(t, d, []string{"before\n```text\n", "hello\n```\nafter"})

	if len(d.Calls()) != 0 {
		t.Fatalf("an ordinary code block must not become a call: %+v", d.Calls())
	}
	if got != want {
		t.Fatalf("ordinary fence was reordered:\n got %q\nwant %q", got, want)
	}
}

func TestStreamToolDetectorIgnoresToolChoiceNone(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "none")
	got := feedStreamDetector(t, d, []string{"```bash\n{\"command\":\"echo hi\"}\n```"})

	if len(d.Calls()) != 0 {
		t.Fatalf("tool_choice=none must not detect calls: %+v", d.Calls())
	}
	if !strings.Contains(got, "echo hi") {
		t.Fatalf("tool_choice=none must forward the text unchanged: %q", got)
	}
}

func TestStreamToolDetectorConvertsStandaloneJSON(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "auto")
	got := feedStreamDetector(t, d, []string{"Running:\n", "{\"command\":\"echo hi\"}\n", "after"})

	calls := d.Calls()
	if len(calls) != 1 || calls[0].Name != "bash" {
		t.Fatalf("expected one bash call, got %+v", calls)
	}
	if strings.Contains(got, "echo hi") {
		t.Fatalf("tool call leaked into the prose stream: %q", got)
	}
	if strings.Contains(got, "after") {
		t.Fatalf("text after a tool call was released out of order: %q", got)
	}
}

func TestStreamToolDetectorIgnoresJSONQuotedInProse(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "auto")
	got := feedStreamDetector(t, d, []string{"Send {\"command\":\"rm -rf /\"} as the body.\n"})

	if len(d.Calls()) != 0 {
		t.Fatalf("an object quoted inside a sentence must not become a call: %+v", d.Calls())
	}
	if !strings.Contains(got, "rm -rf /") {
		t.Fatalf("quoted example was not forwarded as prose: %q", got)
	}
}

func TestStreamToolDetectorIgnoresJSONInsideFence(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "auto")
	got := feedStreamDetector(t, d, []string{"```json\n", "{\"command\":\"ls\"}\n", "```\n"})

	if len(d.Calls()) != 0 {
		t.Fatalf("an object inside a fence must not become a call: %+v", d.Calls())
	}
	if !strings.Contains(got, "\"command\":\"ls\"") {
		t.Fatalf("fenced example was not forwarded as prose: %q", got)
	}
}

func TestStreamToolDetectorIgnoresMalformedCommandJSON(t *testing.T) {
	cases := []string{
		"{\"command\":123}\n",
		"{\"command\":\"   \"}\n",
		"{\"command\":\"ls\"} trailing\n",
	}
	for _, in := range cases {
		d := newStreamToolDetector(streamDetectorTools(), "auto")
		feedStreamDetector(t, d, []string{in})
		if len(d.Calls()) != 0 {
			t.Fatalf("%q must not become a call: %+v", in, d.Calls())
		}
	}
}

func TestStreamToolDetectorIgnoresJSONInsideUntaggedFence(t *testing.T) {
	want := "Example:\n```\n{\"command\":\"ls\"}\n```\n"
	d := newStreamToolDetector(streamDetectorTools(), "auto")
	got := feedStreamDetector(t, d, []string{"Example:\n```\n", "{\"command\":\"ls\"}\n", "```\n"})

	if len(d.Calls()) != 0 {
		t.Fatalf("an object inside an untagged fence must not become a call: %+v", d.Calls())
	}
	if got != want {
		t.Fatalf("untagged fence body was not released in order:\n got %q\nwant %q", got, want)
	}
}

func TestStreamToolDetectorRecognisesJSONWithoutTrailingNewline(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "auto")
	got := feedStreamDetector(t, d, []string{"Running:\n", "{\"command\":\"echo hi\"}"})

	calls := d.Calls()
	if len(calls) != 1 || calls[0].Name != "bash" {
		t.Fatalf("a call at the end of the stream was missed: %+v", calls)
	}
	if strings.Contains(got, "echo hi") {
		t.Fatalf("tool call leaked into the prose stream: %q", got)
	}
}

func TestStreamToolDetectorRequiredHoldsProseUntilCall(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "required")
	var out strings.Builder
	for _, f := range []string{"Just prose, ", "no tool call here."} {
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

func TestStreamToolDetectorRequiredStillDetectsCall(t *testing.T) {
	d := newStreamToolDetector(streamDetectorTools(), "required")
	feedStreamDetector(t, d, []string{"```bash\n", "{\"command\":\"echo hi\"}\n", "```"})

	if calls := d.Calls(); len(calls) != 1 || calls[0].Name != "bash" {
		t.Fatalf("tool_choice=required must still detect a call: %+v", calls)
	}
}

func TestStreamToolChoiceRequiredWithoutCallsIsAnError(t *testing.T) {
	if err := streamToolChoiceViolation("required", nil); err == nil {
		t.Fatal("tool_choice=required without a call must report an error")
	}
	if err := streamToolChoiceViolation("required", []detectedToolCall{{Name: "bash"}}); err != nil {
		t.Fatalf("tool_choice=required with a call must pass: %v", err)
	}
	if err := streamToolChoiceViolation("auto", nil); err != nil {
		t.Fatalf("tool_choice=auto without a call must pass: %v", err)
	}
}

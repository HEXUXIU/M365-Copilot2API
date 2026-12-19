package web

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

var fencedToolCall = regexp.MustCompile("(?s)```([A-Za-z0-9_-]+)\\s*\\n(.*?)\\n```")

// declaredShell returns the shell-ish tool name the client actually
// declared (bash/sh/shell/powershell/cmd), or "" if none. Forcing an
// undeclared bash call on clients that don't support it (issue #12) makes
// them error out and loop, so conversion only happens for declared tools.
func declaredShell(allowed map[string]bool) string {
	for _, n := range []string{"bash", "sh", "shell", "powershell", "cmd"} {
		if allowed[n] {
			return n
		}
	}
	return ""
}

func fencedToolCalls(text string, tools []map[string]any, choice any) []detectedToolCall {
	allowed := allowedToolNames(tools)
	shell := declaredShell(allowed)
	var out []detectedToolCall
	for _, m := range fencedToolCall.FindAllStringSubmatch(text, -1) {
		name := m[1]
		args := strings.TrimSpace(m[2])
		var v any
		_ = json.Unmarshal([]byte(args), &v)
		// Auto-convert bash/shell code blocks to tool calls, but only when
		// the client declared the tool.
		if name == "bash" || name == "sh" || name == "shell" || name == "powershell" || name == "cmd" {
			converted := name
			if !allowed[name] {
				if shell == "" {
					continue
				}
				converted = shell
			}
			if m, ok := v.(map[string]any); ok {
				if cmd, hasCmd := m["command"]; hasCmd && cmd != "" {
					cmdBytes, _ := json.Marshal(map[string]any{"command": cmd, "timeout": m["timeout"], "workdir": m["workdir"]})
					out = append(out, detectedToolCall{ID: callID(converted, string(cmdBytes), len(out)), Type: "function", Name: converted, Arguments: cmdBytes})
					continue
				}
			}
			if v == nil {
				cmdBytes, _ := json.Marshal(map[string]any{"command": args})
				out = append(out, detectedToolCall{ID: callID(converted, string(cmdBytes), len(out)), Type: "function", Name: converted, Arguments: cmdBytes})
				continue
			}
			continue
		}
		if !allowed[name] || !toolChoiceAllows(choice, name) {
			continue
		}
		if v == nil {
			continue
		}
		b, _ := json.Marshal(v)
		out = append(out, detectedToolCall{ID: callID(name, string(b), len(out)), Type: toolType(name, tools), Name: name, Arguments: b})
	}
	// Fallback for plain JSON tool calls that are not inside a fenced block.
	// The JSON must stand alone on its own lines and must not sit inside a code
	// fence: a model quoting an example payload in prose or in a ```json block
	// is describing the API, not asking for a command to run.
	if len(out) == 0 && shell != "" {
		marks := fenceMarkers(text)
		for _, span := range jsonObjectSpans(text) {
			if insideFenceAt(marks, span.start) {
				continue
			}
			if !standaloneJSON(text, span.start, span.end) {
				continue
			}
			var obj map[string]any
			if json.Unmarshal([]byte(text[span.start:span.end]), &obj) != nil {
				continue
			}
			cmd, ok := obj["command"].(string)
			if !ok || strings.TrimSpace(cmd) == "" {
				continue
			}
			cmdBytes, _ := json.Marshal(map[string]any{"command": cmd, "timeout": obj["timeout"], "workdir": obj["workdir"]})
			out = append(out, detectedToolCall{ID: callID(shell, string(cmdBytes), len(out)), Type: "function", Name: shell, Arguments: cmdBytes})
			break
		}
	}
	return out
}

// jsonSpan is a "{" together with the offset just past its matching "}".
type jsonSpan struct {
	start int
	end   int
}

// jsonObjectSpans pairs every "{" in text with its matching "}" in a single
// pass, honouring string literals and escapes. An opening brace that never
// closes is dropped without hiding the objects that follow it, and a span that
// sits inside another span is dropped so only outermost objects are reported.
func jsonObjectSpans(text string) []jsonSpan {
	var spans []jsonSpan
	var stack []int
	inString, escaped := false, false
	for j := 0; j < len(text); j++ {
		c := text[j]
		// An outermost object is scanned from a clean state, so an unbalanced
		// quote earlier in the prose cannot hide a real call.
		if c == '{' && len(stack) == 0 {
			inString, escaped = false, false
			stack = append(stack, j)
			continue
		}
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			stack = append(stack, j)
		case '}':
			if len(stack) == 0 {
				continue
			}
			start := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			spans = append(spans, jsonSpan{start: start, end: j + 1})
		}
	}
	sort.Slice(spans, func(a, b int) bool {
		if spans[a].start == spans[b].start {
			return spans[a].end > spans[b].end
		}
		return spans[a].start < spans[b].start
	})
	var outer []jsonSpan
	covered := 0
	for _, s := range spans {
		if s.start < covered {
			continue
		}
		outer = append(outer, s)
		covered = s.end
	}
	return outer
}

// jsonObjectEnd returns the index just past the object that starts at text[i],
// honouring string literals and escapes, or -1 when the braces never balance.
func jsonObjectEnd(text string, i int) int {
	depth := 0
	inString, escaped := false, false
	for j := i; j < len(text); j++ {
		c := text[j]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return j + 1
			}
		}
	}
	return -1
}

// standaloneJSON reports whether text[start:end] is the only thing on its
// lines, so an object quoted inside a sentence is rejected.
func standaloneJSON(text string, start, end int) bool {
	for j := start - 1; j >= 0 && text[j] != '\n'; j-- {
		if !isJSONSpace(text[j]) {
			return false
		}
	}
	for j := end; j < len(text) && text[j] != '\n'; j++ {
		if !isJSONSpace(text[j]) {
			return false
		}
	}
	return true
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r'
}

// fenceMarkers returns the offsets of every "```" marker in text.
func fenceMarkers(text string) []int {
	var marks []int
	for from := 0; ; {
		i := strings.Index(text[from:], "```")
		if i < 0 {
			break
		}
		marks = append(marks, from+i)
		from += i + len("```")
	}
	return marks
}

// insideFenceAt reports whether offset i falls inside a ``` block, closed or
// not, using markers that were collected once for the whole text.
func insideFenceAt(marks []int, i int) bool {
	return sort.SearchInts(marks, i-2)%2 == 1
}

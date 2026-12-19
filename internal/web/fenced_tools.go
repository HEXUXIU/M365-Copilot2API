package web

import (
	"encoding/json"
	"regexp"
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
		for i := 0; i < len(text); i++ {
			if text[i] != '{' || insideFence(text, i) {
				continue
			}
			end := jsonObjectEnd(text, i)
			if end < 0 {
				break
			}
			start := i
			i = end - 1
			if !standaloneJSON(text, start, end) {
				continue
			}
			var obj map[string]any
			if json.Unmarshal([]byte(text[start:end]), &obj) != nil {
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

// insideFence reports whether offset i falls inside a ``` block, closed or not.
func insideFence(text string, i int) bool {
	return strings.Count(text[:i], "```")%2 == 1
}

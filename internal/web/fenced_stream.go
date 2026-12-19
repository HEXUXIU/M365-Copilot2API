package web

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

// streamToolFenceGuard keeps a couple of trailing bytes so a "```" marker that
// is split across two upstream fragments is still recognised as one marker.
const streamToolFenceGuard = 2

// streamToolDetector scans assistant text while it is still streaming and
// decides, fragment by fragment, how much may be forwarded to the client.
//
// It exists because a streaming turn must not block on a synchronous tool
// router round: the answer turn itself carries the tool call, so the call has
// to be recognised from the text that arrives. Re-parsing the whole buffer for
// every delta is quadratic on long answers, so every fence and every candidate
// JSON line is parsed exactly once, when it is complete.
//
// Ordering rule: text is only released up to the first position that is still
// undecided. Once a fence is recognised as a tool call the detector stops
// releasing anything at all, because the turn ends in tool_calls and prose
// that followed the call must never reach the client first.
type streamToolDetector struct {
	tools   []map[string]any
	choice  any
	allowed map[string]bool
	shell   string
	enabled bool
	// required mirrors tool_choice=required: nothing may be forwarded before a
	// tool call is confirmed, so a turn that produces none can still be
	// reported as an error before the first byte.
	required  bool
	finalized bool

	pending string
	pos     int

	inFence   bool
	fenceOpen int
	fenceBody int
	fenceHold bool

	holdAll bool

	// lineDirty records whether non-whitespace has already been released on the
	// current line, so a "{" that starts the buffer can still be judged.
	lineDirty bool

	fenceCalls []detectedToolCall
	jsonCalls  []detectedToolCall
	raw        []string
}

func newStreamToolDetector(tools []map[string]any, choice any) *streamToolDetector {
	d := &streamToolDetector{tools: tools, choice: choice}
	if len(tools) == 0 || normalizedToolChoiceMode(choice) == "none" {
		return d
	}
	d.enabled = true
	d.required = normalizedToolChoiceMode(choice) == "required"
	d.allowed = allowedToolNames(tools)
	d.shell = declaredShell(d.allowed)
	return d
}

// Push feeds one upstream text fragment and returns the text that is safe to
// forward right now.
func (d *streamToolDetector) Push(fragment string) string {
	if !d.enabled {
		return fragment
	}
	d.pending += fragment
	if d.holdAll {
		return ""
	}
	return d.release(d.scan())
}

// Flush returns whatever is still buffered once the upstream turn is over. An
// unclosed fence is ordinary prose and is released here.
func (d *streamToolDetector) Flush() string {
	if !d.enabled || d.holdAll {
		d.pending = ""
		return ""
	}
	d.finalizePending()
	if d.holdAll || d.required {
		d.pending = ""
		d.pos = 0
		d.inFence = false
		d.fenceHold = false
		d.fenceOpen = 0
		d.fenceBody = 0
		return ""
	}
	out := d.pending
	d.pending = ""
	d.pos = 0
	d.inFence = false
	d.fenceHold = false
	d.fenceOpen = 0
	d.fenceBody = 0
	return out
}

// finalizePending makes a last decision about a bare-JSON candidate that the
// stream never terminated with a newline, so a call at the very end of the turn
// is recognised instead of being released as prose.
func (d *streamToolDetector) finalizePending() {
	if d.finalized || !d.enabled || d.holdAll || d.inFence || d.shell == "" {
		return
	}
	d.finalized = true
	from := d.clamp(d.pos)
	region := d.pending[from:]
	if i := strings.Index(region, "```"); i >= 0 {
		region = region[:i]
	}
	for i := 0; i < len(region); i++ {
		if region[i] != '{' {
			continue
		}
		at := from + i
		line := d.pending[at:]
		if nl := strings.IndexByte(line, '\n'); nl >= 0 {
			line = line[:nl]
		}
		if call, ok := d.jsonCandidate(line, at); ok {
			d.jsonCalls = append(d.jsonCalls, call)
			d.raw = append(d.raw, line)
			d.holdAll = true
			return
		}
	}
}

// Calls returns the tool calls recognised so far. Fenced calls win over the
// bare-JSON fallback, mirroring fencedToolCalls.
func (d *streamToolDetector) Calls() []detectedToolCall {
	d.finalizePending()
	if len(d.fenceCalls) > 0 {
		return d.fenceCalls
	}
	return d.jsonCalls
}

// Raw returns the raw fragments that produced a call, for logging.
func (d *streamToolDetector) Raw() string {
	return strings.Join(d.raw, "\n")
}

func (d *streamToolDetector) scan() int {
	for {
		if d.inFence && d.fenceHold {
			body := d.clamp(d.fenceBody)
			idx := strings.Index(d.pending[body:], "\n```")
			if idx < 0 {
				return d.clamp(d.fenceOpen)
			}
			closeEnd := body + idx + len("\n```")
			fence := d.pending[d.clamp(d.fenceOpen):closeEnd]
			if calls := fencedToolCalls(fence, d.tools, d.choice); len(calls) > 0 {
				d.fenceCalls = append(d.fenceCalls, calls...)
				d.raw = append(d.raw, fence)
				d.holdAll = true
				return d.clamp(d.fenceOpen)
			}
			d.pos = closeEnd
			d.inFence = false
			d.fenceHold = false
			continue
		}

		from := d.clamp(d.pos)
		if d.inFence && d.fenceBody > from {
			from = d.clamp(d.fenceBody)
		}
		rest := d.pending[from:]

		closeIdx, openIdx, jsonIdx := -1, -1, -1
		if d.inFence {
			if i := strings.Index(rest, "\n```"); i >= 0 {
				closeIdx = from + i
			}
		} else if i := strings.Index(rest, "```"); i >= 0 {
			openIdx = from + i
		}
		if !d.inFence && d.shell != "" {
			if i := strings.IndexByte(rest, '{'); i >= 0 {
				jsonIdx = from + i
			}
		}

		kind, at := nextStreamToolEvent(closeIdx, openIdx, jsonIdx)
		switch kind {
		case streamToolEventNone:
			return d.tailHold(from)
		case streamToolEventFenceClose:
			d.pos = at + len("\n```")
			d.inFence = false
			d.fenceHold = false
		case streamToolEventJSON:
			nl := strings.IndexByte(d.pending[at:], '\n')
			if nl < 0 {
				return at
			}
			line := d.pending[at : at+nl]
			if call, ok := d.jsonCandidate(line, at); ok {
				d.jsonCalls = append(d.jsonCalls, call)
				d.raw = append(d.raw, line)
				d.holdAll = true
				return at
			}
			d.pos = at + 1
		case streamToolEventFenceOpen:
			tag, body, decision := d.openFence(at)
			switch decision {
			case streamFenceWait:
				return at
			case streamFenceSkip:
				d.pos = at + len("```")
			default:
				d.inFence = true
				d.fenceOpen = at
				d.fenceBody = body
				d.fenceHold = d.tagIsCandidate(tag)
			}
		}
	}
}

const (
	streamToolEventNone = iota
	streamToolEventFenceClose
	streamToolEventJSON
	streamToolEventFenceOpen
)

const (
	streamFenceSkip = iota
	streamFenceWait
	streamFenceOpen
)

func nextStreamToolEvent(closeIdx, openIdx, jsonIdx int) (int, int) {
	kind, at := streamToolEventNone, -1
	if closeIdx >= 0 {
		kind, at = streamToolEventFenceClose, closeIdx
	}
	if openIdx >= 0 && (at < 0 || openIdx < at) {
		kind, at = streamToolEventFenceOpen, openIdx
	}
	if jsonIdx >= 0 && (at < 0 || jsonIdx < at) {
		kind, at = streamToolEventJSON, jsonIdx
	}
	return kind, at
}

// openFence validates a "```" marker against the shape fencedToolCalls
// requires (tag immediately after the marker, then whitespace ending in a
// newline) and reports where the fence body starts.
func (d *streamToolDetector) openFence(at int) (tag string, body int, decision int) {
	tagStart := at + len("```")
	tagEnd := tagStart
	for tagEnd < len(d.pending) && isStreamFenceTagByte(d.pending[tagEnd]) {
		tagEnd++
	}
	if tagEnd == tagStart {
		if tagEnd == len(d.pending) {
			return "", 0, streamFenceWait
		}
		if d.pending[tagEnd] == '\n' {
			// An untagged fence still hides bare JSON from the fallback scan,
			// exactly like insideFence does on the non-streaming path.
			return "", tagEnd + 1, streamFenceOpen
		}
		return "", 0, streamFenceSkip
	}
	if tagEnd == len(d.pending) {
		return "", 0, streamFenceWait
	}
	ws := tagEnd
	for ws < len(d.pending) && isStreamFenceSpace(d.pending[ws]) {
		ws++
	}
	if ws == len(d.pending) {
		return "", 0, streamFenceWait
	}
	nl := strings.LastIndexByte(d.pending[tagEnd:ws], '\n')
	if nl < 0 {
		return "", 0, streamFenceSkip
	}
	return d.pending[tagStart:tagEnd], tagEnd + nl + 1, streamFenceOpen
}

// tagIsCandidate reports whether a fence with this tag could still turn out to
// be a tool call. Only those fences are held back; every other code block is
// forwarded as ordinary prose.
func (d *streamToolDetector) tagIsCandidate(tag string) bool {
	if tag == "" {
		return false
	}
	if isStreamShellTag(tag) {
		return d.allowed[tag] || d.shell != ""
	}
	return d.allowed[tag] && toolChoiceAllows(d.choice, tag)
}

// jsonCandidate mirrors the tightened bare-JSON fallback of fencedToolCalls:
// the object must balance inside this one line, stand alone on it, and carry a
// non-empty string "command". An object quoted inside a sentence or a fence is
// the model describing a payload, not asking for a command to run.
func (d *streamToolDetector) jsonCandidate(line string, at int) (detectedToolCall, bool) {
	if !d.jsonLineCleanBefore(at) {
		return detectedToolCall{}, false
	}
	end := jsonObjectEnd(line, 0)
	if end < 0 {
		return detectedToolCall{}, false
	}
	for j := end; j < len(line); j++ {
		if !isJSONSpace(line[j]) {
			return detectedToolCall{}, false
		}
	}
	var obj map[string]any
	if json.Unmarshal([]byte(line[:end]), &obj) != nil {
		return detectedToolCall{}, false
	}
	cmd, ok := obj["command"].(string)
	if !ok || strings.TrimSpace(cmd) == "" {
		return detectedToolCall{}, false
	}
	args, _ := json.Marshal(map[string]any{"command": cmd, "timeout": obj["timeout"], "workdir": obj["workdir"]})
	return detectedToolCall{ID: callID(d.shell, string(args), 0), Type: "function", Name: d.shell, Arguments: args}, true
}

// jsonLineCleanBefore reports whether only whitespace precedes pending[at] on
// its line. Bytes already released from the buffer are covered by lineDirty.
func (d *streamToolDetector) jsonLineCleanBefore(at int) bool {
	for j := at - 1; j >= 0; j-- {
		if d.pending[j] == '\n' {
			return true
		}
		if !isJSONSpace(d.pending[j]) {
			return false
		}
	}
	return !d.lineDirty
}

func (d *streamToolDetector) tailHold(from int) int {
	hold := len(d.pending) - streamToolFenceGuard
	if hold < from {
		hold = from
	}
	if hold < 0 {
		hold = 0
	}
	return hold
}

func (d *streamToolDetector) release(hold int) string {
	if d.required && len(d.fenceCalls) == 0 && len(d.jsonCalls) == 0 {
		return ""
	}
	if hold > len(d.pending) {
		hold = len(d.pending)
	}
	for hold > 0 && hold < len(d.pending) && !utf8.RuneStart(d.pending[hold]) {
		hold--
	}
	if hold <= 0 {
		return ""
	}
	out := d.pending[:hold]
	d.pending = d.pending[hold:]
	for i := 0; i < len(out); i++ {
		if out[i] == '\n' {
			d.lineDirty = false
			continue
		}
		if !isJSONSpace(out[i]) {
			d.lineDirty = true
		}
	}
	d.pos = shiftStreamToolIndex(d.pos, hold)
	d.fenceOpen = shiftStreamToolIndex(d.fenceOpen, hold)
	d.fenceBody = shiftStreamToolIndex(d.fenceBody, hold)
	return out
}

func (d *streamToolDetector) clamp(i int) int {
	if i < 0 {
		return 0
	}
	if i > len(d.pending) {
		return len(d.pending)
	}
	return i
}

func shiftStreamToolIndex(i, by int) int {
	i -= by
	if i < 0 {
		return 0
	}
	return i
}

func isStreamFenceTagByte(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9', b == '_', b == '-':
		return true
	}
	return false
}

func isStreamFenceSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\f', '\r':
		return true
	}
	return false
}

func isStreamShellTag(tag string) bool {
	switch tag {
	case "bash", "sh", "shell", "powershell", "cmd":
		return true
	}
	return false
}

// streamToolChoiceViolation reports the tool_choice contract breach that must
// never be answered with prose: an explicit "required" turn that produced no
// call at all.
func streamToolChoiceViolation(choice any, calls []detectedToolCall) error {
	if normalizedToolChoiceMode(choice) == "required" && len(calls) == 0 {
		return errors.New("model did not produce a tool call for tool_choice=required")
	}
	return nil
}

package web

import (
	"encoding/json"
	"fmt"
	"strings"
)

// modelToolStreamPrompt is the router-mode prompt for a streaming answer turn.
// The answer turn doubles as the routing round, so unlike modelToolRouterPrompt
// it must not forbid answering: the model answers normally when no tool is
// needed and emits the router call format when one is.
func modelToolStreamPrompt(prompt string, tools []map[string]any, choice any) string {
	defs, _ := json.Marshal(tools)
	mode := normalizedToolChoiceMode(choice)
	return fmt.Sprintf(`You may call tools while answering the user request below.

Available tools: %s

MODE: %s

User request and evidence:
%s

Rules (these override the request above):
- If a tool is needed, your reply must start with exactly: CALL_TOOL: tool_name({"arg1":"value1"})
- If no tool is needed, answer the request normally in prose and do not emit CALL_TOOL or any tool JSON
- Never use or describe the upstream code interpreter or sandbox; select only from the available tools above
- Only use tools from the available list above
- Validate all arguments against the tool's schema
- Do not invent tools that are not in the list
- When you emit a tool call, emit nothing else: no preamble, no plan, no trailing prose`, defs, mode, prompt)
}

var routerStreamMarkers = []string{"call_tool:", "no_tool_needed"}

const routerStreamJSONKey = `"calls"`

// streamToolScanner is the contract the streaming answer turn needs from a
// tool detector, so router and native detection can be swapped freely.
type streamToolScanner interface {
	Push(fragment string) string
	Flush() string
	Calls() []detectedToolCall
	Raw() string
}

// routerStreamToolDetector recognises the router output formats
// (CALL_TOOL: name({...}) and {"calls":[...]}) inside a streaming answer turn.
//
// Every byte is examined for a candidate start at most once and the held
// region is parsed exactly once, when the turn ends, so a long answer stays
// linear. Text is released only up to the first position that could still turn
// out to be the start of a tool call; from there on everything is held, because
// the turn may end in tool_calls and nothing that followed the call may reach
// the client first.
type routerStreamToolDetector struct {
	tools   []map[string]any
	choice  any
	enabled bool
	// required mirrors tool_choice=required: nothing may be forwarded before a
	// tool call is confirmed.
	required bool

	pending string
	base    int
	scanAbs int
	holdAbs int

	decided   bool
	finalized bool
	holdAll   bool
	calls     []detectedToolCall
	raw       string
	region    string
}

func newRouterStreamToolDetector(tools []map[string]any, choice any) *routerStreamToolDetector {
	d := &routerStreamToolDetector{tools: tools, choice: choice, holdAbs: -1}
	if len(tools) == 0 || normalizedToolChoiceMode(choice) == "none" {
		return d
	}
	d.enabled = true
	d.required = normalizedToolChoiceMode(choice) == "required"
	return d
}

func (d *routerStreamToolDetector) Push(fragment string) string {
	if !d.enabled {
		return fragment
	}
	d.pending += fragment
	if d.decided {
		return ""
	}
	var out strings.Builder
	for {
		if d.holdAbs < 0 {
			at := d.candidate()
			if at < 0 {
				out.WriteString(d.pending)
				d.base += len(d.pending)
				d.pending = ""
				d.scanAbs = d.base
				break
			}
			out.WriteString(d.pending[:at])
			d.pending = d.pending[at:]
			d.base += at
			d.holdAbs = d.base
		}
		switch routerRegionState(d.pending) {
		case routerRegionYes:
			d.decided = true
			return d.emit(out.String())
		case routerRegionMaybe:
			return d.emit(out.String())
		}
		// The held start turned out to be ordinary text after all.
		out.WriteString(d.pending[:1])
		d.pending = d.pending[1:]
		d.base++
		d.holdAbs = -1
		d.scanAbs = d.base
	}
	return d.emit(out.String())
}

// emit drops everything the detector would forward while tool_choice=required
// is still unconfirmed.
func (d *routerStreamToolDetector) emit(text string) string {
	if d.required {
		return ""
	}
	return text
}

// candidate returns the offset in pending of the earliest position that is or
// could still become the start of a router tool call, or -1 when the scanned
// text is definitely plain prose.
func (d *routerStreamToolDetector) candidate() int {
	from := d.scanAbs - d.base
	if from < 0 {
		from = 0
	}
	if from > len(d.pending) {
		from = len(d.pending)
	}
	rest := d.pending[from:]
	lower := strings.ToLower(rest)

	best := -1
	for _, marker := range routerStreamMarkers {
		if i := strings.Index(lower, marker); i >= 0 && (best < 0 || i < best) {
			best = i
		}
		// A marker split across two fragments must be held from its first byte.
		for k := len(marker) - 1; k >= 1; k-- {
			if k > len(lower) {
				continue
			}
			if strings.HasSuffix(lower, marker[:k]) {
				if at := len(lower) - k; best < 0 || at < best {
					best = at
				}
				break
			}
		}
	}

	limit := len(rest)
	if best >= 0 {
		limit = best
	}
	for i := 0; i < limit; i++ {
		if rest[i] == '{' && jsonCallsCandidate(rest[i:]) != routerJSONCandidateNo {
			return from + i
		}
	}
	if best >= 0 {
		return from + best
	}
	return -1
}

const (
	routerRegionNo = iota
	routerRegionMaybe
	routerRegionYes
)

// routerRegionState decides whether a held region still starts a router tool
// call. Maybe means the text seen so far is too short to tell.
func routerRegionState(region string) int {
	if region == "" {
		return routerRegionMaybe
	}
	lower := strings.ToLower(region)
	for _, marker := range routerStreamMarkers {
		if strings.HasPrefix(lower, marker) {
			return routerRegionYes
		}
		if len(lower) < len(marker) && strings.HasPrefix(marker, lower) {
			return routerRegionMaybe
		}
	}
	if region[0] == '{' {
		switch jsonCallsCandidate(region) {
		case routerJSONCandidateYes:
			return routerRegionYes
		case routerJSONCandidateMaybe:
			return routerRegionMaybe
		}
	}
	return routerRegionNo
}

const (
	routerJSONCandidateNo = iota
	routerJSONCandidateYes
	routerJSONCandidateMaybe
)

// jsonCallsCandidate reports whether a JSON object starting at rest[0] carries
// a "calls" key. Maybe means the fragment is still too short to tell.
func jsonCallsCandidate(rest string) int {
	i := 1
	for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == '\n' || rest[i] == '\r') {
		i++
	}
	if i >= len(rest) {
		return routerJSONCandidateMaybe
	}
	tail := rest[i:]
	if strings.HasPrefix(tail, routerStreamJSONKey) {
		return routerJSONCandidateYes
	}
	if strings.HasPrefix(routerStreamJSONKey, tail) {
		return routerJSONCandidateMaybe
	}
	return routerJSONCandidateNo
}

// Calls finalises the held region with the same parser the non-streaming
// router path uses, so both paths accept and reject identical output.
func (d *routerStreamToolDetector) Calls() []detectedToolCall {
	if d.finalized || !d.enabled {
		return d.calls
	}
	d.finalized = true
	if d.holdAbs < 0 {
		return nil
	}
	region := d.pending[d.holdAbs-d.base:]
	d.region = region
	d.raw = region
	d.calls, _ = parseModelToolDecision(region, d.tools, d.choice)
	if len(d.calls) > 0 {
		d.holdAll = true
	}
	return d.calls
}

// ParseFailed reports that the model did express a tool-call intent with the
// CALL_TOOL marker but the held region could not be turned into a valid call,
// so the turn must fail loudly instead of ending as an empty answer.
func (d *routerStreamToolDetector) ParseFailed() bool {
	if !d.enabled || len(d.calls) > 0 {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(d.region)), "call_tool:")
}

func (d *routerStreamToolDetector) Raw() string {
	return d.raw
}

// Flush releases what is still held once the upstream turn is over and no
// tool call was recognised.
func (d *routerStreamToolDetector) Flush() string {
	if !d.enabled {
		return ""
	}
	d.Calls()
	if d.holdAll || d.required {
		d.pending = ""
		return ""
	}
	out := d.pending
	d.pending = ""
	if d.holdAbs >= 0 {
		out = routerSuppressedText(out)
	}
	return out
}

// routerSuppressedText drops router control output that is not an answer: the
// NO_TOOL_NEEDED marker and a CALL_TOOL line whose arguments failed validation.
func routerSuppressedText(region string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(region)), "call_tool:") {
		return ""
	}
	for _, marker := range []string{"NO_TOOL_NEEDED", "no_tool_needed"} {
		region = strings.ReplaceAll(region, marker, "")
	}
	return region
}

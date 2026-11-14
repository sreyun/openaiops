package main

import "strings"

// toolJSONStreamFilter withholds text-form tool-call JSON from a streamed reply.
//
// OpenAI-compatible models are sent native tools, yet some still answer with a
// {"tool_calls":[...]} block in plain content (often fenced as ```json), which
// the engine then parses and executes. In stream mode every content delta used
// to go straight to the browser, so the raw call — commands, SQL, approval_id —
// showed up in the chat before the server even parsed it.
//
// The filter passes ordinary text through as it arrives. When it sees "{" or
// "`" it looks ahead (ignoring whitespace) for the start of a tool-call block:
// a possible prefix is held until the next delta decides it; a confirmed block
// is withheld, together with everything after it, until the turn completes;
// anything else is released immediately. At the end of the turn the caller
// either discards the held text (the block was executed as tool calls) or
// releases it via flush.
type toolJSONStreamFilter struct {
	held    strings.Builder
	holding bool // a confirmed tool-call block was seen; withhold the rest of the turn
}

// toolJSONStreamPatterns are whitespace-free, lower-cased openings of the
// text-form tool-call blocks parseToolCalls understands.
var toolJSONStreamPatterns = []string{
	`{"tool_calls"`,
	"```json{\"tool_calls\"",
	"```{\"tool_calls\"",
}

// toolJSONStreamLookahead bounds how many non-space bytes are inspected per
// candidate; it is at least the longest pattern.
const toolJSONStreamLookahead = 24

// push accepts one content delta and returns the part that may be shown now.
func (f *toolJSONStreamFilter) push(delta string) string {
	if f.holding {
		f.held.WriteString(delta)
		return ""
	}
	s := f.held.String() + delta
	f.held.Reset()
	var out strings.Builder
	for len(s) > 0 {
		i := strings.IndexAny(s, "{`")
		if i < 0 {
			out.WriteString(s)
			break
		}
		out.WriteString(s[:i])
		s = s[i:]
		switch matchToolJSONPrefix(s) {
		case toolJSONFull:
			f.holding = true
			f.held.WriteString(s)
			return out.String()
		case toolJSONPartial:
			f.held.WriteString(s) // undecided: wait for the next delta
			return out.String()
		default:
			out.WriteByte(s[0])
			s = s[1:]
		}
	}
	return out.String()
}

// sawToolJSON reports whether a confirmed tool-call block is being withheld.
func (f *toolJSONStreamFilter) sawToolJSON() bool { return f.holding }

// flush returns and clears whatever is still withheld.
func (f *toolJSONStreamFilter) flush() string {
	s := f.held.String()
	f.held.Reset()
	f.holding = false
	return s
}

type toolJSONMatch int

const (
	toolJSONNone toolJSONMatch = iota
	toolJSONPartial
	toolJSONFull
)

// matchToolJSONPrefix classifies s (which starts with "{" or "`") against the
// tool-call openings, ignoring whitespace and case.
func matchToolJSONPrefix(s string) toolJSONMatch {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < toolJSONStreamLookahead; i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	compact := b.String()
	partial := false
	for _, p := range toolJSONStreamPatterns {
		if strings.HasPrefix(compact, p) {
			return toolJSONFull
		}
		if strings.HasPrefix(p, compact) {
			partial = true
		}
	}
	if partial {
		return toolJSONPartial
	}
	return toolJSONNone
}

package tui

import (
	"encoding/json"
	"strings"

	"github.com/dusto/tend/api"
)

// ChatView renders a session's event stream as scrolling terminal text. It is
// pure: Event and Notice return the text to append, tracking only whether the
// cursor sits mid-line (assistant text streams in chunks) so block output starts
// on a fresh line.
type ChatView struct {
	st      Style
	midLine bool
	tools   map[string]string // tool_call_id -> name
	// sent counts prompts this shell sent whose user_prompt echo has not been
	// seen yet; the terminal already shows what the user typed.
	sent int
}

// NewChatView returns a view that styles output with st.
func NewChatView(st Style) *ChatView {
	return &ChatView{st: st, tools: map[string]string{}}
}

// Sent records that this shell submitted a prompt, so its echo is not repeated.
func (v *ChatView) Sent() { v.sent++ }

// Notice renders a shell-level message (not a daemon event).
func (v *ChatView) Notice(text string) string {
	return v.block(v.st.Dim("· " + cleanLine(text)))
}

// Event renders one session event, or "" for events the chat does not show.
func (v *ChatView) Event(ev api.Event) string {
	switch ev.Type {
	case "agent_message_chunk":
		var p api.AgentMessageChunk
		if json.Unmarshal(ev.Payload, &p) != nil || p.Text == "" {
			return ""
		}
		return v.stream(SanitizeTerminal(p.Text), false)
	case "agent_thought_chunk":
		var p api.AgentThoughtChunk
		if json.Unmarshal(ev.Payload, &p) != nil || p.Text == "" {
			return ""
		}
		return v.stream(SanitizeTerminal(p.Text), true)
	case "tool_call":
		var p api.ToolCall
		if json.Unmarshal(ev.Payload, &p) != nil {
			return ""
		}
		v.tools[p.ToolCallID] = cleanLine(p.Name)
		return v.block(v.st.Yellow("▸ " + cleanLine(p.Name) + inputSuffix(p.RawInput)))
	case "tool_call_update":
		var p api.ToolCallUpdate
		if json.Unmarshal(ev.Payload, &p) != nil {
			return ""
		}
		if p.Name != "" {
			v.tools[p.ToolCallID] = cleanLine(p.Name)
		}
		switch p.Status {
		case "completed":
			return v.block(v.st.Dim("  ✓ " + v.tools[p.ToolCallID]))
		case "failed":
			return v.block(v.st.Red("  ✗ " + v.tools[p.ToolCallID]))
		}
		return ""
	case "artifact_written":
		var p api.ArtifactWritten
		if json.Unmarshal(ev.Payload, &p) != nil {
			return ""
		}
		return v.block(v.st.Green("✎ wrote " + cleanLine(p.URI)))
	case "agent_error":
		var p api.AgentError
		if json.Unmarshal(ev.Payload, &p) != nil {
			return ""
		}
		return v.block(v.st.Red("error: " + cleanLine(p.Message)))
	case "user_prompt":
		if v.sent > 0 {
			v.sent--
			return ""
		}
		var p api.UserPrompt
		if json.Unmarshal(ev.Payload, &p) != nil || p.Text == "" {
			return ""
		}
		return v.block(v.st.Bold("> " + cleanLine(p.Text)))
	case "turn_end":
		return v.block(v.st.Dim("── turn complete ──"))
	}
	return ""
}

// stream appends a text chunk, continuing the current line.
func (v *ChatView) stream(text string, dim bool) string {
	v.midLine = !strings.HasSuffix(text, "\n")
	if dim {
		return v.st.Dim(text)
	}
	return text
}

// block renders a whole line, first closing any partial line.
func (v *ChatView) block(line string) string {
	prefix := ""
	if v.midLine {
		prefix = "\n"
		v.midLine = false
	}
	return prefix + line + "\n"
}

// inputSuffix renders a tool's raw input compactly after its name.
func inputSuffix(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	return " " + fit(cleanLine(strings.Join(strings.Fields(string(raw)), " ")), 100)
}

// ChatCommand is a parsed chat input line.
type ChatCommand struct {
	// Name is the slash command without the slash ("quit", "attach", ...), or ""
	// for a plain prompt.
	Name string
	// Arg is the command argument, or the prompt text for a plain prompt.
	Arg string
}

// ParseChatLine classifies a line of input. A leading "//" escapes a literal
// prompt that starts with a slash.
func ParseChatLine(line string) ChatCommand {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "//") {
		return ChatCommand{Arg: line[1:]}
	}
	if !strings.HasPrefix(line, "/") {
		return ChatCommand{Arg: line}
	}
	name, arg, _ := strings.Cut(line[1:], " ")
	return ChatCommand{Name: strings.ToLower(name), Arg: strings.TrimSpace(arg)}
}

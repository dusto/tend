package tui

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Style decorates rendered text. The zero value is plain (no ANSI escapes), which
// is what --once output and non-terminal writers use.
type Style struct{ Color bool }

func (s Style) wrap(code, text string) string {
	if !s.Color || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

// Bold renders t in bold when color is on.
func (s Style) Bold(t string) string { return s.wrap("1", t) }

// Dim renders t dimmed when color is on.
func (s Style) Dim(t string) string { return s.wrap("2", t) }

// Red renders t red when color is on.
func (s Style) Red(t string) string { return s.wrap("31", t) }

// Green renders t green when color is on.
func (s Style) Green(t string) string { return s.wrap("32", t) }

// Yellow renders t yellow when color is on.
func (s Style) Yellow(t string) string { return s.wrap("33", t) }

// Reverse renders t in reverse video when color is on.
func (s Style) Reverse(t string) string { return s.wrap("7", t) }

// fit truncates s to at most w runes, ending with an ellipsis when cut. w <= 0
// means unbounded. Callers fit before styling so escapes are never split.
func fit(s string, w int) string {
	if w <= 0 || utf8.RuneCountInString(s) <= w {
		return s
	}
	if w == 1 {
		return "…"
	}
	r := []rune(s)
	return string(r[:w-1]) + "…"
}

// firstLine returns s up to its first newline.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimRight(line, "\r")
}

// shortID abbreviates a long identifier for dense listings.
func shortID(id string) string {
	if utf8.RuneCountInString(id) <= 10 {
		return id
	}
	return string([]rune(id)[:10])
}

// ago renders the age of t relative to now ("5s", "3m", "2h").
func ago(now, t time.Time) string { return humanDur(now.Sub(t)) }

// humanDur renders d at its coarsest useful unit ("5s", "3m", "2h").
func humanDur(d time.Duration) string {
	d = max(d, 0)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}

// stripANSI removes SGR escape sequences (the only ones Style emits).
func stripANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && s[j] != 'm' {
				j++
			}
			i = j
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// visibleLen is the rune count of s ignoring escape sequences.
func visibleLen(s string) int { return utf8.RuneCountInString(stripANSI(s)) }

func plainParts(parts []string) []string {
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = stripANSI(p)
	}
	return out
}

// SanitizeTerminal makes daemon-supplied text safe to print on a terminal. ESC,
// every other C0/C1 control character, DEL and bidi-override characters are
// replaced by a visible escape (\x1b, \r, \u0085, …) so a command, diff, prompt
// or title can never inject cursor movement, OSC/CSI sequences or spoofed text.
// Only printable text, '\n' and '\t' pass through unchanged; invalid UTF-8
// becomes U+FFFD. Sanitize before layout and styling: Style adds its own SGR
// escapes afterwards.
func SanitizeTerminal(s string) string {
	clean := true
	for _, r := range s {
		if needsEscape(r) {
			clean = false
			break
		}
	}
	if clean && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if !needsEscape(r) {
			b.WriteRune(r)
			continue
		}
		switch {
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}

func needsEscape(r rune) bool {
	switch {
	case r == '\n' || r == '\t':
		return false
	case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
		return true
	case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069, r == 0x2028, r == 0x2029:
		return true
	}
	return false
}

// cleanLine sanitizes a field that must stay on one line: newlines and tabs are
// shown as visible escapes rather than breaking the layout.
func cleanLine(s string) string {
	s = SanitizeTerminal(s)
	if !strings.ContainsAny(s, "\n\t") {
		return s
	}
	return strings.NewReplacer("\n", `\n`, "\t", `\t`).Replace(s)
}

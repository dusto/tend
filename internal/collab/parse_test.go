package collab

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// The section hash must match editor.patch_buffer / Neovim byte for byte: the
// lines joined by "\n" with no trailing newline.
func TestSectionHashCanonical(t *testing.T) {
	if got, want := SectionHash([]string{"one", "two"}), sha("one\ntwo"); got != want {
		t.Errorf("SectionHash = %s, want %s", got, want)
	}
	if got, want := TextSectionHash("one\ntwo\n"), sha("one\ntwo"); got != want {
		t.Errorf("TextSectionHash with trailing newline = %s, want %s", got, want)
	}
	if got, want := SectionHash(nil), sha(""); got != want {
		t.Errorf("empty SectionHash = %s, want %s", got, want)
	}
}

func TestPromptHashNormalizesWhitespace(t *testing.T) {
	if PromptHash("  compare   the\n approaches ") != PromptHash("compare the approaches") {
		t.Error("prompt hash is sensitive to whitespace layout")
	}
	if PromptHash(" \n ") != "" {
		t.Error("blank prompt should have an empty hash")
	}
}

func TestSplitLines(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"a", []string{"a"}},
		{"a\n", []string{"a"}},
		{"a\n\n", []string{"a", ""}},
		{"a\r\nb\r\n", []string{"a", "b"}},
	}
	for _, tc := range tests {
		got := SplitLines(tc.in)
		if strings.Join(got, "|") != strings.Join(tc.want, "|") || len(got) != len(tc.want) {
			t.Errorf("SplitLines(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseHeadings(t *testing.T) {
	doc := strings.Join([]string{
		"preamble",         // 0
		"# Title",          // 1
		"intro",            // 2
		"## Design",        // 3
		"body a",           // 4
		"body b",           // 5
		"## Design",        // 6 duplicate heading -> unique id
		"```",              // 7
		"# not a heading",  // 8 inside a code fence
		"```",              // 9
		"### C# Notes ###", // 10 closing hashes stripped, inner # kept
		"#hashtag is text", // 11
	}, "\n") + "\n"
	got := Parse(doc)
	want := []struct {
		id, heading string
		level       int
		start, end  int
	}{
		{"sec-title", "Title", 1, 2, 3},
		{"sec-design", "Design", 2, 4, 6},
		{"sec-design-2", "Design", 2, 7, 10},
		{"sec-c-notes", "C# Notes", 3, 11, 12},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d anchors %+v, want %d", len(got), got, len(want))
	}
	lines := SplitLines(doc)
	for i, w := range want {
		a := got[i]
		if a.ID != w.id || a.Heading != w.heading || a.Level != w.level || a.StartLine != w.start || a.EndLine != w.end {
			t.Errorf("anchor %d = {%s %q %d [%d,%d)}, want {%s %q %d [%d,%d)}",
				i, a.ID, a.Heading, a.Level, a.StartLine, a.EndLine, w.id, w.heading, w.level, w.start, w.end)
		}
		if a.SectionHash != SectionHash(lines[a.StartLine:a.EndLine]) {
			t.Errorf("anchor %s hash mismatch", a.ID)
		}
	}
}

func TestParseSingleLineDirective(t *testing.T) {
	doc := strings.Join([]string{
		"## 5. Alternatives", // 0
		`<!-- @tend role=architect provider=claude Compare approaches -->`, // 1
		"Option A", // 2
		"## Next",  // 3
		`<!-- @tend id=nxt mode=direct prompt="Fill in" more text -->`, // 4
	}, "\n")
	got := Parse(doc)
	if len(got) != 2 {
		t.Fatalf("got %d anchors: %+v", len(got), got)
	}
	a := got[0]
	if a.ID != "sec-5-alternatives" || a.Role != "architect" || a.Provider != "claude" ||
		a.Prompt != "Compare approaches" || a.StartLine != 2 || a.EndLine != 3 {
		t.Errorf("alternatives anchor = %+v", a)
	}
	if a.PromptHash != PromptHash("Compare approaches") {
		t.Errorf("prompt hash = %s", a.PromptHash)
	}
	if a.SectionHash != sha("Option A") {
		t.Errorf("section hash = %s, want hash of the body only", a.SectionHash)
	}
	b := got[1]
	if b.ID != "nxt" || b.Mode != "direct" || b.Prompt != "Fill in more text" || b.StartLine != 5 || b.EndLine != 5 {
		t.Errorf("next anchor = %+v", b)
	}
	if b.SectionHash != sha("") {
		t.Errorf("empty section hash = %s", b.SectionHash)
	}
}

func TestParseFencedDirective(t *testing.T) {
	doc := strings.Join([]string{
		"# Spec", // 0
		"lead",   // 1
		`<!-- @tend id=sec-auth role=security provider=agy mode=direct -->`, // 2
		"> Threat-model the",                 // 3
		"> login flow.",                      // 4
		`<!-- @tend:content id=sec-auth -->`, // 5
		"existing",                           // 6
		"## inner heading is body",           // 7
		`<!-- @tend:end id=sec-auth -->`,     // 8
		"## After",                           // 9
		"tail",                               // 10
	}, "\n")
	got := Parse(doc)
	if len(got) != 3 {
		t.Fatalf("got %d anchors: %+v", len(got), got)
	}
	if spec := got[0]; spec.ID != "sec-spec" || spec.StartLine != 1 || spec.EndLine != 2 {
		t.Errorf("heading before fence = %+v, want body [1,2)", spec)
	}
	auth := got[1]
	if auth.ID != "sec-auth" || auth.Role != "security" || auth.Provider != "agy" || auth.Mode != "direct" {
		t.Errorf("fenced attrs = %+v", auth)
	}
	if auth.Heading != "Spec" || auth.Level != 1 {
		t.Errorf("fenced heading context = %q/%d", auth.Heading, auth.Level)
	}
	if auth.Prompt != "Threat-model the\nlogin flow." {
		t.Errorf("fenced prompt = %q", auth.Prompt)
	}
	if auth.StartLine != 6 || auth.EndLine != 8 {
		t.Errorf("fenced range = [%d,%d), want [6,8)", auth.StartLine, auth.EndLine)
	}
	if auth.SectionHash != sha("existing\n## inner heading is body") {
		t.Errorf("fenced hash = %s", auth.SectionHash)
	}
	if after := got[2]; after.ID != "sec-after" || after.StartLine != 10 || after.EndLine != 11 {
		t.Errorf("heading after fence = %+v", after)
	}
}

// A fence whose end marker was deleted degrades to running to end of document
// rather than being dropped.
func TestParseUnterminatedFence(t *testing.T) {
	doc := strings.Join([]string{
		`<!-- @tend id=x -->`,
		`<!-- @tend:content id=x -->`,
		"a",
		"b",
	}, "\n")
	got := Parse(doc)
	if len(got) != 1 || got[0].ID != "x" || got[0].StartLine != 2 || got[0].EndLine != 4 {
		t.Fatalf("got %+v", got)
	}
}

func TestParseDirective(t *testing.T) {
	tests := []struct {
		line   string
		ok     bool
		kind   string
		attrs  map[string]string
		prompt string
	}{
		{`<!-- @tend id=a role=b -->`, true, "", map[string]string{"id": "a", "role": "b"}, ""},
		{`<!-- @tend:content id=a -->`, true, "content", map[string]string{"id": "a"}, ""},
		{`<!--@tend:end-->`, true, "end", map[string]string{}, ""},
		{`<!-- @tend role="tech writer" Write it, well = good -->`, true, "", map[string]string{"role": "tech writer"}, "Write it, well = good"},
		{`<!-- just a comment -->`, false, "", nil, ""},
		{`text <!-- @tend id=a -->`, false, "", nil, ""},
		{`<!-- @tendency -->`, false, "", nil, ""},
	}
	for _, tc := range tests {
		d, ok := parseDirective(tc.line)
		if ok != tc.ok {
			t.Errorf("parseDirective(%q) ok = %v, want %v", tc.line, ok, tc.ok)
			continue
		}
		if !ok {
			continue
		}
		if d.kind != tc.kind || d.prompt != tc.prompt || len(d.attrs) != len(tc.attrs) {
			t.Errorf("parseDirective(%q) = %+v", tc.line, d)
		}
		for k, v := range tc.attrs {
			if d.attrs[k] != v {
				t.Errorf("parseDirective(%q) attr %s = %q, want %q", tc.line, k, d.attrs[k], v)
			}
		}
	}
}

// Inside a fenced code block only a bare run of at least as many of the same
// fence character closes it: "```go", a shorter run, or the other fence
// character is content, so a heading after it stays inside the block.
func TestParseCodeFenceClosingIsStrict(t *testing.T) {
	doc := strings.Join([]string{
		"# Top",       // 0
		"````",        // 1 opens a 4-backtick block
		"```go",       // 2 info string: content, not a closer
		"# in code 1", // 3
		"```",         // 4 too short: content
		"~~~~",        // 5 wrong character: content
		"# in code 2", // 6
		"   ````  \t", // 7 closes (<=3 spaces indent, trailing blanks only)
		"# After",     // 8
		"~~~",         // 9 opens a tilde block
		"~~~ foo",     // 10 trailing text: content
		"# in code 3", // 11
		"~~~~~",       // 12 closes (longer run is fine)
		"# Last",      // 13
		"",
	}, "\n")
	var got []string
	for _, a := range Parse(doc) {
		got = append(got, a.ID)
	}
	if want := "sec-top,sec-after,sec-last"; strings.Join(got, ",") != want {
		t.Errorf("anchors = %v, want %s", got, want)
	}
	if !closesFence("```", "```") || closesFence("    ```", "```") || closesFence("```x", "```") {
		t.Error("closesFence edge cases")
	}
}

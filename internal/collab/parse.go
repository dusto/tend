package collab

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/dusto/tend/api"
)

// SectionHash is the canonical section hash shared with editor.patch_buffer and
// the editor's anchor store: the lowercase hex SHA-256 of the lines joined by
// "\n", with no trailing newline.
func SectionHash(lines []string) string {
	return hashString(strings.Join(lines, "\n"))
}

// TextSectionHash is SectionHash for a section given as text: one trailing "\n"
// is dropped (so "a\nb\n" hashes like the lines ["a", "b"]).
func TextSectionHash(text string) string {
	return hashString(strings.TrimSuffix(text, "\n"))
}

// PromptHash is the SHA-256 hex of a directive prompt with its whitespace
// normalized (runs collapsed to one space, ends trimmed), so reflowing a prompt
// does not look like a change. An empty prompt has an empty hash.
func PromptHash(prompt string) string {
	norm := strings.Join(strings.Fields(prompt), " ")
	if norm == "" {
		return ""
	}
	return hashString(norm)
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// SplitLines splits buffer text into lines the way an editor holds them: one
// trailing newline terminates the last line rather than starting an empty one,
// and a "\r" before each "\n" (a CRLF file) is dropped.
func SplitLines(content string) []string {
	if content == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	return lines
}

var (
	// headingRe matches an ATX heading; a closing #-run counts only after
	// whitespace (CommonMark), so "# C#" is the heading "C#".
	headingRe = regexp.MustCompile(`^(#{1,6})(?:[ \t]+(.*?))?(?:[ \t]+#+)?[ \t]*$`)
	// directiveRe matches a whole-line @tend comment; group 1 is the kind
	// ("" for an opener, "content" or "end"), group 2 the rest.
	directiveRe = regexp.MustCompile(`^\s*<!--\s*@tend(?::(content|end))?(?:\s+(.*?))?\s*-->\s*$`)
	fenceRe     = regexp.MustCompile("^\\s*(```+|~~~+)")
)

// directive is a parsed @tend comment.
type directive struct {
	kind   string // "", "content", or "end"
	attrs  map[string]string
	prompt string
}

// parseDirective parses a whole-line @tend comment, or returns ok=false.
// Leading key=value tokens (values optionally double-quoted) are attributes;
// the remaining text is the inline prompt.
func parseDirective(line string) (directive, bool) {
	m := directiveRe.FindStringSubmatch(line)
	if m == nil {
		return directive{}, false
	}
	d := directive{kind: m[1], attrs: map[string]string{}}
	rest := m[2]
	for {
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
		key, val, after, ok := nextAttr(rest)
		if !ok {
			break
		}
		d.attrs[key] = val
		rest = after
	}
	if p, ok := d.attrs["prompt"]; ok {
		d.prompt = p
		delete(d.attrs, "prompt")
	}
	if rest = strings.TrimSpace(rest); rest != "" {
		d.prompt = strings.TrimSpace(d.prompt + " " + rest)
	}
	return d, true
}

// nextAttr reads one key=value token from the front of s.
func nextAttr(s string) (key, val, rest string, ok bool) {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 {
		return "", "", s, false
	}
	key = s[:eq]
	for _, r := range key {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
			return "", "", s, false
		}
	}
	v := s[eq+1:]
	if strings.HasPrefix(v, `"`) {
		end := strings.IndexByte(v[1:], '"')
		if end < 0 {
			return "", "", s, false
		}
		return key, v[1 : 1+end], v[2+end:], true
	}
	end := strings.IndexFunc(v, unicode.IsSpace)
	if end < 0 {
		end = len(v)
	}
	return key, v[:end], v[end:], true
}

// Parse extracts a Markdown document's collaborative sections in document
// order. Every ATX heading (# .. ######) outside a code fence starts a heading
// section whose body runs to the next heading or fenced directive; a
// single-line @tend directive directly under a heading attaches to that
// section. A fenced directive —
//
//	<!-- @tend id=... role=... -->   (opener; "> " lines after it are the prompt)
//	<!-- @tend:content id=... -->
//	...body...
//	<!-- @tend:end id=... -->
//
// — is its own section whose body is the lines between the content and end
// markers; headings inside it belong to its body. An unterminated fence's body
// runs to the end of the document. Section ids come from id= or a slug of the
// heading, made unique. Line ranges exclude the heading and directive lines.
func Parse(content string) []api.CollabAnchor {
	lines := SplitLines(content)
	p := parser{lines: lines, ids: map[string]int{}}
	p.run()
	return p.out
}

type parser struct {
	lines []string
	ids   map[string]int
	out   []api.CollabAnchor

	heading string
	level   int
	open    int // index in out of the open heading section, or -1
}

func (p *parser) run() {
	p.open = -1
	inCode := ""
	for i := 0; i < len(p.lines); i++ {
		line := p.lines[i]
		if inCode != "" {
			if closesFence(line, inCode) {
				inCode = ""
			}
			continue
		}
		if m := fenceRe.FindStringSubmatch(line); m != nil {
			inCode = m[1]
			continue
		}
		if m := headingRe.FindStringSubmatch(line); m != nil {
			p.closeHeading(i)
			p.heading, p.level = strings.TrimSpace(m[2]), len(m[1])
			a := api.CollabAnchor{Heading: p.heading, Level: p.level, StartLine: i + 1}
			id := ""
			// A single-line directive directly under the heading configures it.
			if i+1 < len(p.lines) {
				if d, ok := parseDirective(p.lines[i+1]); ok && d.kind == "" && !p.isFenceOpener(i+1) {
					applyDirective(&a, d)
					id = d.attrs["id"]
					a.StartLine = i + 2
					i++
				}
			}
			a.ID = p.uniqueID(id, p.heading)
			p.out = append(p.out, a)
			p.open = len(p.out) - 1
			continue
		}
		if d, ok := parseDirective(line); ok && d.kind == "" && p.isFenceOpener(i) {
			p.closeHeading(i)
			i = p.fenced(i, d)
		}
	}
	p.closeHeading(len(p.lines))
}

// closesFence reports whether line closes a code block opened by fence (a run
// of N >= 3 backticks or tildes). Per CommonMark, the closer is indented at most
// three spaces and is a run of at least N of the same character followed only
// by spaces or tabs, so "```go" inside a block is content, not a closer.
func closesFence(line, fence string) bool {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	ch := fence[0]
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	return j-i >= len(fence) && strings.Trim(line[j:], " \t") == ""
}

// isFenceOpener reports whether the opener directive at line i is followed
// (after its prompt lines) by an @tend:content marker.
func (p *parser) isFenceOpener(i int) bool {
	for j := i + 1; j < len(p.lines); j++ {
		if d, ok := parseDirective(p.lines[j]); ok {
			return d.kind == "content"
		}
		if !isPromptLine(p.lines[j]) {
			return false
		}
	}
	return false
}

func isPromptLine(l string) bool {
	t := strings.TrimSpace(l)
	return t == "" || strings.HasPrefix(t, ">")
}

// fenced consumes a fenced directive starting at opener line i and returns the
// index of its last line.
func (p *parser) fenced(i int, d directive) int {
	var prompt []string
	j := i + 1
	for ; j < len(p.lines); j++ {
		if _, ok := parseDirective(p.lines[j]); ok {
			break // the content marker (isFenceOpener guaranteed it)
		}
		if t := strings.TrimSpace(p.lines[j]); t != "" {
			prompt = append(prompt, strings.TrimSpace(strings.TrimPrefix(t, ">")))
		}
	}
	a := api.CollabAnchor{Heading: p.heading, Level: p.level}
	applyDirective(&a, d)
	if len(prompt) > 0 {
		a.Prompt = strings.TrimSpace(a.Prompt + "\n" + strings.Join(prompt, "\n"))
		a.PromptHash = PromptHash(a.Prompt)
	}
	a.ID = p.uniqueID(d.attrs["id"], p.heading)
	a.StartLine = j + 1
	end := len(p.lines)
	last := end - 1
	for k := j + 1; k < len(p.lines); k++ {
		if e, ok := parseDirective(p.lines[k]); ok && e.kind == "end" {
			end, last = k, k
			break
		}
	}
	a.EndLine = end
	a.SectionHash = SectionHash(p.lines[a.StartLine:a.EndLine])
	p.out = append(p.out, a)
	return last
}

// closeHeading ends the open heading section at line end (exclusive).
func (p *parser) closeHeading(end int) {
	if p.open < 0 {
		return
	}
	a := &p.out[p.open]
	a.EndLine = max(end, a.StartLine)
	a.SectionHash = SectionHash(p.lines[a.StartLine:a.EndLine])
	p.open = -1
}

func applyDirective(a *api.CollabAnchor, d directive) {
	a.Role = d.attrs["role"]
	a.Provider = d.attrs["provider"]
	a.Mode = d.attrs["mode"]
	a.Prompt = d.prompt
	a.PromptHash = PromptHash(d.prompt)
}

// uniqueID returns id (or a slug of heading when id is empty), suffixed -2, -3,
// ... if already taken.
func (p *parser) uniqueID(id, heading string) string {
	base := id
	if base == "" {
		base = "sec-" + slug(heading)
	}
	n := p.ids[base]
	p.ids[base] = n + 1
	if n == 0 {
		return base
	}
	for {
		n++
		cand := base + "-" + strconv.Itoa(n)
		if p.ids[cand] == 0 {
			p.ids[cand] = 1
			return cand
		}
	}
}

// slug lowercases s and joins its alphanumeric runs with "-".
func slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
			continue
		}
		dash = true
	}
	if b.Len() == 0 {
		return "section"
	}
	return b.String()
}

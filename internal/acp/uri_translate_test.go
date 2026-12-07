package acp

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func newTestTranslator(t *testing.T) *PathTranslator {
	t.Helper()
	tr, err := NewPathTranslator("/home/u/repo", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestPathTranslatorToRemoteLocal(t *testing.T) {
	tr := newTestTranslator(t)
	tests := []struct {
		name, in, wantRemote string
		wantErr              bool
	}{
		{"empty", "", "", false},
		{"abs path", "/home/u/repo/docs/a.md", "/workspace/docs/a.md", false},
		{"root", "/home/u/repo", "/workspace", false},
		{"file uri", "file:///home/u/repo/docs/a.md", "file:///workspace/docs/a.md", false},
		{"relative", "docs/./a.md", "docs/a.md", false},
		{"escape rel", "../x", "", true},
		{"escape abs", "/etc/passwd", "", true},
		{"sibling prefix", "/home/u/repo-evil/a", "", true},
		{"dotdot in abs", "/home/u/repo/../x", "", true},
		{"dotdot cleaning inside", "/home/u/repo/a/../b", "", true},
		{"uri escape", "file:///home/u/other/a", "", true},
		{"uri remote host", "file://host/home/u/repo/a", "", true},
		{"abs rel", "/abs", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tr.ToRemote(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ToRemote(%q) = %q, want error", tc.in, got)
				}
				return
			}
			if err != nil || got != tc.wantRemote {
				t.Fatalf("ToRemote(%q) = %q, %v; want %q", tc.in, got, err, tc.wantRemote)
			}
		})
	}
}

func TestPathTranslatorToLocalRoundTrip(t *testing.T) {
	tr := newTestTranslator(t)
	for _, in := range []string{"/workspace/a/b.go", "file:///workspace/a/b.go", "a/b.go", "/workspace"} {
		l, err := tr.ToLocal(in)
		if err != nil {
			t.Fatalf("ToLocal(%q): %v", in, err)
		}
		r, err := tr.ToRemote(l)
		if err != nil || r != in {
			t.Fatalf("round trip %q -> %q -> %q, %v", in, l, r, err)
		}
	}
	if _, err := tr.ToLocal("/home/u/repo/a"); !errors.Is(err, ErrOutsideWorktree) {
		t.Fatalf("local path accepted as remote: %v", err)
	}
	if _, err := tr.ToLocal("file:///workspace/../etc/passwd"); !errors.Is(err, ErrOutsideWorktree) {
		t.Fatalf("traversal uri err = %v", err)
	}
}

func TestPathTranslatorRel(t *testing.T) {
	tr := newTestTranslator(t)
	for in, want := range map[string]string{
		"/home/u/repo/x/y": "x/y", "file:///workspace/x": "x", "x/y": "x/y", "/workspace": ".",
	} {
		if got, err := tr.Rel(in); err != nil || got != want {
			t.Errorf("Rel(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := tr.Rel("/etc/x"); err == nil {
		t.Error("Rel accepted outside path")
	}
}

func TestNewPathTranslatorRequiresAbs(t *testing.T) {
	if _, err := NewPathTranslator("rel", "/w"); err == nil {
		t.Error("relative local root accepted")
	}
	if _, err := NewPathTranslator("/w", ""); err == nil {
		t.Error("empty remote root accepted")
	}
}

func TestRewriteToRemoteJSON(t *testing.T) {
	tr := newTestTranslator(t)
	in := json.RawMessage(`{"session_id":"s1","path":"/home/u/repo/a.md","n":12345678901234567890,` +
		`"content":"see /home/u/repo/a.md","refs":[{"uri":"file:///home/u/repo/b.md"}],"note":"file:///home/u/repo/c%20d.md","uris":["file:///home/u/repo/e.md"]}`)
	out, err := tr.RewriteToRemote(in)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["path"] != "/workspace/a.md" {
		t.Errorf("path = %v", got["path"])
	}
	if got["content"] != "see /home/u/repo/a.md" {
		t.Errorf("content modified: %v", got["content"])
	}
	if got["refs"].([]any)[0].(map[string]any)["uri"] != "file:///workspace/b.md" {
		t.Errorf("refs = %v", got["refs"])
	}
	if got["note"] != "file:///home/u/repo/c%20d.md" {
		t.Errorf("non-path key rewritten: %v", got["note"])
	}
	if got["uris"].([]any)[0] != "file:///workspace/e.md" {
		t.Errorf("uris = %v", got["uris"])
	}
	if !json.Valid(out) || !strings.Contains(string(out), "12345678901234567890") {
		t.Errorf("number not preserved: %s", out)
	}
}

func TestRewriteToLocalJSONRejectsEscape(t *testing.T) {
	tr := newTestTranslator(t)
	for _, in := range []string{
		`{"path":"/etc/passwd"}`, `{"path":"../../x"}`, `{"a":[{"uri":"file:///workspace/../x"}]}`, `{"rootUri":"file:///tmp/y"}`, `{"uris":["file:///tmp/y"]}`,
	} {
		if _, err := tr.RewriteToLocal(json.RawMessage(in)); !errors.Is(err, ErrOutsideWorktree) {
			t.Errorf("%s: err = %v, want ErrOutsideWorktree", in, err)
		}
	}
	out, err := tr.RewriteToLocal(json.RawMessage(`{"path":"/workspace/a","text":"/etc/passwd"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "/home/u/repo/a") || !strings.Contains(string(out), "/etc/passwd") {
		t.Errorf("out = %s", out)
	}
}

func TestRewriteJSONEdgeCases(t *testing.T) {
	if out, err := RewriteJSON(nil, nil); err != nil || out != nil {
		t.Errorf("empty = %q, %v", out, err)
	}
	if _, err := RewriteJSON(json.RawMessage(`{bad`), nil); err == nil {
		t.Error("invalid json accepted")
	}
	out, err := RewriteJSON(json.RawMessage(`null`), nil)
	if err != nil || string(out) != "null" {
		t.Errorf("null = %q, %v", out, err)
	}
}

// File contents, edits, and prompts that merely contain or start with file://
// are data, not paths: they must be neither rewritten nor rejected.
func TestRewriteLeavesContentAndPromptsUntouched(t *testing.T) {
	tr := newTestTranslator(t)
	const doc = `{"path":"/home/u/repo/a.md","content":"file:///etc/passwd","new_text":"file:///tmp/x","old_text":"file:///home/u/repo/z",` +
		`"text":"file:///home/u/repo/q","prompt":[{"type":"text","text":"file:///elsewhere"}]}`
	for name, rw := range map[string]func(json.RawMessage) (json.RawMessage, error){"remote": tr.RewriteToRemote, "local": tr.RewriteToLocal} {
		t.Run(name, func(t *testing.T) {
			in := doc
			if name == "local" {
				in = strings.Replace(doc, "/home/u/repo/a.md", "/workspace/a.md", 1)
			}
			out, err := rw(json.RawMessage(in))
			if err != nil {
				t.Fatalf("content with file:// rejected: %v", err)
			}
			var got, want map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(in), &want); err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"content", "new_text", "old_text", "text", "prompt"} {
				if !reflect.DeepEqual(got[k], want[k]) {
					t.Errorf("%s changed: %v -> %v", k, want[k], got[k])
				}
			}
		})
	}
}

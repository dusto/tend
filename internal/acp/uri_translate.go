package acp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"strings"
)

// ErrOutsideWorktree is returned when a path or URI resolves outside the
// worktree root it must stay within (absolute path elsewhere, or ".." escape).
var ErrOutsideWorktree = errors.New("acp: path outside worktree root")

// pathKeys are the well-known JSON object keys whose string values (or arrays of
// strings) are worktree paths or file:// URIs per the ACP and worker method
// contracts. RewriteJSON rewrites only these: every other string (file content,
// new_text, text, prompts, ...) is left byte-for-byte untouched, even when it
// happens to start with file://.
var pathKeys = map[string]struct{}{
	"path": {}, "paths": {}, "uri": {}, "uris": {}, "targetUri": {},
	"file": {}, "file_path": {}, "filePath": {},
	"cwd": {}, "worktree_root": {}, "root": {}, "rootUri": {}, "rootPath": {},
}

// PathTranslator maps paths and file:// URIs between the local worktree root
// (on the machine running tendd) and the worktree root on a remote runner.
// Across the boundary paths are normalized to worktree-relative form, so a
// remote runner can never name a file outside its root, and tendd never
// accepts one outside the local root.
type PathTranslator struct {
	local  string
	remote string
}

// NewPathTranslator returns a translator between two absolute worktree roots.
func NewPathTranslator(localRoot, remoteRoot string) (*PathTranslator, error) {
	for _, r := range []string{localRoot, remoteRoot} {
		if !filepath.IsAbs(r) {
			return nil, fmt.Errorf("acp: worktree root %q must be absolute", r)
		}
	}
	return &PathTranslator{local: filepath.Clean(localRoot), remote: filepath.Clean(remoteRoot)}, nil
}

// ToRemote converts a local path, local file:// URI, or worktree-relative path
// to the equivalent remote form (same shape: URI in, URI out; path in, path
// out; relative stays relative).
func (t *PathTranslator) ToRemote(s string) (string, error) { return translate(s, t.local, t.remote) }

// ToLocal converts a remote path, remote file:// URI, or worktree-relative path
// to the equivalent local form.
func (t *PathTranslator) ToLocal(s string) (string, error) { return translate(s, t.remote, t.local) }

// Rel returns the worktree-relative slash path for a path or file:// URI under
// either root, rejecting anything that escapes.
func (t *PathTranslator) Rel(s string) (string, error) {
	for _, root := range []string{t.local, t.remote} {
		if rel, err := relUnder(s, root); err == nil {
			return rel, nil
		}
	}
	if rel, err := cleanRel(s); err == nil {
		return rel, nil
	}
	return "", fmt.Errorf("%w: %q", ErrOutsideWorktree, s)
}

// RewriteToRemote rewrites worktree paths inside a JSON document from local to
// remote form. See RewriteJSON.
func (t *PathTranslator) RewriteToRemote(raw json.RawMessage) (json.RawMessage, error) {
	return RewriteJSON(raw, t.ToRemote)
}

// RewriteToLocal rewrites worktree paths inside a JSON document from remote to
// local form, failing if any path escapes the worktree.
func (t *PathTranslator) RewriteToLocal(raw json.RawMessage) (json.RawMessage, error) {
	return RewriteJSON(raw, t.ToLocal)
}

// RewriteJSON applies fn to every string value under a well-known path/URI key
// (see pathKeys) in raw, returning the rewritten document. The first error from
// fn aborts the rewrite. Numbers and all other strings (including file:// text
// inside content or prompts) are preserved exactly; empty input is returned
// unchanged.
func RewriteJSON(raw json.RawMessage, fn func(string) (string, error)) (json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return raw, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("acp: rewrite json: %w", err)
	}
	out, err := rewriteValue(v, "", fn)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return nil, fmt.Errorf("acp: rewrite json: %w", err)
	}
	return json.RawMessage(bytes.TrimRight(buf.Bytes(), "\n")), nil
}

func rewriteValue(v any, key string, fn func(string) (string, error)) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			nv, err := rewriteValue(child, k, fn)
			if err != nil {
				return nil, err
			}
			x[k] = nv
		}
		return x, nil
	case []any:
		for i, child := range x {
			nv, err := rewriteValue(child, key, fn)
			if err != nil {
				return nil, err
			}
			x[i] = nv
		}
		return x, nil
	case string:
		if _, pathKey := pathKeys[key]; pathKey && x != "" {
			return fn(x)
		}
	}
	return v, nil
}

// translate rewrites s from the from-root to the to-root, preserving its shape.
func translate(s, from, to string) (string, error) {
	if s == "" {
		return s, nil
	}
	if strings.HasPrefix(s, "file://") {
		p, err := fileURIPath(s)
		if err != nil {
			return "", err
		}
		rel, err := relUnder(p, from)
		if err != nil {
			return "", err
		}
		return (&url.URL{Scheme: "file", Path: joinRel(to, rel)}).String(), nil
	}
	if filepath.IsAbs(s) {
		rel, err := relUnder(s, from)
		if err != nil {
			return "", err
		}
		return joinRel(to, rel), nil
	}
	rel, err := cleanRel(s)
	if err != nil {
		return "", err
	}
	return rel, nil
}

func joinRel(root, rel string) string {
	if rel == "." {
		return root
	}
	return filepath.Join(root, filepath.FromSlash(rel))
}

// fileURIPath returns the cleaned absolute path of a file:// URI.
func fileURIPath(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("acp: bad file uri %q: %w", s, err)
	}
	if u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || u.Path == "" {
		return "", fmt.Errorf("acp: unsupported file uri %q", s)
	}
	return path.Clean(u.Path), nil
}

// relUnder returns the slash-separated path of s (a path or file:// URI)
// relative to root, or ErrOutsideWorktree if it is not strictly inside it.
// Traversal is checked on the raw path before cleaning, so "root/../x" is
// rejected even where it would clean back inside.
func relUnder(s, root string) (string, error) {
	p := s
	if strings.HasPrefix(s, "file://") {
		var err error
		if p, err = fileURIPath(s); err != nil {
			return "", err
		}
	}
	if !filepath.IsAbs(p) || hasDotDot(p) {
		return "", fmt.Errorf("%w: %q", ErrOutsideWorktree, s)
	}
	rel, err := filepath.Rel(root, filepath.Clean(p))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrOutsideWorktree, s)
	}
	return filepath.ToSlash(rel), nil
}

// cleanRel validates a worktree-relative path, rejecting absolute paths and any
// ".." element.
func cleanRel(s string) (string, error) {
	if filepath.IsAbs(s) || hasDotDot(s) {
		return "", fmt.Errorf("%w: %q", ErrOutsideWorktree, s)
	}
	return filepath.ToSlash(filepath.Clean(s)), nil
}

func hasDotDot(p string) bool {
	for _, el := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == filepath.Separator }) {
		if el == ".." {
			return true
		}
	}
	return false
}

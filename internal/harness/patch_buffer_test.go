package harness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/rpc"
)

// patchCall drives the fake editor's editor.patch_buffer handler directly.
func patchCall(t *testing.T, c *Client, p api.EditorPatchBufferParams) (api.EditorPatchBufferResult, error) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out, err := c.handle(context.Background(), &rpc.Request{Method: "editor.patch_buffer", Params: raw})
	if err != nil {
		return api.EditorPatchBufferResult{}, err
	}
	res, ok := out.(api.EditorPatchBufferResult)
	if !ok {
		t.Fatalf("result type = %T", out)
	}
	return res, nil
}

func isConflict(err error) bool {
	var rerr *rpc.Error
	return errors.As(err, &rerr) && rerr.Code == api.ErrConflict
}

func isInvalidParams(err error) bool {
	var rerr *rpc.Error
	return errors.As(err, &rerr) && rerr.Code == rpc.CodeInvalidParams
}

func pos(line, col int) api.Position { return api.Position{Line: line, ByteCol: col} }

// sha is the lowercase hex SHA-256 of s, computed independently of the
// harness so tests pin the canonical section-hash rule rather than restate it.
func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestSectionHashCanonical(t *testing.T) {
	// Neovim: vim.fn.sha256(table.concat({"one", "two"}, "\n")).
	const want = "21066d108d5319ecb5a1fc4454f42ef22fc5f1c7df49c31d90294950e0ea8b2c"
	if sha("one\ntwo") != want {
		t.Fatalf("test vector drifted: %s", sha("one\ntwo"))
	}
	for _, section := range []string{"one\ntwo\n", "one\ntwo"} {
		if got := sectionHash(section); got != want {
			t.Errorf("sectionHash(%q) = %s, want %s", section, got, want)
		}
	}
}

func TestFakeEditorPatchBufferAnchorMode(t *testing.T) {
	const uri = "file:///repo/doc.md"
	c := newClient()
	c.SetOpenBuffer(uri, "# A\none\ntwo\n# B\nthree\n")
	if err := c.SetAnchor(uri, "a", api.Range{Start: pos(1, 0), End: pos(3, 0)}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetAnchor(uri, "b", api.Range{Start: pos(4, 0), End: pos(5, 0)}); err != nil {
		t.Fatal(err)
	}
	// Section hashes cover the anchor's lines joined by "\n", no trailing newline.
	hashA := "21066d108d5319ecb5a1fc4454f42ef22fc5f1c7df49c31d90294950e0ea8b2c" // sha256("one\ntwo")
	hashB := sha("three")

	// A hash over the anchor's raw bytes (trailing "\n" included) is not the
	// canonical section hash and conflicts.
	if _, err := patchCall(t, c, api.EditorPatchBufferParams{URI: uri, AnchorID: "a", BaseSectionHash: sha("one\ntwo\n"), NewText: "x"}); !isConflict(err) {
		t.Fatalf("raw-bytes hash err = %v, want conflict", err)
	}

	// Patch section a; section b shifts with it, like an extmark.
	res, err := patchCall(t, c, api.EditorPatchBufferParams{URI: uri, AnchorID: "a", BaseSectionHash: hashA, NewText: "ONE\nmore\n"})
	if err != nil {
		t.Fatalf("patch a: %v", err)
	}
	if res.Base.ChangedTick == nil || *res.Base.ChangedTick != 2 {
		t.Errorf("Base = %+v, want changedtick 2", res.Base)
	}
	if res.SectionHash != sha("ONE\nmore") {
		t.Errorf("SectionHash = %q, want sha256(%q)", res.SectionHash, "ONE\nmore")
	}
	if got, _, _ := c.Buffer(uri); got != "# A\nONE\nmore\n# B\nthree\n" {
		t.Errorf("buffer = %q", got)
	}
	if got, _ := c.Anchor(uri, "b"); got != "three\n" {
		t.Errorf("anchor b = %q, want it shifted intact", got)
	}

	// Section b's hash still holds although the buffer tick moved: only the
	// region is verified.
	if _, err := patchCall(t, c, api.EditorPatchBufferParams{URI: uri, AnchorID: "b", BaseSectionHash: hashB, NewText: "THREE\n"}); err != nil {
		t.Fatalf("patch b after a: %v", err)
	}
	if got, _ := c.Anchor(uri, "b"); got != "THREE\n" {
		t.Errorf("anchor b = %q", got)
	}

	// A stale section hash (a has changed since hashA) conflicts and mutates nothing.
	before, tick, _ := c.Buffer(uri)
	if _, err := patchCall(t, c, api.EditorPatchBufferParams{URI: uri, AnchorID: "a", BaseSectionHash: hashA, NewText: "x"}); !isConflict(err) {
		t.Fatalf("stale hash err = %v, want conflict", err)
	}
	if _, err := patchCall(t, c, api.EditorPatchBufferParams{URI: uri, AnchorID: "nope", NewText: "x"}); !isConflict(err) {
		t.Fatalf("unknown anchor err = %v, want conflict", err)
	}
	if after, tick2, _ := c.Buffer(uri); after != before || tick2 != tick {
		t.Errorf("conflicting patch mutated buffer: %q@%d -> %q@%d", before, tick, after, tick2)
	}
}

func TestFakeEditorPatchBufferEmptyAnchor(t *testing.T) {
	const uri = "file:///repo/doc.md"
	c := newClient()
	c.SetOpenBuffer(uri, "# A\n# B\n")
	// An empty anchor at the start of line 1 (between the headings).
	if err := c.SetAnchor(uri, "a", api.Range{Start: pos(1, 0), End: pos(1, 0)}); err != nil {
		t.Fatal(err)
	}
	res, err := patchCall(t, c, api.EditorPatchBufferParams{URI: uri, AnchorID: "a", BaseSectionHash: sha(""), NewText: "body\n"})
	if err != nil {
		t.Fatalf("patch empty anchor: %v", err)
	}
	if got, _ := c.Anchor(uri, "a"); got != "body\n" {
		t.Fatalf("anchor a = %q, want it resized to cover the new text", got)
	}
	if res.SectionHash != sha("body") {
		t.Errorf("SectionHash = %q", res.SectionHash)
	}
	// The returned SectionHash is a valid base for the next patch.
	if _, err := patchCall(t, c, api.EditorPatchBufferParams{URI: uri, AnchorID: "a", BaseSectionHash: res.SectionHash, NewText: "BODY\n"}); err != nil {
		t.Fatalf("second patch citing SectionHash: %v", err)
	}
	if got, _, _ := c.Buffer(uri); got != "# A\nBODY\n# B\n" {
		t.Errorf("buffer = %q", got)
	}
}

func TestFakeEditorPatchBufferModeValidation(t *testing.T) {
	const uri = "file:///repo/doc.md"
	c := newClient()
	c.SetOpenBuffer(uri, "one\n")
	if err := c.SetAnchor(uri, "a", api.Range{Start: pos(0, 0), End: pos(1, 0)}); err != nil {
		t.Fatal(err)
	}
	tick := int64(1)
	edits := []api.TextEdit{{Range: api.Range{Start: pos(0, 0), End: pos(0, 0)}, NewText: "x"}}
	for name, p := range map[string]api.EditorPatchBufferParams{
		"mixed":   {URI: uri, AnchorID: "a", NewText: "ONE\n", Edits: edits, Base: api.FileBase{ChangedTick: &tick}},
		"neither": {URI: uri, Base: api.FileBase{ChangedTick: &tick}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := patchCall(t, c, p); !isInvalidParams(err) {
				t.Fatalf("err = %v, want invalid params", err)
			}
			if got, tick2, _ := c.Buffer(uri); got != "one\n" || tick2 != 1 {
				t.Errorf("rejected patch mutated buffer: %q@%d", got, tick2)
			}
		})
	}
}

func TestFakeEditorPatchBufferRangeTies(t *testing.T) {
	const uri = "file:///repo/a.txt"
	c := newClient()
	c.SetOpenBuffer(uri, "abcdef\n")
	// Anchor "cd" sits where the tied edits land; "ef" is after them.
	if err := c.SetAnchor(uri, "cd", api.Range{Start: pos(0, 2), End: pos(0, 4)}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetAnchor(uri, "ef", api.Range{Start: pos(0, 4), End: pos(0, 6)}); err != nil {
		t.Fatal(err)
	}
	at := func(s, e int) api.Range { return api.Range{Start: pos(0, s), End: pos(0, e)} }
	tick := int64(1)
	// Given in an order that differs from canonical: the replacement first,
	// then two inserts at its start, then two tied inserts at offset 6.
	_, err := patchCall(t, c, api.EditorPatchBufferParams{
		URI:  uri,
		Base: api.FileBase{ChangedTick: &tick},
		Edits: []api.TextEdit{
			{Range: at(2, 4), NewText: "CD"},
			{Range: at(2, 2), NewText: "1"},
			{Range: at(2, 2), NewText: "2"},
			{Range: at(6, 6), NewText: "X"},
			{Range: at(6, 6), NewText: "Y"},
		},
	})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	// Inserts land before the replacement at the same start, tied inserts keep
	// input order, and the replacement does not consume the inserts.
	if got, _, _ := c.Buffer(uri); got != "ab12CDefXY\n" {
		t.Errorf("buffer = %q, want %q", got, "ab12CDefXY\n")
	}
	// The inserts at offset 2 land before anchor cd (at its start), which then
	// covers exactly the replacement; ef shifts intact, and the inserts at its
	// end land after it.
	if got, _ := c.Anchor(uri, "cd"); got != "CD" {
		t.Errorf("anchor cd = %q, want %q", got, "CD")
	}
	if got, _ := c.Anchor(uri, "ef"); got != "ef" {
		t.Errorf("anchor ef = %q, want %q", got, "ef")
	}
}

func TestFakeEditorPatchBufferRangeMode(t *testing.T) {
	const uri = "file:///repo/a.go"
	c := newClient()
	c.SetOpenBuffer(uri, "package a\n\nfunc F() {}\n")
	if err := c.SetAnchor(uri, "f", api.Range{Start: pos(2, 0), End: pos(2, 11)}); err != nil {
		t.Fatal(err)
	}
	tick := int64(1)
	res, err := patchCall(t, c, api.EditorPatchBufferParams{
		URI:  uri,
		Base: api.FileBase{ChangedTick: &tick},
		Edits: []api.TextEdit{
			{Range: api.Range{Start: pos(0, 8), End: pos(0, 9)}, NewText: "bee"},
			{Range: api.Range{Start: pos(2, 5), End: pos(2, 6)}, NewText: "G"},
		},
	})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if res.Base.ChangedTick == nil || *res.Base.ChangedTick != 2 || res.SectionHash != "" {
		t.Errorf("result = %+v", res)
	}
	if got, _, _ := c.Buffer(uri); got != "package bee\n\nfunc G() {}\n" {
		t.Errorf("buffer = %q", got)
	}
	if got, _ := c.Anchor(uri, "f"); got != "func G() {}" {
		t.Errorf("anchor f = %q", got)
	}

	// The tick has moved on: a patch citing the old one conflicts.
	if _, err := patchCall(t, c, api.EditorPatchBufferParams{URI: uri, Base: api.FileBase{ChangedTick: &tick}, Edits: []api.TextEdit{{NewText: "x"}}}); !isConflict(err) {
		t.Fatalf("stale tick err = %v, want conflict", err)
	}
	// Overlapping edits are rejected as invalid params, not applied.
	next := int64(2)
	_, err = patchCall(t, c, api.EditorPatchBufferParams{URI: uri, Base: api.FileBase{ChangedTick: &next}, Edits: []api.TextEdit{
		{Range: api.Range{Start: pos(0, 0), End: pos(0, 5)}, NewText: "x"},
		{Range: api.Range{Start: pos(0, 3), End: pos(0, 7)}, NewText: "y"},
	}})
	if !isInvalidParams(err) {
		t.Fatalf("overlap err = %v, want invalid params", err)
	}
}

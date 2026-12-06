package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/collab"
)

// These paths fail before the daemon connection is used, so a nil conn is fine.
func TestDaemonCallerValidation(t *testing.T) {
	tests := []struct {
		name    string
		caller  *daemonCaller
		tool    string
		args    string
		wantErr string
	}{
		{"unknown tool", &daemonCaller{session: "s1"}, "frobnicate", `{}`, "unknown tool"},
		{"read missing uri", &daemonCaller{session: "s1"}, "read_buffer", `{}`, "uri is required"},
		{"read no session", &daemonCaller{session: ""}, "read_buffer", `{"uri":"file:///a"}`, "no session"},
		{"read bad json", &daemonCaller{session: "s1"}, "read_buffer", `{bad`, "invalid arguments"},

		{"open missing uri", &daemonCaller{session: "s1"}, "open_buffer", `{}`, "uri is required"},
		{"open no session", &daemonCaller{session: ""}, "open_buffer", `{"uri":"file:///a"}`, "no session"},
		{"open bad json", &daemonCaller{session: "s1"}, "open_buffer", `{bad`, "invalid arguments"},

		{"write missing uri", &daemonCaller{session: "s1"}, "write_buffer", `{"new_text":"x"}`, "uri is required"},
		{"write missing new_text", &daemonCaller{session: "s1"}, "write_buffer", `{"uri":"file:///a"}`, "new_text is required"},
		{"write no session", &daemonCaller{session: ""}, "write_buffer", `{"uri":"file:///a","new_text":"x"}`, "no session"},
		{"write bad json", &daemonCaller{session: "s1"}, "write_buffer", `{bad`, "invalid arguments"},

		{"edit missing uri", &daemonCaller{session: "s1"}, "edit_buffer", `{"edits":[{"start_line":0,"start_column":0,"end_line":0,"end_column":0,"new_text":"x"}]}`, "uri is required"},
		{"edit no edits", &daemonCaller{session: "s1"}, "edit_buffer", `{"uri":"file:///a","edits":[]}`, "edits is required"},
		{"edit missing range field", &daemonCaller{session: "s1"}, "edit_buffer", `{"uri":"file:///a","edits":[{"new_text":"hi"}]}`, "edits[0]:"},
		{"edit missing new_text", &daemonCaller{session: "s1"}, "edit_buffer", `{"uri":"file:///a","edits":[{"start_line":0,"start_column":0,"end_line":0,"end_column":0}]}`, "edits[0]:"},
		{"edit no session", &daemonCaller{session: ""}, "edit_buffer", `{"uri":"file:///a","edits":[{"start_line":0,"start_column":0,"end_line":0,"end_column":0,"new_text":"x"}]}`, "no session"},
		{"edit bad json", &daemonCaller{session: "s1"}, "edit_buffer", `{bad`, "invalid arguments"},

		{"outline missing uri", &daemonCaller{session: "s1"}, "doc_outline", `{}`, "uri is required"},
		{"outline no session", &daemonCaller{}, "doc_outline", `{"uri":"file:///a"}`, "no session"},
		{"outline bad json", &daemonCaller{session: "s1"}, "doc_outline", `{bad`, "invalid arguments"},
		{"read section missing id", &daemonCaller{session: "s1"}, "doc_read_section", `{"uri":"file:///a"}`, "section_id is required"},
		{"read section empty id", &daemonCaller{session: "s1"}, "doc_read_section", `{"uri":"file:///a","section_id":""}`, "section_id is required"},
		{"read section no session", &daemonCaller{}, "doc_read_section", `{"uri":"file:///a","section_id":"s"}`, "no session"},
		{"write section missing new_text", &daemonCaller{session: "s1"}, "doc_write_section", `{"uri":"file:///a","section_id":"s","base_section_hash":"h"}`, "new_text is required"},
		{"write section missing base", &daemonCaller{session: "s1"}, "doc_write_section", `{"uri":"file:///a","section_id":"s","new_text":"x"}`, "base_section_hash is required"},
		{"write section no session", &daemonCaller{}, "doc_write_section", `{"uri":"file:///a","section_id":"s","new_text":"","base_section_hash":"h"}`, "no session"},
		{"comment missing body", &daemonCaller{session: "s1"}, "doc_post_comment", `{"uri":"file:///a","section_id":"s"}`, "body is required"},
		{"comment no session", &daemonCaller{}, "doc_post_comment", `{"uri":"file:///a","section_id":"s","body":"b"}`, "no session"},
		{"status missing state", &daemonCaller{session: "s1"}, "doc_set_status", `{"uri":"file:///a","section_id":"s"}`, "state is required"},
		{"status no session", &daemonCaller{}, "doc_set_status", `{"uri":"file:///a","section_id":"s","state":"working"}`, "no session"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.caller.Call(context.Background(), tc.tool, json.RawMessage(tc.args))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

// A directly-bound session id needs no resolution; a bridge with neither a
// session nor a token has nothing to serve. (Token resolution itself dials the
// daemon and is covered by the daemon-side ResolveBridge tests.)
func TestSessionIDWithoutResolve(t *testing.T) {
	sid, err := (&daemonCaller{session: "s1"}).sessionID(context.Background())
	if err != nil || sid != "s1" {
		t.Errorf("sessionID = %q, %v; want s1, nil", sid, err)
	}
	if _, err := (&daemonCaller{}).sessionID(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "no session") {
		t.Errorf("err = %v, want containing 'no session'", err)
	}
}

// An explicit empty new_text is a legitimate whole-file clear and must pass
// validation — only an omitted new_text is rejected.
func TestParseWriteArgsAllowsEmptyNewText(t *testing.T) {
	uri, newText, err := parseWriteArgs(json.RawMessage(`{"uri":"file:///a","new_text":""}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if uri != "file:///a" || newText != "" {
		t.Errorf("got uri=%q newText=%q, want file:///a and empty", uri, newText)
	}
}

// A well-formed edit maps to api.TextEdit; an explicit empty new_text (a pure
// range deletion) is allowed, while a zero-valued position is honored as given
// rather than treated as absent.
func TestParseEditArgsMapsEdits(t *testing.T) {
	uri, edits, err := parseEditArgs(json.RawMessage(
		`{"uri":"file:///a","edits":[{"start_line":1,"start_column":2,"end_line":3,"end_column":4,"new_text":""}]}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if uri != "file:///a" || len(edits) != 1 {
		t.Fatalf("got uri=%q edits=%d, want file:///a and 1 edit", uri, len(edits))
	}
	want := api.TextEdit{
		Range: api.Range{
			Start: api.Position{Line: 1, ByteCol: 2},
			End:   api.Position{Line: 3, ByteCol: 4},
		},
		NewText: "",
	}
	if edits[0] != want {
		t.Errorf("edit = %+v, want %+v", edits[0], want)
	}
}

// A mutation the user did not approve is reported as plain output, not a tool
// error, so the agent learns the outcome instead of treating it as a failure.
func TestMutationSummary(t *testing.T) {
	tests := []struct {
		name string
		res  api.FileMutationResult
		want string
	}{
		{"applied", api.FileMutationResult{Applied: true}, "applied"},
		{"denied with reason", api.FileMutationResult{Applied: false, Reason: "denied"}, "not applied: denied"},
		{"denied no reason", api.FileMutationResult{Applied: false}, "not applied (the user did not approve the change)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := mutationSummary(tc.res); got != tc.want {
				t.Errorf("mutationSummary = %q, want %q", got, tc.want)
			}
		})
	}
}

// The bridge needs the contract that introduced collab.* (the doc_* tools).
func TestMinMCPBridgeCoversCollab(t *testing.T) {
	if minMCPBridge != "0.31.0" {
		t.Errorf("minMCPBridge = %s, want 0.31.0", minMCPBridge)
	}
	if err := api.CurrentVersions().Satisfies(api.Versions{PluginToDaemon: minMCPBridge}); err != nil {
		t.Errorf("this build does not satisfy its own bridge minimum: %v", err)
	}
}

const sectionDoc = "# Title\nintro\n## Auth\nold auth\nmore\n## Next\nnext\n"

func docState(anchors ...api.CollabAnchor) api.CollabDocState {
	return api.CollabDocState{URI: "file:///a.md", ApplyMode: api.CollabApplyStaged, Anchors: anchors}
}

func TestExtractSectionUsesDaemonRange(t *testing.T) {
	st := docState(api.CollabAnchor{ID: "sec-auth", Heading: "Auth", StartLine: 3, EndLine: 5,
		SectionHash: collab.SectionHash([]string{"old auth", "more"})})
	got, err := extractSection(st, sectionDoc, "sec-auth")
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "old auth\nmore" || got.StartLine != 3 || got.EndLine != 5 ||
		got.SectionHash != collab.SectionHash([]string{"old auth", "more"}) {
		t.Errorf("section = %+v", got)
	}
	if len(got.Outline) != 1 || got.Outline[0].SectionID != "sec-auth" {
		t.Errorf("outline = %+v", got.Outline)
	}
}

// When the buffer moved since the daemon's last anchor sync (stale range), the
// section is re-located by id so the content and hash describe the live buffer.
func TestExtractSectionRelocatesStaleRange(t *testing.T) {
	live := "# Title\nintro\nadded line\n## Auth\nold auth\nmore\n## Next\nnext\n"
	st := docState(api.CollabAnchor{ID: "sec-auth", StartLine: 3, EndLine: 5,
		SectionHash: collab.SectionHash([]string{"old auth", "more"})})
	got, err := extractSection(st, live, "sec-auth")
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "old auth\nmore" || got.StartLine != 4 || got.EndLine != 6 {
		t.Errorf("section = %+v", got)
	}
}

func TestExtractSectionErrors(t *testing.T) {
	if _, err := extractSection(docState(), sectionDoc, "nope"); err == nil || !strings.Contains(err.Error(), "unknown section") {
		t.Errorf("unknown err = %v", err)
	}
	st := docState(api.CollabAnchor{ID: "gone", StartLine: 50, EndLine: 60, SectionHash: "x"})
	if _, err := extractSection(st, sectionDoc, "gone"); err == nil || !strings.Contains(err.Error(), "no longer") {
		t.Errorf("gone err = %v", err)
	}
	// Cached offsets still fit in the buffer, but the section was renamed/removed
	// and the cached hash no longer matches — must fail as stale, not return unrelated text.
	renamed := "# Title\nintro\n## Renamed\nunrelated\n"
	stStale := docState(api.CollabAnchor{ID: "sec-auth", StartLine: 2, EndLine: 4, SectionHash: "oldhash"})
	if _, err := extractSection(stStale, renamed, "sec-auth"); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Errorf("stale-in-bounds err = %v, want stale error", err)
	}
}

func TestExtractSectionIncludesAppendedLines(t *testing.T) {
	// User appended a line to ## Auth after the last anchor sync; the cached
	// slice [3,5) still hashes identically to the old body, but live bounds [3,6)
	// must be returned so the agent sees the full section and matching hash.
	live := "# Title\nintro\n## Auth\nold auth\nmore\nappended line\n## Next\nnext\n"
	st := docState(api.CollabAnchor{
		ID: "sec-auth", StartLine: 3, EndLine: 5,
		SectionHash: collab.SectionHash([]string{"old auth", "more"}),
	})
	got, err := extractSection(st, live, "sec-auth")
	if err != nil {
		t.Fatal(err)
	}
	wantBody := "old auth\nmore\nappended line"
	if got.Content != wantBody || got.StartLine != 3 || got.EndLine != 6 ||
		got.SectionHash != collab.SectionHash([]string{"old auth", "more", "appended line"}) {
		t.Errorf("section = %+v", got)
	}
}

func TestOutlineOfListsPendingOnly(t *testing.T) {
	st := docState(api.CollabAnchor{ID: "a", OwnerSessionID: "s1", State: api.CollabStateWorking})
	st.Proposals = []api.CollabProposal{
		{ProposalID: "p1", SectionID: "a", Status: api.ProposalStatusPending},
		{ProposalID: "p2", SectionID: "a", Status: api.ProposalStatusAccepted},
	}
	out := outlineOf(st)
	if len(out.Sections) != 1 || out.Sections[0].Owner != "s1" || out.Sections[0].State != api.CollabStateWorking {
		t.Errorf("sections = %+v", out.Sections)
	}
	if len(out.PendingProposals) != 1 || out.PendingProposals[0].ProposalID != "p1" {
		t.Errorf("pending = %+v", out.PendingProposals)
	}
}

func TestWriteSectionSummary(t *testing.T) {
	tests := []struct {
		name string
		res  api.CollabWriteSectionResult
		want string
	}{
		{"applied", api.CollabWriteSectionResult{Applied: true, SectionHash: "h"}, "applied to the live buffer (new section_hash h)"},
		{"staged", api.CollabWriteSectionResult{Staged: true, ProposalID: "p1"}, "staged as proposal p1 for the user to accept or reject"},
		{"staged fallback", api.CollabWriteSectionResult{Staged: true, ProposalID: "p1", Reason: "conflict"}, "staged as proposal p1 for the user to accept or reject (conflict)"},
		{"refused", api.CollabWriteSectionResult{Reason: "leased"}, "not written: leased"},
		{"bare", api.CollabWriteSectionResult{}, "not written"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := writeSectionSummary(tc.res); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

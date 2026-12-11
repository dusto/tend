package client

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/internal/rpc"
)

// recorder is an Emitter that records published events.
type recorder struct {
	mu  sync.Mutex
	evs []api.Event
}

func (r *recorder) Publish(ev api.Event) (api.Event, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evs = append(r.evs, ev)
	return ev, nil
}

// snapshots decodes the surfaces payload of every recorded event, in order.
func (r *recorder) snapshots(t *testing.T) []map[string][]string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string][]string
	for _, ev := range r.evs {
		if ev.Type != api.EventTypeClientSurfacesUpdated || ev.Scope != api.ScopeWorkspace {
			t.Fatalf("unexpected event %+v", ev)
		}
		var p api.ClientSurfacesUpdatedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			t.Fatalf("payload: %v", err)
		}
		out = append(out, p.Surfaces)
	}
	return out
}

func TestNormalizeSurfaces(t *testing.T) {
	tests := []struct {
		name    string
		in      []string
		want    []string
		wantErr bool
	}{
		{name: "nil", in: nil, want: nil},
		{name: "trim dedupe sort", in: []string{" chat ", "approvals", "chat"}, want: []string{"approvals", "chat"}},
		{name: "dash and digits", in: []string{"status-bar_2"}, want: []string{"status-bar_2"}},
		{name: "empty", in: []string{"  "}, wantErr: true},
		{name: "uppercase", in: []string{"Chat"}, wantErr: true},
		{name: "leading digit", in: []string{"1chat"}, wantErr: true},
		{name: "space inside", in: []string{"a b"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeSurfaces(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRegistryActiveSurfacesScopedAndSorted(t *testing.T) {
	r := NewRegistry()
	r.Register("b", Capabilities{Role: api.RoleObserver, Surfaces: []string{"approvals", "chat"}, WorkspaceID: "ws1"}, nil)
	r.Register("a", Capabilities{Role: api.RoleObserver, Surfaces: []string{"approvals"}, WorkspaceID: "ws1"}, nil)
	r.Register("c", Capabilities{Role: api.RoleObserver, Surfaces: []string{"statusbar"}, WorkspaceID: "ws2"}, nil)

	want := map[string][]string{"approvals": {"a", "b"}, "chat": {"b"}}
	if got := r.ActiveSurfaces("ws1"); !reflect.DeepEqual(got, want) {
		t.Errorf("ws1 = %v, want %v", got, want)
	}
	if got := r.ActiveSurfaces("ws2"); !reflect.DeepEqual(got, map[string][]string{"statusbar": {"c"}}) {
		t.Errorf("ws2 = %v", got)
	}
	if got := r.ActiveSurfaces(""); len(got) != 0 {
		t.Errorf("empty workspace = %v, want none", got)
	}
}

func TestRegistryPublishesOnRegisterUpdateAndDisconnect(t *testing.T) {
	rec := &recorder{}
	r := NewRegistry(WithEmitter(rec))

	// A client without surfaces changes nothing: no event.
	r.Register("nvim", Capabilities{Role: api.RoleEditor, WorkspaceID: "ws1"}, nil)
	if got := rec.snapshots(t); len(got) != 0 {
		t.Fatalf("events after surfaceless register = %v", got)
	}

	// Registering a surface announces it.
	r.Register("tui", Capabilities{Role: api.RoleObserver, Surfaces: []string{"approvals"}, WorkspaceID: "ws1"}, nil)
	// Re-registering identical surfaces is not a change.
	r.Register("tui", Capabilities{Role: api.RoleObserver, Surfaces: []string{"approvals"}, WorkspaceID: "ws1"}, nil)
	// Updating the surface set announces the new snapshot.
	tui := r.Register("tui", Capabilities{Role: api.RoleObserver, Surfaces: []string{"approvals", "chat"}, WorkspaceID: "ws1"}, nil)
	// Disconnect removes its surfaces: peers see an empty snapshot.
	if !r.RemoveIf("tui", tui) {
		t.Fatal("RemoveIf = false")
	}
	// Removing a client with no surfaces announces nothing.
	r.Remove("nvim")

	want := []map[string][]string{
		{"approvals": {"tui"}},
		{"approvals": {"tui"}, "chat": {"tui"}},
		{},
	}
	if got := rec.snapshots(t); !reflect.DeepEqual(got, want) {
		t.Errorf("snapshots = %v, want %v", got, want)
	}
	if rec.evs[0].StreamID != api.WorkspaceStream("ws1") {
		t.Errorf("stream = %q", rec.evs[0].StreamID)
	}
}

func TestRegistryMovingWorkspaceAnnouncesBoth(t *testing.T) {
	rec := &recorder{}
	r := NewRegistry(WithEmitter(rec))
	r.Register("tui", Capabilities{Surfaces: []string{"chat"}, WorkspaceID: "ws1"}, nil)
	r.Register("tui", Capabilities{Surfaces: []string{"chat"}, WorkspaceID: "ws2"}, nil)

	streams := map[api.StreamID][]string{}
	for i, ev := range rec.evs {
		for k := range rec.snapshots(t)[i] {
			streams[ev.StreamID] = append(streams[ev.StreamID], k)
		}
	}
	// ws1: announced then cleared; ws2: announced.
	if len(rec.evs) != 3 || len(streams[api.WorkspaceStream("ws1")]) != 1 || len(streams[api.WorkspaceStream("ws2")]) != 1 {
		t.Errorf("events = %+v", rec.evs)
	}
}

func TestRemoveIfStaleDoesNotPublish(t *testing.T) {
	rec := &recorder{}
	r := NewRegistry(WithEmitter(rec))
	old := r.Register("tui", Capabilities{Surfaces: []string{"chat"}, WorkspaceID: "ws1"}, nil)
	r.Register("tui", Capabilities{Surfaces: []string{"chat"}, WorkspaceID: "ws1"}, nil)
	if r.RemoveIf("tui", old) {
		t.Fatal("stale RemoveIf removed the live entry")
	}
	if got := rec.snapshots(t); len(got) != 1 {
		t.Errorf("events = %v, want only the initial announce", got)
	}
}

func TestConnRegisterSurfacesSnapshotAndEvents(t *testing.T) {
	rec := &recorder{}
	r := NewRegistry(WithEmitter(rec))
	ctx := context.Background()

	other, _ := newConn(t, r)
	if _, err := other.register(ctx, api.ClientRegisterParams{
		ClientID: "kitty-approvals", Role: api.RoleObserver, PromptCapable: true,
		Surfaces: []string{" approvals ", "approvals"}, WorkspaceID: "ws1",
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	nvim, _ := newConn(t, r)
	res, err := nvim.register(ctx, api.ClientRegisterParams{ClientID: "nvim", Role: api.RoleEditor, WorkspaceID: "ws1"})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	want := map[string][]string{"approvals": {"kitty-approvals"}}
	if !reflect.DeepEqual(res.ActiveSurfaces, want) {
		t.Errorf("active_surfaces = %v, want %v", res.ActiveSurfaces, want)
	}

	// The owning connection ending clears the surface for the others.
	if !other.Close() {
		t.Fatal("Close = false for live owner")
	}
	got := rec.snapshots(t)
	if len(got) != 2 || !reflect.DeepEqual(got[0], want) || len(got[1]) != 0 {
		t.Errorf("snapshots = %v", got)
	}
}

func TestConnRegisterBackwardCompatible(t *testing.T) {
	rec := &recorder{}
	c, _ := newConn(t, NewRegistry(WithEmitter(rec)))
	res, err := c.register(context.Background(), api.ClientRegisterParams{ClientID: "old", Role: api.RoleObserver})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if res.ClientID != "old" || res.ActiveSurfaces != nil {
		t.Errorf("result = %+v", res)
	}
	b, _ := json.Marshal(res)
	if strings.Contains(string(b), "active_surfaces") {
		t.Errorf("active_surfaces should be omitted: %s", b)
	}
	if len(rec.evs) != 0 {
		t.Errorf("events = %v, want none", rec.evs)
	}
}

func TestConnRegisterSurfaceValidation(t *testing.T) {
	tests := []struct {
		name string
		p    api.ClientRegisterParams
	}{
		{"bad name", api.ClientRegisterParams{ClientID: "c", Role: api.RoleObserver, Surfaces: []string{"Bad Name"}, WorkspaceID: "ws"}},
		{"empty name", api.ClientRegisterParams{ClientID: "c", Role: api.RoleObserver, Surfaces: []string{""}, WorkspaceID: "ws"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRegistry()
			c, _ := newConn(t, r)
			_, err := c.register(context.Background(), tt.p)
			var re *rpc.Error
			if !errors.As(err, &re) || re.Code != rpc.CodeInvalidParams {
				t.Fatalf("err = %v, want invalid params", err)
			}
			if _, ok := r.Get("c"); ok {
				t.Error("rejected registration must not register the client")
			}
		})
	}
}

func TestConnReregisterNewIDReleasesOldSurfaces(t *testing.T) {
	rec := &recorder{}
	c, _ := newConn(t, NewRegistry(WithEmitter(rec)))
	ctx := context.Background()
	if _, err := c.register(ctx, api.ClientRegisterParams{ClientID: "a", Role: api.RoleObserver, Surfaces: []string{"chat"}, WorkspaceID: "ws"}); err != nil {
		t.Fatal(err)
	}
	res, err := c.register(ctx, api.ClientRegisterParams{ClientID: "b", Role: api.RoleObserver, Surfaces: []string{"chat"}, WorkspaceID: "ws"})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string][]string{"chat": {"b"}}; !reflect.DeepEqual(res.ActiveSurfaces, want) {
		t.Errorf("active = %v, want %v", res.ActiveSurfaces, want)
	}
}

// tailRecorder is a recorder that also reports a stream tail.
type tailRecorder struct{ recorder }

func (r *tailRecorder) HighWater(api.StreamID) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return uint64(len(r.evs))
}

func TestConnRegisterGlobalSurfacesWithoutWorkspace(t *testing.T) {
	rec := &recorder{}
	r := NewRegistry(WithEmitter(rec))
	ctx := context.Background()

	// A workspace-scoped editor makes ws1 known.
	nvim, _ := newConn(t, r)
	if _, err := nvim.register(ctx, api.ClientRegisterParams{ClientID: "nvim", Role: api.RoleEditor, WorkspaceID: "ws1"}); err != nil {
		t.Fatal(err)
	}

	// A global client (no workspace_id) is accepted and announced on ws1.
	g, _ := newConn(t, r)
	res, err := g.register(ctx, api.ClientRegisterParams{ClientID: "kitty", Role: api.RoleObserver, Surfaces: []string{"statusbar"}})
	if err != nil {
		t.Fatalf("global register rejected: %v", err)
	}
	if res.ActiveSurfaces != nil {
		t.Errorf("no workspace requested, got snapshot %v", res.ActiveSurfaces)
	}
	if got := rec.snapshots(t); len(got) != 1 || !reflect.DeepEqual(got[0], map[string][]string{"statusbar": {"kitty"}}) {
		t.Fatalf("snapshots after register = %v", got)
	}

	// It merges into every workspace's snapshot, alongside scoped owners.
	tui, _ := newConn(t, r)
	if _, err := tui.register(ctx, api.ClientRegisterParams{ClientID: "tui", Role: api.RoleObserver, Surfaces: []string{"statusbar"}, WorkspaceID: "ws1"}); err != nil {
		t.Fatal(err)
	}
	res, err = nvim.register(ctx, api.ClientRegisterParams{ClientID: "nvim", Role: api.RoleEditor, WorkspaceID: "ws1"})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string][]string{"statusbar": {"kitty", "tui"}}; !reflect.DeepEqual(res.ActiveSurfaces, want) {
		t.Errorf("ws1 snapshot = %v, want %v", res.ActiveSurfaces, want)
	}
	if got := r.ActiveSurfaces("ws-other"); !reflect.DeepEqual(got, map[string][]string{"statusbar": {"kitty"}}) {
		t.Errorf("other workspace = %v, want only the global owner", got)
	}

	// Disconnect announces the removal on ws1.
	n := len(rec.evs)
	if !g.Close() {
		t.Fatal("Close = false")
	}
	snaps := rec.snapshots(t)
	if len(snaps) != n+1 || !reflect.DeepEqual(snaps[n], map[string][]string{"statusbar": {"tui"}}) {
		t.Errorf("snapshots after disconnect = %v", snaps)
	}
}

func TestGlobalSurfacesAnnouncedOnProvidedWorkspaces(t *testing.T) {
	rec := &recorder{}
	r := NewRegistry(WithEmitter(rec), WithWorkspaces(func() []api.WorkspaceID { return []api.WorkspaceID{"a", "b"} }))
	r.Register("kitty", Capabilities{Surfaces: []string{"chat"}}, nil)
	streams := map[api.StreamID]bool{}
	for _, ev := range rec.evs {
		streams[ev.StreamID] = true
	}
	if len(rec.evs) != 2 || !streams[api.WorkspaceStream("a")] || !streams[api.WorkspaceStream("b")] {
		t.Errorf("events = %+v", rec.evs)
	}
}

func TestRegisterResultCarriesStreamTailSeq(t *testing.T) {
	rec := &tailRecorder{}
	r := NewRegistry(WithEmitter(rec))
	ctx := context.Background()
	a, _ := newConn(t, r)
	if _, err := a.register(ctx, api.ClientRegisterParams{ClientID: "a", Role: api.RoleObserver, Surfaces: []string{"chat"}, WorkspaceID: "ws"}); err != nil {
		t.Fatal(err)
	}
	b, _ := newConn(t, r)
	res, err := b.register(ctx, api.ClientRegisterParams{ClientID: "b", Role: api.RoleObserver, WorkspaceID: "ws"})
	if err != nil {
		t.Fatal(err)
	}
	if res.ActiveSurfacesSeq != 1 || !reflect.DeepEqual(res.ActiveSurfaces, map[string][]string{"chat": {"a"}}) {
		t.Errorf("result = %+v, want seq 1 matching the snapshot", res)
	}
	// Without a workspace there is no cursor.
	c, _ := newConn(t, r)
	res, _ = c.register(ctx, api.ClientRegisterParams{ClientID: "c", Role: api.RoleObserver})
	if res.ActiveSurfacesSeq != 0 {
		t.Errorf("seq = %d without workspace", res.ActiveSurfacesSeq)
	}
}

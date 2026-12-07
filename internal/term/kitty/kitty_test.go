package kitty

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// fakeRunner scripts command output by the joined argv (minus the binary) and
// records every call. Unscripted commands fail.
type fakeRunner struct {
	out   map[string]string
	err   map[string]error
	calls []string
	// launchErr, when set, fails every `launch` (non-help) call; otherwise they
	// succeed.
	launchErr error
}

func newFake() *fakeRunner {
	return &fakeRunner{out: map[string]string{}, err: map[string]error{}}
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	key := strings.Join(args, " ")
	f.calls = append(f.calls, name+" "+key)
	if len(args) > 1 && args[1] == "launch" || len(args) > 3 && args[3] == "launch" {
		if !strings.HasSuffix(key, "--help") {
			return []byte("1\n"), f.launchErr
		}
	}
	if err, ok := f.err[key]; ok {
		return nil, err
	}
	out, ok := f.out[key]
	if !ok {
		return nil, fmt.Errorf("unscripted command %q", key)
	}
	return []byte(out), nil
}

// launched returns the recorded `@ launch ...` calls (excluding --help probes).
func (f *fakeRunner) launched() []string {
	var out []string
	for _, c := range f.calls {
		if strings.Contains(c, " launch ") && !strings.HasSuffix(c, "--help") {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeRunner) called(sub string) bool {
	for _, c := range f.calls {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

const (
	stableHelp  = "--type\n  --dock-edge [=bottom]\n  --dock-size [=1]\n  --dock-skip-focus [=no]\n"
	nightlyHelp = "--type\n  --dock-spec\n  --float-spec\n"
)

func kittyEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func opts(env map[string]string, files ...string) DetectOptions {
	return DetectOptions{
		Getenv:   kittyEnv(env),
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		FileExists: func(p string) bool {
			for _, f := range files {
				if f == p {
					return true
				}
			}
			return false
		},
	}
}

func scriptedKitty(help string, withFloat bool) *fakeRunner {
	f := newFake()
	f.out["--version"] = "kitten 0.51.1 created by Kovid Goyal\n"
	f.out["@ ls"] = "[]"
	f.out["@ launch --help"] = help
	if withFloat {
		f.out["@ set-float-spec --help"] = "Usage: kitten @ set-float-spec"
	}
	return f
}

func TestDetect(t *testing.T) {
	inKitty := map[string]string{"KITTY_WINDOW_ID": "1"}
	tests := []struct {
		name         string
		env          map[string]string
		to           string
		runner       *fakeRunner
		wantMode     Mode
		wantDocks    bool
		wantDockSpec bool
		wantFloats   bool
		wantHint     string
	}{
		{
			name: "not in kitty", env: map[string]string{}, runner: newFake(),
			wantMode: ModeNone, wantHint: "Not running inside Kitty",
		},
		{
			name: "no kitten binary", env: inKitty, runner: newFake(),
			wantMode: ModeNone, wantHint: "kitten binary",
		},
		{
			name: "stable", env: inKitty, runner: scriptedKitty(stableHelp, false),
			wantMode: ModeStable, wantDocks: true,
		},
		{
			name: "nightly", env: inKitty, runner: scriptedKitty(nightlyHelp, true),
			wantMode: ModeNightly, wantDocks: true, wantDockSpec: true, wantFloats: true,
		},
		{
			name: "float-spec without set-float-spec stays dock-only nightly",
			env:  inKitty, runner: scriptedKitty(nightlyHelp, false),
			wantMode: ModeNightly, wantDocks: true, wantDockSpec: true,
		},
		{
			name: "no docks at all", env: inKitty, runner: scriptedKitty("--type\n", false),
			wantMode: ModeNone, wantHint: "no dock support",
		},
		{
			name: "remote control off", env: inKitty,
			runner: func() *fakeRunner {
				f := scriptedKitty(stableHelp, false)
				f.err["@ ls"] = errors.New("remote control is disabled")
				return f
			}(),
			wantMode: ModeNone, wantHint: "allow_remote_control",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var files []string
			if tt.name != "no kitten binary" {
				files = []string{"/opt/kitty/bin/kitten"}
			}
			env := map[string]string{"KITTY_INSTALLATION_DIR": "/opt/kitty/lib/kitty"}
			for k, v := range tt.env {
				env[k] = v
			}
			if len(tt.env) == 0 {
				env = tt.env
			}
			caps := Detect(context.Background(), tt.runner, opts(env, files...))
			if caps.Mode != tt.wantMode || caps.Docks != tt.wantDocks || caps.DockSpec != tt.wantDockSpec || caps.Floats != tt.wantFloats {
				t.Errorf("caps = %+v", caps)
			}
			if tt.wantMode == ModeNone {
				if !strings.Contains(caps.Hint, tt.wantHint) || !strings.Contains(caps.Hint, "standalone") {
					t.Errorf("hint = %q, want %q plus standalone fallback advice", caps.Hint, tt.wantHint)
				}
			} else if caps.Hint != "" || caps.Kitten != "/opt/kitty/bin/kitten" || caps.Version == "" {
				t.Errorf("caps = %+v", caps)
			}
		})
	}
}

func TestDetectExplicitSocketCountsAsKitty(t *testing.T) {
	f := scriptedKitty(stableHelp, false)
	f.out["@ --to unix:/tmp/k ls"] = "[]"
	f.out["@ --to unix:/tmp/k launch --help"] = stableHelp
	o := opts(map[string]string{}, "/usr/bin/kitten")
	o.To = "unix:/tmp/k"
	o.LookPath = func(n string) (string, error) {
		if n == "kitten" {
			return "/usr/bin/kitten", nil
		}
		return "", errors.New("no")
	}
	caps := Detect(context.Background(), f, o)
	if caps.Mode != ModeStable || caps.To != "unix:/tmp/k" || caps.Kitten != "/usr/bin/kitten" {
		t.Errorf("caps = %+v", caps)
	}
}

func TestLocateKittenPreference(t *testing.T) {
	lookPath := func(n string) (string, error) {
		switch n {
		case "kitty":
			return "/usr/local/bin/kitty", nil
		case "kitten":
			return "/usr/bin/kitten", nil
		}
		return "", errors.New("no")
	}
	exists := func(set ...string) func(string) bool {
		return func(p string) bool {
			for _, s := range set {
				if s == p {
					return true
				}
			}
			return false
		}
	}
	tests := []struct {
		name  string
		env   map[string]string
		files []string
		want  string
	}{
		{"installation dir wins", map[string]string{"KITTY_INSTALLATION_DIR": "/app/lib/kitty"},
			[]string{"/app/bin/kitten", "/usr/local/bin/kitten"}, "/app/bin/kitten"},
		{"sibling of kitty", map[string]string{}, []string{"/usr/local/bin/kitten"}, "/usr/local/bin/kitten"},
		{"PATH fallback", map[string]string{}, nil, "/usr/bin/kitten"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := locateKitten(DetectOptions{Getenv: kittyEnv(tt.env), LookPath: lookPath, FileExists: exists(tt.files...)})
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseRole(t *testing.T) {
	if r, err := ParseRole(" chat "); err != nil || r != RoleChat {
		t.Errorf("ParseRole = %q, %v", r, err)
	}
	if _, err := ParseRole("bogus"); err == nil || !strings.Contains(err.Error(), "statusbar") {
		t.Errorf("err = %v, want role list", err)
	}
}

func TestLaunchArgsGeneration(t *testing.T) {
	cmd := []string{"/bin/tend", "statusbar"}
	panels := DefaultPanels()
	stable := Capabilities{Mode: ModeStable, Docks: true}
	nightly := Capabilities{Mode: ModeNightly, Docks: true, DockSpec: true, Floats: true}
	tests := []struct {
		name    string
		panel   Role
		caps    Capabilities
		visible bool
		quiet   bool
		want    []string
		wantOK  bool
	}{
		{
			name: "stable statusbar dock flags", panel: RoleStatusbar, caps: stable, quiet: true, wantOK: true,
			want: []string{"launch", "--type=os-window-dock", "--dock-edge=bottom", "--dock-size=1", "--dock-skip-focus=yes",
				"--var", "tend_role=statusbar", "--title", "tend statusbar", "--keep-focus", "/bin/tend", "statusbar"},
		},
		{
			name: "stable roster focusable dock", panel: RoleRoster, caps: stable, wantOK: true,
			want: []string{"launch", "--type=tab-dock", "--dock-edge=right", "--dock-size=28%",
				"--var", "tend_role=roster", "--title", "tend roster", "/bin/tend", "statusbar"},
		},
		{
			name: "nightly statusbar dock-spec", panel: RoleStatusbar, caps: nightly, quiet: true, wantOK: true,
			want: []string{"launch", "--type=os-window-dock", "--dock-spec", "edge=bottom size=1 focusable=no",
				"--var", "tend_role=statusbar", "--title", "tend statusbar", "--keep-focus", "/bin/tend", "statusbar"},
		},
		{
			name: "nightly roster dock-spec focusable", panel: RoleRoster, caps: nightly, wantOK: true,
			want: []string{"launch", "--type=tab-dock", "--dock-spec", "edge=right size=28% focusable=yes",
				"--var", "tend_role=roster", "--title", "tend roster", "/bin/tend", "statusbar"},
		},
		{
			name: "nightly approvals float hidden", panel: RoleApprovals, caps: nightly, quiet: true, wantOK: true,
			want: []string{"launch", "--type=float-os-window", "--float-spec",
				"size=75%x65% anchor=center border-radius=8px shadow=12px hidden=yes",
				"--var", "tend_role=approvals", "--title", "tend approvals", "--keep-focus", "/bin/tend", "statusbar"},
		},
		{
			name: "nightly chat float visible", panel: RoleChat, caps: nightly, visible: true, wantOK: true,
			want: []string{"launch", "--type=float-os-window", "--float-spec",
				"size=90%x45% anchor=top border-radius=8px shadow=12px hidden=no",
				"--var", "tend_role=chat", "--title", "tend chat", "/bin/tend", "statusbar"},
		},
		{
			name: "stable popup degrades to overlay", panel: RoleChat, caps: stable, visible: true, wantOK: true,
			want: []string{"launch", "--type=overlay", "--var", "tend_role=chat", "--title", "tend chat", "/bin/tend", "statusbar"},
		},
		{name: "no docks cannot host", panel: RoleStatusbar, caps: Capabilities{Mode: ModeNone}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := panels[tt.panel].launchArgs(tt.caps, cmd, tt.visible, tt.quiet)
			if ok != tt.wantOK || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %q ok=%v\nwant %q ok=%v", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestFloatSpecAllFields(t *testing.T) {
	f := FloatSpec{Size: "44x4", Anchor: "top-right", Offset: "-1,1", Opacity: "0.92", Focusable: "no", TitleBar: "no",
		BorderStyle: "solid", BorderWidth: "2", BorderRadius: "4px", Shadow: "8px", Modal: "no"}
	want := "size=44x4 anchor=top-right offset=-1,1 opacity=0.92 focusable=no title-bar=no border-style=solid border-width=2 border-radius=4px shadow=8px modal=no hidden=yes"
	if got := f.spec(true); got != want {
		t.Errorf("spec = %q", got)
	}
}

func testManager(f *fakeRunner, caps Capabilities) *Manager {
	caps.Kitten = "/k/kitten"
	return NewManager(f, caps, func(p Panel) []string { return []string{"/bin/tend", p.Subcommand} }, nil)
}

// lsJSON renders a `kitten @ ls` payload with one window per role (ids 10+).
func lsJSON(roles ...Role) string {
	var ws []string
	for i, r := range roles {
		ws = append(ws, fmt.Sprintf(`{"id": %d, "user_vars": {"tend_role": %q}}`, 10+i, r))
	}
	ws = append(ws, `{"id": 99, "user_vars": {}}`)
	return `[{"tabs": [{"windows": [` + strings.Join(ws, ",") + `]}]}]`
}

var nightlyCaps = Capabilities{Mode: ModeNightly, Docks: true, DockSpec: true, Floats: true}

func TestUpLaunchesAndIsIdempotent(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON()
	m := testManager(f, nightlyCaps)

	res, err := m.Up(context.Background(), []Role{RoleStatusbar, RoleChat})
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if !reflect.DeepEqual(res.Launched, []Role{RoleStatusbar, RoleChat}) || len(res.Existing) != 0 {
		t.Errorf("result = %+v", res)
	}
	if got := len(f.launched()); got != 2 {
		t.Errorf("launches = %d (%v)", got, f.launched())
	}

	// Now both exist: a second Up launches nothing.
	f2 := newFake()
	f2.out["@ ls"] = lsJSON(RoleStatusbar, RoleChat)
	res, err = testManager(f2, nightlyCaps).Up(context.Background(), []Role{RoleStatusbar, RoleChat})
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if len(res.Launched) != 0 || !reflect.DeepEqual(res.Existing, []Role{RoleStatusbar, RoleChat}) || len(f2.launched()) != 0 {
		t.Errorf("result = %+v, launches = %v", res, f2.launched())
	}
}

func TestUpDeduplicatesRepeatedRoles(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON()
	res, err := testManager(f, nightlyCaps).Up(context.Background(), []Role{RoleStatusbar, RoleStatusbar})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Launched) != 1 || len(res.Existing) != 1 || len(f.launched()) != 1 {
		t.Errorf("result = %+v, launches = %v", res, f.launched())
	}
}

func TestUpStableSkipsPopups(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON()
	m := testManager(f, Capabilities{Mode: ModeStable, Docks: true})
	res, err := m.Up(context.Background(), []Role{RoleStatusbar, RoleApprovals})
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if !reflect.DeepEqual(res.Launched, []Role{RoleStatusbar}) {
		t.Errorf("launched = %v", res.Launched)
	}
	if reason := res.Skipped[RoleApprovals]; !strings.Contains(reason, "nightly") {
		t.Errorf("skipped = %v", res.Skipped)
	}
	if len(f.launched()) != 1 || !strings.Contains(f.launched()[0], "--dock-edge=bottom") {
		t.Errorf("launches = %v", f.launched())
	}
}

func TestUpUnavailable(t *testing.T) {
	f := newFake()
	m := NewManager(f, Capabilities{Mode: ModeNone, Hint: "Not running inside Kitty."}, nil, nil)
	_, err := m.Up(context.Background(), []Role{RoleStatusbar})
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "Not running inside Kitty") {
		t.Errorf("err = %v", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("must not shell out when unavailable: %v", f.calls)
	}
}

func TestUpUnknownRole(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON()
	if _, err := testManager(f, nightlyCaps).Up(context.Background(), []Role{"bogus"}); err == nil {
		t.Error("expected error for unconfigured role")
	}
}

func TestUpLaunchErrorSurfaces(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON()
	f.launchErr = errors.New("boom")
	m := testManager(f, nightlyCaps)
	if _, err := m.Up(context.Background(), []Role{RoleStatusbar}); err == nil || !strings.Contains(err.Error(), "statusbar") {
		t.Errorf("err = %v", err)
	}
}

func TestToggleNightlyFloat(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON(RoleChat)
	f.out["@ set-float-spec --match id:10 hidden=toggle"] = ""
	act, err := testManager(f, nightlyCaps).Toggle(context.Background(), RoleChat)
	if err != nil || act != ActionToggled {
		t.Fatalf("Toggle = %v, %v", act, err)
	}
	if len(f.launched()) != 0 {
		t.Errorf("must not relaunch a running float: %v", f.launched())
	}
}

func TestToggleLaunchesWhenNotRunning(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON()
	act, err := testManager(f, nightlyCaps).Toggle(context.Background(), RoleChat)
	if err != nil || act != ActionLaunched {
		t.Fatalf("Toggle = %v, %v", act, err)
	}
	l := f.launched()
	if len(l) != 1 || !strings.Contains(l[0], "hidden=no") || strings.Contains(l[0], "--keep-focus") {
		t.Errorf("launch = %v, want a visible, focus-taking float", l)
	}
}

func TestToggleStable(t *testing.T) {
	stable := Capabilities{Mode: ModeStable, Docks: true}

	// Not running: launch an overlay.
	f := newFake()
	f.out["@ ls"] = lsJSON()
	if act, err := testManager(f, stable).Toggle(context.Background(), RoleApprovals); err != nil || act != ActionLaunched {
		t.Fatalf("Toggle = %v, %v", act, err)
	}
	if l := f.launched(); len(l) != 1 || !strings.Contains(l[0], "--type=overlay") {
		t.Errorf("launch = %v", l)
	}

	// Running: close it (stable has no hidden floats).
	f = newFake()
	f.out["@ ls"] = lsJSON(RoleApprovals)
	f.out["@ close-window --match id:10"] = ""
	act, err := testManager(f, stable).Toggle(context.Background(), RoleApprovals)
	if err != nil || act != ActionClosed {
		t.Errorf("Toggle = %v, %v", act, err)
	}
	if f.called("set-float-spec") {
		t.Error("stable must not use set-float-spec")
	}
}

func TestToggleDockClosesWhenRunning(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON(RoleStatusbar)
	f.out["@ close-window --match id:10"] = ""
	act, err := testManager(f, nightlyCaps).Toggle(context.Background(), RoleStatusbar)
	if err != nil || act != ActionClosed {
		t.Errorf("Toggle = %v, %v", act, err)
	}
}

func TestToggleUnavailable(t *testing.T) {
	m := NewManager(newFake(), Capabilities{Mode: ModeNone, Hint: "x"}, nil, nil)
	if _, err := m.Toggle(context.Background(), RoleChat); !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v", err)
	}
}

func TestToggleExplicitSocket(t *testing.T) {
	f := newFake()
	f.out["@ --to unix:/s ls"] = lsJSON(RoleChat)
	f.out["@ --to unix:/s set-float-spec --match id:10 hidden=toggle"] = ""
	caps := nightlyCaps
	caps.To = "unix:/s"
	if act, err := testManager(f, caps).Toggle(context.Background(), RoleChat); err != nil || act != ActionToggled {
		t.Errorf("Toggle = %v, %v", act, err)
	}
}

func TestDownClosesAllTendWindows(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON(RoleStatusbar, RoleChat, "custom")
	for _, id := range []string{"10", "11", "12"} {
		f.out["@ close-window --match id:"+id] = ""
	}
	closed, err := testManager(f, nightlyCaps).Down(context.Background())
	if err != nil {
		t.Fatalf("Down: %v", err)
	}
	if !reflect.DeepEqual(closed, []Role{"chat", "custom", "statusbar"}) {
		t.Errorf("closed = %v", closed)
	}
}

func TestDownNothingRunning(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON()
	closed, err := testManager(f, nightlyCaps).Down(context.Background())
	if err != nil || len(closed) != 0 {
		t.Errorf("Down = %v, %v", closed, err)
	}
}

func TestStatus(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON(RoleChat, RoleStatusbar)
	st, err := testManager(f, nightlyCaps).Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	want := []Window{{Role: RoleChat, ID: 10}, {Role: RoleStatusbar, ID: 11}}
	if st.Capabilities.Mode != ModeNightly || !reflect.DeepEqual(st.Panels, want) {
		t.Errorf("status = %+v", st)
	}
}

func TestStatusUnavailableReportsHint(t *testing.T) {
	f := newFake()
	m := NewManager(f, Capabilities{Mode: ModeNone, Hint: "Not running inside Kitty."}, nil, nil)
	st, err := m.Status(context.Background())
	if err != nil || st.Panels == nil || len(st.Panels) != 0 || st.Capabilities.Hint == "" {
		t.Errorf("status = %+v, err = %v", st, err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v", f.calls)
	}
}

func TestStatusBadLSOutput(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = "not json"
	if _, err := testManager(f, nightlyCaps).Status(context.Background()); err == nil {
		t.Error("expected parse error")
	}
}

// scopedLS renders an ls payload of two OS windows (1 focused, 2 not); the
// focused one has tabs 1 (unfocused) and 2 (focused). windows maps
// "os/tab" -> role=id pairs.
func scopedLS(entries ...[4]any) string {
	// entry: osID, tabID, role, windowID
	type tab struct {
		id      int
		focused bool
		ws      []string
	}
	// The user's focused tab always exists, even when it holds no tend window.
	oss := map[int]map[int]*tab{1: {2: {id: 2, focused: true}}}
	for _, e := range entries {
		o, tb := e[0].(int), e[1].(int)
		if oss[o] == nil {
			oss[o] = map[int]*tab{}
		}
		if oss[o][tb] == nil {
			oss[o][tb] = &tab{id: tb, focused: o == 1 && tb == 2}
		}
		oss[o][tb].ws = append(oss[o][tb].ws, fmt.Sprintf(`{"id": %d, "user_vars": {"tend_role": %q}}`, e[3], e[2]))
	}
	var osJSON []string
	for _, o := range []int{1, 2} {
		var tabs []string
		for _, id := range []int{1, 2} {
			tb := oss[o][id]
			if tb == nil {
				continue
			}
			tabs = append(tabs, fmt.Sprintf(`{"id": %d, "is_focused": %t, "windows": [%s]}`, tb.id, tb.focused, strings.Join(tb.ws, ",")))
		}
		osJSON = append(osJSON, fmt.Sprintf(`{"id": %d, "is_focused": %t, "tabs": [%s]}`, o, o == 1, strings.Join(tabs, ",")))
	}
	return "[" + strings.Join(osJSON, ",") + "]"
}

func TestRosterScopedToFocusedTab(t *testing.T) {
	// Roster dock lives in tab 1 of the focused OS window; the user is in tab 2.
	f := newFake()
	f.out["@ ls"] = scopedLS([4]any{1, 1, RoleRoster, 20})
	res, err := testManager(f, nightlyCaps).Up(context.Background(), []Role{RoleRoster})
	if err != nil || len(res.Launched) != 1 || len(res.Existing) != 0 {
		t.Fatalf("Up = %+v, %v; a roster in another tab must not block launching", res, err)
	}

	// The roster in the focused tab (2) is found and closed by id.
	f = newFake()
	f.out["@ ls"] = scopedLS([4]any{1, 1, RoleRoster, 20}, [4]any{1, 2, RoleRoster, 21})
	f.out["@ close-window --match id:21"] = ""
	act, err := testManager(f, nightlyCaps).Toggle(context.Background(), RoleRoster)
	if err != nil || act != ActionClosed {
		t.Fatalf("Toggle = %v, %v", act, err)
	}
	if f.called("id:20") {
		t.Error("Toggle must not close the roster in another tab")
	}
}

func TestStatusbarScopedToFocusedOSWindow(t *testing.T) {
	// A statusbar in another OS window does not block this one...
	f := newFake()
	f.out["@ ls"] = scopedLS([4]any{2, 1, RoleStatusbar, 30})
	res, err := testManager(f, nightlyCaps).Up(context.Background(), []Role{RoleStatusbar})
	if err != nil || len(res.Launched) != 1 {
		t.Fatalf("Up = %+v, %v", res, err)
	}
	// ...but one in any tab of the focused OS window counts.
	f = newFake()
	f.out["@ ls"] = scopedLS([4]any{1, 1, RoleStatusbar, 31})
	res, err = testManager(f, nightlyCaps).Up(context.Background(), []Role{RoleStatusbar})
	if err != nil || len(res.Existing) != 1 || len(f.launched()) != 0 {
		t.Fatalf("Up = %+v, %v", res, err)
	}
}

func TestDownClosesAcrossAllOSWindowsAndTabs(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = scopedLS([4]any{1, 1, RoleRoster, 20}, [4]any{2, 1, RoleStatusbar, 30})
	f.out["@ close-window --match id:20"] = ""
	f.out["@ close-window --match id:30"] = ""
	closed, err := testManager(f, nightlyCaps).Down(context.Background())
	if err != nil || len(closed) != 2 {
		t.Fatalf("Down = %v, %v", closed, err)
	}
}

func TestCloseAndToggleMatchExactWindowID(t *testing.T) {
	// "chat" must not hit the "chat-preview" window: only the chat id is used.
	f := newFake()
	f.out["@ ls"] = `[{"tabs":[{"windows":[` +
		`{"id":5,"user_vars":{"tend_role":"chat-preview"}},` +
		`{"id":6,"user_vars":{"tend_role":"chat"}}]}]}]`
	f.out["@ set-float-spec --match id:6 hidden=toggle"] = ""
	act, err := testManager(f, nightlyCaps).Toggle(context.Background(), RoleChat)
	if err != nil || act != ActionToggled {
		t.Fatalf("Toggle = %v, %v", act, err)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "var:") || strings.Contains(c, "id:5") {
			t.Errorf("unexpected match in %q", c)
		}
	}
}

func TestDetectExplicitKittenBin(t *testing.T) {
	f := scriptedKitty(nightlyHelp, true)
	o := opts(map[string]string{"KITTY_WINDOW_ID": "1"})
	o.KittenBin = "/remote/nightly/kitten"
	caps := Detect(context.Background(), f, o)
	if caps.Kitten != "/remote/nightly/kitten" || caps.Mode != ModeNightly {
		t.Errorf("caps = %+v", caps)
	}
	for _, c := range f.calls {
		if !strings.HasPrefix(c, "/remote/nightly/kitten ") {
			t.Errorf("call %q did not use the explicit kitten", c)
		}
	}
}

// An approvals float left hidden would still own the approvals surface and
// suppress tend.nvim's popup, so it is never pre-warmed hidden: Up launches it
// shown (and focus-taking), while chat is still pre-warmed hidden.
func TestUpNightlyNeverPrewarmsApprovalsHidden(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON()
	res, err := testManager(f, nightlyCaps).Up(context.Background(), []Role{RoleChat, RoleApprovals})
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if !reflect.DeepEqual(res.Launched, []Role{RoleChat, RoleApprovals}) {
		t.Fatalf("launched = %v", res.Launched)
	}
	l := f.launched()
	if len(l) != 2 {
		t.Fatalf("launches = %v", l)
	}
	if !strings.Contains(l[0], "tend_role=chat") || !strings.Contains(l[0], "hidden=yes") {
		t.Errorf("chat should be pre-warmed hidden: %s", l[0])
	}
	if !strings.Contains(l[1], "tend_role=approvals") || strings.Contains(l[1], "hidden=yes") ||
		!strings.Contains(l[1], "hidden=no") || strings.Contains(l[1], "--keep-focus") {
		t.Errorf("approvals must be launched shown, never hidden: %s", l[1])
	}
}

// Toggling a running approvals float closes it rather than hiding it, so no
// invisible window keeps claiming the surface.
func TestToggleNightlyApprovalsClosesInsteadOfHiding(t *testing.T) {
	f := newFake()
	f.out["@ ls"] = lsJSON(RoleApprovals)
	f.out["@ close-window --match id:10"] = ""
	act, err := testManager(f, nightlyCaps).Toggle(context.Background(), RoleApprovals)
	if err != nil || act != ActionClosed {
		t.Fatalf("Toggle = %v, %v", act, err)
	}
	if f.called("set-float-spec") {
		t.Error("approvals must not be hidden in place")
	}

	// Not running: launched visible.
	f = newFake()
	f.out["@ ls"] = lsJSON()
	if act, err := testManager(f, nightlyCaps).Toggle(context.Background(), RoleApprovals); err != nil || act != ActionLaunched {
		t.Fatalf("Toggle = %v, %v", act, err)
	}
	if l := f.launched(); len(l) != 1 || !strings.Contains(l[0], "hidden=no") {
		t.Errorf("launch = %v", l)
	}
}

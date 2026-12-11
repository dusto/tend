package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	"github.com/dusto/tend/internal/term/kitty"
)

// fakeKitty scripts kitten output by argv (minus the binary) and records calls.
type fakeKitty struct {
	out   map[string]string
	calls []string
}

func (f *fakeKitty) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	key := strings.Join(args, " ")
	f.calls = append(f.calls, key)
	if out, ok := f.out[key]; ok {
		return []byte(out), nil
	}
	if len(args) > 1 && args[1] == "launch" && !strings.HasSuffix(key, "--help") {
		return nil, nil
	}
	return nil, fmt.Errorf("unscripted: %s", key)
}

func (f *fakeKitty) sawPrefix(p string) string {
	for _, c := range f.calls {
		if strings.HasPrefix(c, p) {
			return c
		}
	}
	return ""
}

const (
	cliNightlyHelp = "--dock-spec --float-spec"
	cliStableHelp  = "--dock-edge --dock-size --dock-skip-focus"
	cliLsEmpty     = `[]`
	cliLsChat      = `[{"tabs":[{"windows":[{"id":7,"user_vars":{"tend_role":"chat"}}]}]}]`
)

func newFakeKitty(help, ls string) *fakeKitty {
	f := &fakeKitty{out: map[string]string{
		"--version":                   "kitten 0.51.1",
		"@ ls":                        ls,
		"@ launch --help":             help,
		"@ set-float-spec --help":     "usage",
		"@ close-window --match id:7": "",
		"@ set-float-spec --match id:7 hidden=toggle": "",
	}}
	return f
}

// runKitty runs `tend kitty <args>` against the fake and returns its output.
func runKitty(t *testing.T, f *fakeKitty, env map[string]string, args ...string) (string, error) {
	t.Helper()
	return runKittyRoot(t, f, env, nil, args...)
}

// runKittyRoot is runKitty with extra arguments (root flags) before `kitty`.
func runKittyRoot(t *testing.T, f *fakeKitty, env map[string]string, rootArgs []string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	deps := &kittyDeps{
		runner:  f,
		tendBin: "/bin/tend",
		out:     &out,
		detect: kitty.DetectOptions{
			Getenv:     func(k string) string { return env[k] },
			LookPath:   func(string) (string, error) { return "/k/kitten", nil },
			FileExists: func(string) bool { return false },
		},
	}
	root := &cli.Command{
		Name:     "tend",
		Flags:    []cli.Flag{&cli.StringFlag{Name: "socket"}},
		Commands: []*cli.Command{kittyCommand(deps)},
	}
	err := root.Run(context.Background(), append(append([]string{"tend"}, rootArgs...), append([]string{"kitty"}, args...)...))
	return out.String(), err
}

var inKitty = map[string]string{"KITTY_WINDOW_ID": "1"}

func TestKittyStatusText(t *testing.T) {
	f := newFakeKitty(cliNightlyHelp, cliLsChat)
	out, err := runKitty(t, f, inKitty, "status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, want := range []string{"kitty: nightly", "docks: yes, floats: yes", "chat", "window 7"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestKittyStatusJSON(t *testing.T) {
	f := newFakeKitty(cliStableHelp, cliLsEmpty)
	out, err := runKitty(t, f, inKitty, "status", "--json")
	if err != nil {
		t.Fatalf("status --json: %v", err)
	}
	var st kitty.Status
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if st.Capabilities.Mode != kitty.ModeStable || len(st.Panels) != 0 {
		t.Errorf("status = %+v", st)
	}
}

func TestKittyStatusOutsideKittyIsGraceful(t *testing.T) {
	f := newFakeKitty(cliNightlyHelp, cliLsEmpty)
	out, err := runKitty(t, f, map[string]string{}, "status")
	if err != nil {
		t.Fatalf("status outside kitty should not error: %v", err)
	}
	if !strings.Contains(out, "unavailable") || !strings.Contains(out, "standalone") {
		t.Errorf("output = %q", out)
	}
	if len(f.calls) != 0 {
		t.Errorf("must not shell out outside Kitty: %v", f.calls)
	}
}

func TestKittyToSocketFlag(t *testing.T) {
	f := &fakeKitty{out: map[string]string{
		"--version":                        "kitten 0.51.1",
		"@ --to unix:/tmp/k ls":            cliLsEmpty,
		"@ --to unix:/tmp/k launch --help": cliStableHelp,
	}}
	out, err := runKitty(t, f, map[string]string{}, "status", "--to", "unix:/tmp/k")
	if err != nil || !strings.Contains(out, "kitty: stable") {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestKittyUpDefaultsAndForwardsFlags(t *testing.T) {
	f := newFakeKitty(cliNightlyHelp, cliLsEmpty)
	out, err := runKitty(t, f, inKitty, "up", "--socket", "/run/tend.sock", "--workspace", "ws1")
	if err != nil {
		t.Fatalf("up: %v", err)
	}
	if out != "launched statusbar\n" {
		t.Errorf("output = %q", out)
	}
	launch := f.sawPrefix("@ launch --type=os-window-dock")
	if launch == "" {
		t.Fatalf("no dock launch in %v", f.calls)
	}
	if !strings.HasSuffix(launch, "/bin/tend --socket /run/tend.sock statusbar --workspace ws1") {
		t.Errorf("panel command not forwarded: %s", launch)
	}
}

func TestKittyUpRolesFlag(t *testing.T) {
	f := newFakeKitty(cliNightlyHelp, cliLsChat)
	out, err := runKitty(t, f, inKitty, "up", "--roles", "statusbar,chat,chat,roster")
	if err != nil {
		t.Fatalf("up: %v", err)
	}
	for _, want := range []string{"launched statusbar", "already running chat", "launched roster"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "chat"); n != 1 {
		t.Errorf("chat reported %d times, want deduplicated once:\n%s", n, out)
	}
}

func TestKittyUpStableReportsSkippedPopups(t *testing.T) {
	f := newFakeKitty(cliStableHelp, cliLsEmpty)
	out, err := runKitty(t, f, inKitty, "up", "--roles", "statusbar,approvals")
	if err != nil {
		t.Fatalf("up: %v", err)
	}
	if !strings.Contains(out, "launched statusbar") || !strings.Contains(out, "skipped approvals:") {
		t.Errorf("output = %q", out)
	}
}

func TestKittyUpRejectsUnknownRole(t *testing.T) {
	f := newFakeKitty(cliNightlyHelp, cliLsEmpty)
	_, err := runKitty(t, f, inKitty, "up", "--roles", "bogus")
	if err == nil || !strings.Contains(err.Error(), `unknown role "bogus"`) {
		t.Errorf("err = %v", err)
	}
}

func TestKittyUpOutsideKittyErrorsWithHint(t *testing.T) {
	f := newFakeKitty(cliNightlyHelp, cliLsEmpty)
	_, err := runKitty(t, f, map[string]string{}, "up")
	if !errors.Is(err, kitty.ErrUnavailable) || !strings.Contains(err.Error(), "standalone") {
		t.Errorf("err = %v", err)
	}
}

func TestKittyToggle(t *testing.T) {
	// Running nightly float: toggled in place.
	f := newFakeKitty(cliNightlyHelp, cliLsChat)
	out, err := runKitty(t, f, inKitty, "toggle", "chat")
	if err != nil || out != "toggled chat\n" {
		t.Fatalf("toggle = %q, %v", out, err)
	}
	if f.sawPrefix("@ set-float-spec --match id:7 hidden=toggle") == "" {
		t.Errorf("calls = %v", f.calls)
	}

	// Not running: launched visibly with the forwarded command.
	f = newFakeKitty(cliNightlyHelp, cliLsEmpty)
	out, err = runKitty(t, f, inKitty, "toggle", "chat", "--socket", "/s", "--workspace", "w")
	if err != nil || out != "launched chat\n" {
		t.Fatalf("toggle = %q, %v", out, err)
	}
	launch := f.sawPrefix("@ launch --type=float-os-window")
	if !strings.Contains(launch, "hidden=no") || !strings.HasSuffix(launch, "/bin/tend --socket /s chat --workspace w") {
		t.Errorf("launch = %q", launch)
	}
}

func TestKittyToggleArgumentValidation(t *testing.T) {
	f := newFakeKitty(cliNightlyHelp, cliLsEmpty)
	for name, args := range map[string][]string{
		"no role":      {"toggle"},
		"two roles":    {"toggle", "chat", "roster"},
		"unknown role": {"toggle", "bogus"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := runKitty(t, f, inKitty, args...); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestKittyDown(t *testing.T) {
	f := newFakeKitty(cliNightlyHelp, cliLsChat)
	out, err := runKitty(t, f, inKitty, "down")
	if err != nil || out != "closed chat\n" {
		t.Fatalf("down = %q, %v", out, err)
	}

	f = newFakeKitty(cliNightlyHelp, cliLsEmpty)
	out, err = runKitty(t, f, inKitty, "down")
	if err != nil || !strings.Contains(out, "no tend panels running") {
		t.Fatalf("down = %q, %v", out, err)
	}
}

func TestKittyCommandWiredIntoApp(t *testing.T) {
	for _, c := range newApp().Commands {
		if c.Name != "kitty" {
			continue
		}
		var subs []string
		for _, s := range c.Commands {
			subs = append(subs, s.Name)
		}
		if got := strings.Join(subs, ","); got != "status,up,toggle,down" {
			t.Errorf("subcommands = %s", got)
		}
		return
	}
	t.Error("kitty command not registered on the app")
}

func TestKittyUpHonorsRootSocketFlag(t *testing.T) {
	f := newFakeKitty(cliNightlyHelp, cliLsEmpty)
	if _, err := runKittyRoot(t, f, inKitty, []string{"--socket", "/custom.sock"}, "up"); err != nil {
		t.Fatalf("up: %v", err)
	}
	if launch := f.sawPrefix("@ launch --type=os-window-dock"); !strings.HasSuffix(launch, "/bin/tend --socket /custom.sock statusbar") {
		t.Errorf("root --socket not forwarded: %s", launch)
	}

	// An explicit subcommand --socket still wins.
	f = newFakeKitty(cliNightlyHelp, cliLsEmpty)
	if _, err := runKittyRoot(t, f, inKitty, []string{"--socket", "/custom.sock"}, "up", "--socket", "/sub.sock"); err != nil {
		t.Fatalf("up: %v", err)
	}
	if launch := f.sawPrefix("@ launch --type=os-window-dock"); !strings.Contains(launch, "--socket /sub.sock") {
		t.Errorf("subcommand --socket ignored: %s", launch)
	}
}

func TestKittyKittenFlagAndEnv(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		env  string
	}{
		"flag": {args: []string{"status", "--kitten", "/nightly/kitten"}},
		"env":  {args: []string{"status"}, env: "/nightly/kitten"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TEND_KITTEN_BIN", tc.env)
			var bins []string
			f := newFakeKitty(cliNightlyHelp, cliLsEmpty)
			rec := &binRecorder{fakeKitty: f, bins: &bins}
			var out bytes.Buffer
			deps := &kittyDeps{runner: rec, tendBin: "/bin/tend", out: &out, detect: kitty.DetectOptions{
				Getenv:   func(k string) string { return inKitty[k] },
				LookPath: func(string) (string, error) { return "/path/kitten", nil },
			}}
			root := &cli.Command{Name: "tend", Commands: []*cli.Command{kittyCommand(deps)}}
			if err := root.Run(context.Background(), append([]string{"tend", "kitty"}, tc.args...)); err != nil {
				t.Fatal(err)
			}
			if len(bins) == 0 {
				t.Fatal("no kitten calls")
			}
			for _, b := range bins {
				if b != "/nightly/kitten" {
					t.Errorf("used kitten %q, want /nightly/kitten", b)
				}
			}
		})
	}
}

// binRecorder records which kitten binary each call used.
type binRecorder struct {
	*fakeKitty
	bins *[]string
}

func (b *binRecorder) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	*b.bins = append(*b.bins, name)
	return b.fakeKitty.Run(ctx, name, args...)
}

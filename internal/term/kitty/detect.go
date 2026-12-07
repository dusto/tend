package kitty

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Capabilities describes what the detected Kitty supports.
type Capabilities struct {
	Mode Mode `json:"mode"`
	// Version is Kitty's self-reported version, when known.
	Version string `json:"version,omitempty"`
	// Kitten is the resolved kitten binary; empty when none was found.
	Kitten string `json:"kitten,omitempty"`
	// To is the explicit remote-control socket (--to), if one was given.
	To string `json:"to,omitempty"`
	// Docks: os-window-dock / tab-dock / window-dock are available.
	Docks bool `json:"docks"`
	// DockSpec: docks are configured with the unified --dock-spec (nightly)
	// rather than --dock-edge/--dock-size/--dock-skip-focus (stable).
	DockSpec bool `json:"dock_spec"`
	// Floats: float-* windows with --float-spec and `set-float-spec` exist.
	Floats bool `json:"floats"`
	// Hint is an actionable explanation when Mode is ModeNone.
	Hint string `json:"hint,omitempty"`
}

// DetectOptions injects the environment so detection is testable.
type DetectOptions struct {
	// To is an explicit remote-control socket (kitten @ --to), e.g.
	// unix:/tmp/kitty. When empty, kitten uses KITTY_LISTEN_ON / the controlling
	// terminal.
	To string
	// KittenBin is an explicit kitten binary to drive, for when the target Kitty
	// (e.g. a remote nightly reached with To) does not match the kitten that
	// would otherwise be found. It overrides locateKitten's search.
	KittenBin string
	// Getenv defaults to os.Getenv.
	Getenv func(string) string
	// LookPath defaults to exec.LookPath.
	LookPath func(string) (string, error)
	// FileExists defaults to a regular-file stat.
	FileExists func(string) bool
}

func (o DetectOptions) withDefaults() DetectOptions {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.FileExists == nil {
		o.FileExists = func(p string) bool {
			fi, err := os.Stat(p)
			return err == nil && fi.Mode().IsRegular()
		}
	}
	return o
}

// Detect probes the environment and Kitty itself. It never fails: when Kitty
// cannot be driven it returns ModeNone with a Hint describing why and how to
// fall back.
func Detect(ctx context.Context, runner CommandRunner, opts DetectOptions) Capabilities {
	opts = opts.withDefaults()
	caps := Capabilities{Mode: ModeNone, To: opts.To}
	none := func(reason string) Capabilities {
		caps.Hint = reason + " " + fallbackHint
		return caps
	}

	inKitty := opts.Getenv("KITTY_WINDOW_ID") != "" || opts.Getenv("KITTY_LISTEN_ON") != "" || opts.To != ""
	if !inKitty {
		return none("Not running inside Kitty (no KITTY_WINDOW_ID, KITTY_LISTEN_ON or --to).")
	}
	kitten := opts.KittenBin
	if kitten == "" {
		kitten = locateKitten(opts)
	}
	if kitten == "" {
		return none("Could not find the kitten binary (looked in KITTY_INSTALLATION_DIR, next to kitty, and on PATH).")
	}
	caps.Kitten = kitten

	if out, err := runner.Run(ctx, kitten, "--version"); err == nil {
		caps.Version = strings.TrimSpace(string(out))
	}
	if _, err := runner.Run(ctx, kitten, remoteArgs(caps.To, "ls")...); err != nil {
		return none("Kitty remote control is not reachable (" + err.Error() + "); " + remoteControlHint + ".")
	}

	launchHelp, err := runner.Run(ctx, kitten, remoteArgs(caps.To, "launch", "--help")...)
	if err != nil {
		return none("Could not probe `kitten @ launch --help` (" + err.Error() + ").")
	}
	help := string(launchHelp)
	caps.DockSpec = strings.Contains(help, "--dock-spec")
	caps.Docks = caps.DockSpec || strings.Contains(help, "--dock-edge")
	if strings.Contains(help, "--float-spec") {
		_, err := runner.Run(ctx, kitten, remoteArgs(caps.To, "set-float-spec", "--help")...)
		caps.Floats = err == nil
	}
	switch {
	case caps.DockSpec || caps.Floats:
		caps.Mode = ModeNightly
	case caps.Docks:
		caps.Mode = ModeStable
	default:
		return none("This Kitty has no dock support (need >= 0.51.1).")
	}
	return caps
}

// remoteArgs builds `@ [--to X] <sub...>`.
func remoteArgs(to string, sub ...string) []string {
	args := []string{"@"}
	if to != "" {
		args = append(args, "--to", to)
	}
	return append(args, sub...)
}

// locateKitten prefers the kitten shipped with the running Kitty install
// (KITTY_INSTALLATION_DIR), then one next to the kitty binary, then PATH.
func locateKitten(opts DetectOptions) string {
	var candidates []string
	if dir := opts.Getenv("KITTY_INSTALLATION_DIR"); dir != "" {
		// kitty.app layout: <app>/lib/kitty (install dir) and <app>/bin/kitten.
		candidates = append(candidates,
			filepath.Join(dir, "..", "..", "bin", "kitten"),
			filepath.Join(dir, "bin", "kitten"),
			filepath.Join(dir, "kitten"))
	}
	if kittyBin, err := opts.LookPath("kitty"); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(kittyBin), "kitten"))
	}
	for _, c := range candidates {
		if opts.FileExists(c) {
			return filepath.Clean(c)
		}
	}
	if p, err := opts.LookPath("kitten"); err == nil {
		return p
	}
	return ""
}

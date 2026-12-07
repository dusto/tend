// Package kitty drives optional Kitty terminal panels (docks and floating
// popups) for tend's standalone TUIs. Kitty is only a window host: every panel
// is an ordinary `tend <role>` command, so the same TUIs run in any terminal,
// tmux split, or are skipped in favour of tend.nvim's native UI. This package
// is the single place that knows Kitty's remote-control flags, so upstream
// churn between stable and nightly stays localized here.
//
// All Kitty interaction goes through the CommandRunner interface; tests supply
// a fake and never shell out.
package kitty

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// CommandRunner runs an external command and returns its standard output. A
// non-zero exit is reported as an error carrying the command's stderr.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner is the production CommandRunner backed by os/exec. Arguments are
// passed verbatim (never through a shell).
type ExecRunner struct{}

// Run implements CommandRunner.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return out, fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(ee.Stderr)))
		}
		return out, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// Role names a tend panel. It is stored in the Kitty window user variable
// tend_role so a panel is addressable with `--match var:tend_role=<role>`
// without tracking ephemeral window ids.
type Role string

// Panel roles.
const (
	RoleStatusbar Role = "statusbar"
	RoleApprovals Role = "approvals"
	RoleChat      Role = "chat"
	RoleRoster    Role = "roster"
)

// RoleVar is the Kitty user variable that tags tend-managed windows.
const RoleVar = "tend_role"

// AllRoles lists every known role in display order.
var AllRoles = []Role{RoleStatusbar, RoleApprovals, RoleChat, RoleRoster}

// ParseRole validates a role name.
func ParseRole(s string) (Role, error) {
	r := Role(strings.TrimSpace(s))
	for _, known := range AllRoles {
		if r == known {
			return r, nil
		}
	}
	return "", fmt.Errorf("unknown role %q (want one of %s)", s, JoinRoles(AllRoles))
}

// JoinRoles renders roles as a comma-separated list for messages.
func JoinRoles(rs []Role) string {
	names := make([]string, len(rs))
	for i, r := range rs {
		names[i] = string(r)
	}
	return strings.Join(names, ", ")
}

// Mode is the Kitty tier detected at runtime.
type Mode string

// Modes, from least to most capable.
const (
	// ModeNone: not in Kitty, or remote control is unavailable.
	ModeNone Mode = "none"
	// ModeStable: docks via --dock-edge/--dock-size/--dock-skip-focus, no floats.
	ModeStable Mode = "stable"
	// ModeNightly: unified --dock-spec plus float-* windows and set-float-spec.
	ModeNightly Mode = "nightly"
)

// ErrUnavailable means Kitty remote control cannot be used. Its message is an
// actionable hint; tend's standalone TUIs still work in any terminal.
var ErrUnavailable = errors.New("kitty remote control unavailable")

// fallbackHint is appended to every ModeNone explanation.
const fallbackHint = "The tend TUIs (tend statusbar, approvals, chat, roster) still run standalone in any terminal, tmux split, or Neovim :terminal, and tend.nvim keeps its native UI."

// remoteControlHint explains how to enable Kitty remote control.
const remoteControlHint = "enable it in kitty.conf (allow_remote_control socket-only plus listen_on unix:/tmp/kitty) or pass --to <socket>"

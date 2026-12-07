package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	"github.com/dusto/tend/internal/term/kitty"
)

func flagNames(c *cli.Command) []string {
	var names []string
	for _, f := range c.Flags {
		names = append(names, f.Names()...)
	}
	return names
}

// TestTUICommandsRegistered pins the four shells and their flags to what
// `tend kitty` launches (internal/term/kitty/panels.go).
func TestTUICommandsRegistered(t *testing.T) {
	app := newApp()
	want := map[string][]string{
		"statusbar": {"workspace", "w", "once"},
		"approvals": {"workspace", "w", "once"},
		"roster":    {"workspace", "w", "once"},
		"chat":      {"workspace", "w", "session", "s", "provider", "p"},
	}
	for name, flags := range want {
		cmd := app.Command(name)
		if cmd == nil {
			t.Errorf("tend %s is not registered", name)
			continue
		}
		got := flagNames(cmd)
		for _, f := range flags {
			if !slices.Contains(got, f) {
				t.Errorf("tend %s lacks --%s (has %v)", name, f, got)
			}
		}
	}

	// Every panel the Kitty adapter can launch must be a registered subcommand.
	for role, p := range kitty.DefaultPanels() {
		if app.Command(p.Subcommand) == nil {
			t.Errorf("kitty panel %s runs `tend %s`, which is not registered", role, p.Subcommand)
		}
	}
	if !slices.Contains(flagNames(app), "socket") {
		t.Error("root --socket missing")
	}
}

// TestKittyLaunchArgvParses runs the exact argv shapes `tend kitty` builds
// (`tend [--socket S] <role> [--workspace W]`, plus the documented flags)
// through the real flag parser. With no daemon behind the socket, --once must
// fail at the dial — a usage/flag error would mean the argv does not match.
func TestKittyLaunchArgvParses(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "none.sock")
	for _, p := range kitty.DefaultPanels() {
		if p.Subcommand == "chat" {
			continue // interactive; no --once
		}
		t.Run(p.Subcommand, func(t *testing.T) {
			err := newApp().Run(context.Background(), []string{"tend", "--socket", sock, p.Subcommand, "--workspace", "ws1", "--once"})
			if err == nil || !strings.Contains(err.Error(), "is the daemon running") {
				t.Errorf("err = %v, want a dial failure (flags should parse)", err)
			}
		})
	}
}

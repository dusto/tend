package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/urfave/cli/v3"

	"github.com/dusto/tend/internal/tui"
)

// tuiCommands are tend's standalone TUI shells. They are terminal-agnostic — run
// them in a Kitty dock or float (see `tend kitty`), a tmux pane, or a plain
// terminal — and talk to tendd only through the client package. The flags match
// the argv `tend kitty` launches: `tend [--socket S] <role> [--workspace W]`.
func tuiCommands() []*cli.Command {
	workspace := func() cli.Flag {
		return &cli.StringFlag{Name: "workspace", Aliases: []string{"w"}, Usage: "workspace id to scope to (default: all workspaces)"}
	}
	once := func() cli.Flag {
		return &cli.BoolFlag{Name: "once", Usage: "print one plain snapshot and exit (scriptable; registers no surface)"}
	}
	return []*cli.Command{
		{
			Name:  "statusbar",
			Usage: "one-line status bar: sessions, pending approvals, connection",
			Description: "Registers the statusbar surface and redraws one line in place as the daemon " +
				"changes. Sized for a 1-row Kitty dock, a tmux status pane or a shell loop.",
			Flags: []cli.Flag{workspace(), once()},
			Action: func(ctx context.Context, cmd *cli.Command) error {
				return runPanelCommand(ctx, cmd, tui.NewStatusbar(cmd.String("workspace")), false)
			},
		},
		{
			Name:  "approvals",
			Usage: "review and decide pending approvals",
			Description: "Registers the approvals surface (tend.nvim then stands down its own approval " +
				"popup) and lists pending approvals live. Keys: [a]pprove [d]eny [n/j] next " +
				"[p/k] prev [q]uit. Closing it hands approvals back to the editor.",
			Flags: []cli.Flag{workspace(), once()},
			Action: func(ctx context.Context, cmd *cli.Command) error {
				return runPanelCommand(ctx, cmd, tui.NewApprovals(cmd.String("workspace")), true)
			},
		},
		{
			Name:  "roster",
			Usage: "live list of agent sessions in a workspace",
			Description: "Registers the roster surface and shows each session's provider, status, task " +
				"and recent activity. Keys: [j/k] select [r]efresh [s]top (press twice) [q]uit.",
			Flags: []cli.Flag{workspace(), once()},
			Action: func(ctx context.Context, cmd *cli.Command) error {
				return runPanelCommand(ctx, cmd, tui.NewRoster(cmd.String("workspace")), true)
			},
		},
		{
			Name:  "chat",
			Usage: "line-based agent chat: stream a session and send prompts",
			Description: "Registers the chat surface, attaches to --session (or the workspace's first " +
				"live session, or starts one on --provider) and streams its events. Type a line to " +
				"send a prompt; /sessions /attach <id> /cancel /stop /quit are commands.",
			Flags: []cli.Flag{
				workspace(),
				&cli.StringFlag{Name: "session", Aliases: []string{"s"}, Usage: "session id to attach to"},
				&cli.StringFlag{Name: "provider", Aliases: []string{"p"}, Usage: "provider id to start a session on when none is active"},
			},
			Action: func(ctx context.Context, cmd *cli.Command) error {
				ctx, stop := shellContext(ctx)
				defer stop()
				t, restore, err := tui.OpenTerminal(os.Stdin, os.Stdout, false)
				if err != nil {
					return err
				}
				defer restore()
				cfg := shellConfig(cmd)
				cfg.Session = cmd.String("session")
				cfg.Provider = cmd.String("provider")
				cfg.Cwd, _ = os.Getwd()
				return tui.RunChat(ctx, cfg, t)
			},
		},
	}
}

// runPanelCommand runs a snapshot-driven panel: one plain snapshot with --once,
// else the live shell. keys reports whether the panel reads key presses (the
// statusbar is display-only).
func runPanelCommand(ctx context.Context, cmd *cli.Command, p tui.Panel, keys bool) error {
	ctx, stop := shellContext(ctx)
	defer stop()
	cfg := shellConfig(cmd)
	t, restore, err := tui.OpenTerminal(os.Stdin, os.Stdout, keys)
	if err != nil {
		return err
	}
	defer restore()
	if cmd.Bool("once") {
		return tui.RunOnce(ctx, cfg, t, p)
	}
	if !keys {
		t.In = nil
	}
	return tui.RunPanel(ctx, cfg, t, p)
}

func shellConfig(cmd *cli.Command) tui.Config {
	return tui.Config{
		Socket:    cmd.Root().String("socket"),
		Workspace: cmd.String("workspace"),
	}
}

// shellContext ends on Ctrl+C, SIGTERM or SIGHUP (a closing Kitty window), so the
// shell closes its daemon connection and tendd releases the panel's surfaces.
func shellContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/dusto/tend/internal/term/kitty"
)

// kittyDeps are the external touchpoints of `tend kitty`, injectable so command
// dispatch is testable without a real Kitty.
type kittyDeps struct {
	runner kitty.CommandRunner
	detect kitty.DetectOptions
	// tendBin is the tend executable each panel runs.
	tendBin string
	out     io.Writer
}

func defaultKittyDeps() *kittyDeps {
	bin, err := os.Executable()
	if err != nil {
		bin = "tend"
	}
	return &kittyDeps{runner: kitty.ExecRunner{}, tendBin: bin, out: os.Stdout}
}

// kittyCommand is the `tend kitty` group: optional Kitty docks and floating
// popups hosting tend's standalone TUIs. Kitty is never required; without it the
// same TUIs run in any terminal, tmux split, or Neovim, and tend.nvim keeps its
// native UI.
func kittyCommand(deps *kittyDeps) *cli.Command {
	toFlag := &cli.StringFlag{
		Name:  "to",
		Usage: "Kitty remote-control socket (e.g. unix:/tmp/kitty); default $KITTY_LISTEN_ON",
	}
	// No default or env source here: an unset subcommand flag must fall through
	// to the root --socket (which carries TEND_SOCKET and the default path).
	socketFlag := &cli.StringFlag{
		Name:  "socket",
		Usage: "path to the tendd Unix socket the panels connect to (default: the root --socket)",
	}
	kittenFlag := &cli.StringFlag{
		Name:    "kitten",
		Usage:   "kitten binary to drive (match it to the target Kitty, e.g. a remote nightly via --to); default: auto-detect",
		Sources: cli.EnvVars("TEND_KITTEN_BIN"),
	}
	workspaceFlag := &cli.StringFlag{
		Name:    "workspace",
		Aliases: []string{"w"},
		Usage:   "workspace id passed to the panels",
	}

	return &cli.Command{
		Name:  "kitty",
		Usage: "host tend panels in Kitty docks and floating popups (optional)",
		Description: "Launch tend's TUIs (statusbar, approvals, chat, roster) as Kitty docks and " +
			"floating popups, tagged with the window variable tend_role so they can be addressed " +
			"without tracking window ids. Requires Kitty remote control (allow_remote_control and " +
			"listen_on in kitty.conf, or --to). Stable kitty 0.51.1 gets docks; kitty-nightly " +
			"also gets a pre-warmed chat popup toggled in place (approvals is launched and closed on demand, " +
			"never kept hidden, so it cannot silence tend.nvim's own popup). Outside Kitty nothing here is " +
			"needed: run the TUIs directly.",
		Commands: []*cli.Command{
			{
				Name:  "status",
				Usage: "show the detected Kitty mode and running tend panels",
				Flags: []cli.Flag{toFlag, kittenFlag, &cli.BoolFlag{Name: "json", Usage: "emit JSON"}},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					m := deps.manager(ctx, cmd, "", "")
					st, err := m.Status(ctx)
					if err != nil {
						return err
					}
					if cmd.Bool("json") {
						out, err := renderJSON(st)
						if err != nil {
							return err
						}
						_, err = fmt.Fprint(deps.out, out)
						return err
					}
					return renderKittyStatus(deps.out, st)
				},
			},
			{
				Name:  "up",
				Usage: "idempotently launch the configured panels",
				Flags: []cli.Flag{
					toFlag, kittenFlag, socketFlag, workspaceFlag,
					&cli.StringSliceFlag{
						Name:  "roles",
						Usage: "panels to launch: statusbar,approvals,chat,roster",
						Value: []string{string(kitty.RoleStatusbar)},
					},
				},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					roles, err := parseRoles(cmd.StringSlice("roles"))
					if err != nil {
						return err
					}
					m := deps.manager(ctx, cmd, panelSocket(cmd), cmd.String("workspace"))
					res, err := m.Up(ctx, roles)
					if err != nil {
						return err
					}
					return renderKittyUp(deps.out, res)
				},
			},
			{
				Name:      "toggle",
				Usage:     "show/hide a panel (launching it if needed)",
				ArgsUsage: "<role>",
				Flags:     []cli.Flag{toFlag, kittenFlag, socketFlag, workspaceFlag},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					if cmd.Args().Len() != 1 {
						return fmt.Errorf("exactly one role is required (%s)", kitty.JoinRoles(kitty.AllRoles))
					}
					role, err := kitty.ParseRole(cmd.Args().First())
					if err != nil {
						return err
					}
					m := deps.manager(ctx, cmd, panelSocket(cmd), cmd.String("workspace"))
					act, err := m.Toggle(ctx, role)
					if err != nil {
						return err
					}
					_, err = fmt.Fprintf(deps.out, "%s %s\n", act, role)
					return err
				},
			},
			{
				Name:  "down",
				Usage: "close every tend-managed Kitty panel",
				Flags: []cli.Flag{toFlag, kittenFlag},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					closed, err := deps.manager(ctx, cmd, "", "").Down(ctx)
					if err != nil {
						return err
					}
					if len(closed) == 0 {
						_, err = fmt.Fprintln(deps.out, "no tend panels running")
						return err
					}
					for _, r := range closed {
						if _, err := fmt.Fprintf(deps.out, "closed %s\n", r); err != nil {
							return err
						}
					}
					return nil
				},
			},
		},
	}
}

// manager detects Kitty and returns a Manager whose panels run
// `tend [--socket S] <role> [--workspace W]`.
func (d *kittyDeps) manager(ctx context.Context, cmd *cli.Command, socket, workspace string) *kitty.Manager {
	opts := d.detect
	opts.To = cmd.String("to")
	if opts.KittenBin == "" {
		opts.KittenBin = cmd.String("kitten")
	}
	caps := kitty.Detect(ctx, d.runner, opts)
	return kitty.NewManager(d.runner, caps, func(p kitty.Panel) []string {
		argv := []string{d.tendBin}
		if socket != "" {
			argv = append(argv, "--socket", socket)
		}
		argv = append(argv, p.Subcommand)
		if workspace != "" {
			argv = append(argv, "--workspace", workspace)
		}
		return argv
	}, nil)
}

// parseRoles validates and de-duplicates --roles, preserving order. Entries may
// be repeated flags or comma-separated (urfave splits on commas).
func parseRoles(in []string) ([]kitty.Role, error) {
	var roles []kitty.Role
	for _, s := range in {
		r, err := kitty.ParseRole(s)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(roles, r) {
			roles = append(roles, r)
		}
	}
	if len(roles) == 0 {
		return nil, fmt.Errorf("at least one role is required (%s)", kitty.JoinRoles(kitty.AllRoles))
	}
	return roles, nil
}

func renderKittyStatus(w io.Writer, st kitty.Status) error {
	var b strings.Builder
	c := st.Capabilities
	if c.Mode == kitty.ModeNone {
		fmt.Fprintf(&b, "kitty: unavailable\n%s\n", c.Hint)
		_, err := io.WriteString(w, b.String())
		return err
	}
	fmt.Fprintf(&b, "kitty: %s", c.Mode)
	if c.Version != "" {
		fmt.Fprintf(&b, " (%s)", c.Version)
	}
	fmt.Fprintf(&b, "\nkitten: %s\n", c.Kitten)
	fmt.Fprintf(&b, "docks: %s, floats: %s\n", yesNo(c.Docks), yesNo(c.Floats))
	if len(st.Panels) == 0 {
		b.WriteString("panels: none running\n")
	} else {
		b.WriteString("panels:\n")
		for _, p := range st.Panels {
			fmt.Fprintf(&b, "  %-10s window %d\n", p.Role, p.ID)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func renderKittyUp(w io.Writer, res kitty.UpResult) error {
	var b strings.Builder
	for _, r := range res.Launched {
		fmt.Fprintf(&b, "launched %s\n", r)
	}
	for _, r := range res.Existing {
		fmt.Fprintf(&b, "already running %s\n", r)
	}
	for _, r := range slices.Sorted(maps.Keys(res.Skipped)) {
		fmt.Fprintf(&b, "skipped %s: %s\n", r, res.Skipped[r])
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

// panelSocket resolves the daemon socket forwarded to panels: the subcommand's
// own --socket when explicitly given, else the root --socket (which already
// folds in TEND_SOCKET and the default path).
func panelSocket(cmd *cli.Command) string {
	if cmd.IsSet("socket") {
		return cmd.String("socket")
	}
	return cmd.Root().String("socket")
}

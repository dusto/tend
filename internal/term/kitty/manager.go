package kitty

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// Window is a running tend-managed Kitty window.
type Window struct {
	Role Role `json:"role"`
	ID   int  `json:"id"`
	// OSWindowID and TabID locate the window; zero when unknown.
	OSWindowID int `json:"os_window_id,omitempty"`
	TabID      int `json:"tab_id,omitempty"`
}

// listing is a snapshot of the tend windows plus where the user currently is.
type listing struct {
	windows []Window
	// osID/tabID are the focused OS window and (within it) focused tab, when
	// Kitty reports one.
	osID, tabID     int
	haveOS, haveTab bool
}

// Status reports the detected Kitty tier and the tend panels currently running.
type Status struct {
	Capabilities Capabilities `json:"capabilities"`
	Panels       []Window     `json:"panels"`
}

// Action says what Toggle did.
type Action string

// Toggle outcomes.
const (
	ActionLaunched Action = "launched"
	ActionToggled  Action = "toggled"
	ActionClosed   Action = "closed"
)

// UpResult reports what Up did per role.
type UpResult struct {
	Launched []Role `json:"launched"`
	// Existing roles were already running and left untouched.
	Existing []Role `json:"existing"`
	// Skipped roles cannot be hosted by this Kitty tier, with the reason.
	Skipped map[Role]string `json:"skipped,omitempty"`
}

// Manager launches, toggles and closes tend panels in the detected Kitty.
type Manager struct {
	runner CommandRunner
	caps   Capabilities
	panels map[Role]Panel
	// command builds the argv a panel runs (e.g. [tend, "chat", "--socket", S]).
	command func(Panel) []string
}

// NewManager returns a Manager for caps. command builds each panel's argv; panels
// are the role placements (nil uses DefaultPanels).
func NewManager(runner CommandRunner, caps Capabilities, command func(Panel) []string, panels map[Role]Panel) *Manager {
	if panels == nil {
		panels = DefaultPanels()
	}
	return &Manager{runner: runner, caps: caps, panels: panels, command: command}
}

// Capabilities returns the detected capabilities.
func (m *Manager) Capabilities() Capabilities { return m.caps }

func (m *Manager) usable() error {
	if m.caps.Mode == ModeNone {
		return fmt.Errorf("%w: %s", ErrUnavailable, m.caps.Hint)
	}
	return nil
}

func (m *Manager) remote(ctx context.Context, sub ...string) ([]byte, error) {
	return m.runner.Run(ctx, m.caps.Kitten, remoteArgs(m.caps.To, sub...)...)
}

// Status lists the running tend panels. It works (reporting no panels) even when
// Kitty is unavailable, so callers can show the fallback hint.
func (m *Manager) Status(ctx context.Context) (Status, error) {
	st := Status{Capabilities: m.caps, Panels: []Window{}}
	if m.caps.Mode == ModeNone {
		return st, nil
	}
	l, err := m.running(ctx)
	if err != nil {
		return st, err
	}
	st.Panels = l.windows
	return st, nil
}

// kittyOSWindow mirrors the parts of `kitten @ ls` output that matter here.
type kittyOSWindow struct {
	ID        int  `json:"id"`
	IsFocused bool `json:"is_focused"`
	Tabs      []struct {
		ID        int  `json:"id"`
		IsFocused bool `json:"is_focused"`
		Windows   []struct {
			ID       int               `json:"id"`
			UserVars map[string]string `json:"user_vars"`
		} `json:"windows"`
	} `json:"tabs"`
}

// running lists every window tagged with tend_role (ordered by role then id)
// and records the focused OS window and tab.
func (m *Manager) running(ctx context.Context) (listing, error) {
	var l listing
	out, err := m.remote(ctx, "ls")
	if err != nil {
		return l, fmt.Errorf("listing kitty windows: %w", err)
	}
	var oss []kittyOSWindow
	if err := json.Unmarshal(out, &oss); err != nil {
		return l, fmt.Errorf("parsing kitten @ ls output: %w", err)
	}
	l.windows = []Window{}
	for _, osw := range oss {
		if osw.IsFocused && !l.haveOS {
			l.osID, l.haveOS = osw.ID, true
		}
		for _, tab := range osw.Tabs {
			if osw.IsFocused && tab.IsFocused && !l.haveTab {
				l.tabID, l.haveTab = tab.ID, true
			}
			for _, w := range tab.Windows {
				if role := w.UserVars[RoleVar]; role != "" {
					l.windows = append(l.windows, Window{Role: Role(role), ID: w.ID, OSWindowID: osw.ID, TabID: tab.ID})
				}
			}
		}
	}
	slices.SortFunc(l.windows, func(a, b Window) int {
		return cmp.Or(cmp.Compare(a.Role, b.Role), cmp.Compare(a.ID, b.ID))
	})
	return l, nil
}

// scoped returns the windows panel p would occupy in the user's current
// context: those in the focused OS window for OS-window-scoped panels, or in the
// focused tab for tab-scoped ones (see Panel.TabScoped). When Kitty reports no
// focused OS window (e.g. run detached from any terminal) there is nothing to
// scope by, so every window is returned.
func (l listing) scoped(p Panel) []Window {
	if !l.haveOS {
		return l.windows
	}
	out := []Window{}
	for _, w := range l.windows {
		if w.OSWindowID != l.osID || (p.TabScoped() && l.haveTab && w.TabID != l.tabID) {
			continue
		}
		out = append(out, w)
	}
	return out
}

func hasRole(ws []Window, r Role) bool {
	return slices.ContainsFunc(ws, func(w Window) bool { return w.Role == r })
}

func withRole(ws []Window, r Role) []Window {
	return slices.DeleteFunc(slices.Clone(ws), func(w Window) bool { return w.Role != r })
}

func (m *Manager) panel(r Role) (Panel, error) {
	p, ok := m.panels[r]
	if !ok {
		return Panel{}, fmt.Errorf("no panel configured for role %q", r)
	}
	return p, nil
}

func (m *Manager) launch(ctx context.Context, p Panel, visible, quiet bool) (bool, error) {
	args, ok := p.launchArgs(m.caps, m.command(p), visible, quiet)
	if !ok {
		return false, nil
	}
	if _, err := m.remote(ctx, args...); err != nil {
		return false, fmt.Errorf("launching %s panel: %w", p.Role, err)
	}
	return true, nil
}

// Up idempotently launches the panels for roles: a role already running (found
// via its tend_role tag) is left alone. Popups are pre-warmed hidden on nightly
// (except on-demand ones such as approvals, launched shown only when named);
// on stable, where they would be overlays covering the active window, they are
// skipped and summoned on demand with Toggle.
func (m *Manager) Up(ctx context.Context, roles []Role) (UpResult, error) {
	res := UpResult{Launched: []Role{}, Existing: []Role{}}
	if err := m.usable(); err != nil {
		return res, err
	}
	l, err := m.running(ctx)
	if err != nil {
		return res, err
	}
	for _, r := range roles {
		p, err := m.panel(r)
		if err != nil {
			return res, err
		}
		if hasRole(l.scoped(p), r) || slices.Contains(res.Launched, r) {
			res.Existing = append(res.Existing, r)
			continue
		}
		if p.IsPopup() && !m.caps.Floats {
			res.skip(r, "popups need kitty-nightly floats; summon on demand with `tend kitty toggle "+string(r)+"` or use tend.nvim's native UI")
			continue
		}
		// An on-demand float (approvals) is never pre-warmed hidden: a hidden but
		// alive window would still own the surface and suppress tend.nvim's popup.
		// Naming it explicitly launches it shown.
		ok, err := m.launch(ctx, p, p.OnDemand, !p.OnDemand)
		if err != nil {
			return res, err
		}
		if !ok {
			res.skip(r, "not supported by this Kitty")
			continue
		}
		res.Launched = append(res.Launched, r)
	}
	return res, nil
}

func (u *UpResult) skip(r Role, reason string) {
	if u.Skipped == nil {
		u.Skipped = map[Role]string{}
	}
	u.Skipped[r] = reason
}

// Toggle shows/hides a role's panel. A nightly float is flipped in place with
// set-float-spec hidden=toggle (staying warm); a panel that is not running is
// launched visible; a running dock, stable overlay or on-demand float is closed.
func (m *Manager) Toggle(ctx context.Context, role Role) (Action, error) {
	if err := m.usable(); err != nil {
		return "", err
	}
	p, err := m.panel(role)
	if err != nil {
		return "", err
	}
	l, err := m.running(ctx)
	if err != nil {
		return "", err
	}
	here := withRole(l.scoped(p), role)
	if len(here) == 0 {
		ok, err := m.launch(ctx, p, true, false)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("role %q is not supported by this Kitty (%s)", role, m.caps.Mode)
		}
		return ActionLaunched, nil
	}
	if p.Float != nil && m.caps.Floats && !p.OnDemand {
		for _, w := range here {
			if _, err := m.remote(ctx, "set-float-spec", "--match", matchID(w.ID), "hidden=toggle"); err != nil {
				return "", fmt.Errorf("toggling %s panel: %w", role, err)
			}
		}
		return ActionToggled, nil
	}
	if err := m.close(ctx, here); err != nil {
		return "", err
	}
	return ActionClosed, nil
}

// close closes each window by exact id, so one role never matches another whose
// name it prefixes.
func (m *Manager) close(ctx context.Context, ws []Window) error {
	for _, w := range ws {
		if _, err := m.remote(ctx, "close-window", "--match", matchID(w.ID)); err != nil {
			return fmt.Errorf("closing %s panel: %w", w.Role, err)
		}
	}
	return nil
}

// Down closes every tend-managed window (anything tagged tend_role) across the
// whole Kitty instance, returning the roles it closed.
func (m *Manager) Down(ctx context.Context) ([]Role, error) {
	if err := m.usable(); err != nil {
		return nil, err
	}
	l, err := m.running(ctx)
	if err != nil {
		return nil, err
	}
	closed := []Role{}
	for _, w := range l.windows {
		if err := m.close(ctx, []Window{w}); err != nil {
			return closed, err
		}
		if !slices.Contains(closed, w.Role) {
			closed = append(closed, w.Role)
		}
	}
	return closed, nil
}

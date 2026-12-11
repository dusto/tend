package kitty

import (
	"strconv"
	"strings"
)

// DockSpec places a panel on a window edge.
type DockSpec struct {
	// Type is os-window-dock, tab-dock or window-dock.
	Type string
	// Edge is top, bottom, left or right.
	Edge string
	// Size is rows/columns, or a percentage such as "28%".
	Size string
	// Focusable is false for display-only docks that window cycling must skip.
	Focusable bool
}

// FloatSpec describes a floating popup (nightly only). Empty fields are omitted
// and left to Kitty's defaults.
type FloatSpec struct {
	// Type is float-os-window, float-tab or float-window.
	Type         string
	Size         string
	Anchor       string
	Offset       string
	Opacity      string
	Focusable    string // "yes" / "no"
	TitleBar     string
	BorderStyle  string
	BorderWidth  string
	BorderRadius string
	Shadow       string
	Modal        string
}

// spec renders the --float-spec value; hidden is always explicit so a pre-warmed
// popup starts invisible and a toggle-launched one starts shown.
func (f FloatSpec) spec(hidden bool) string {
	parts := []string{}
	add := func(k, v string) {
		if v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	add("size", f.Size)
	add("anchor", f.Anchor)
	add("offset", f.Offset)
	add("opacity", f.Opacity)
	add("focusable", f.Focusable)
	add("title-bar", f.TitleBar)
	add("border-style", f.BorderStyle)
	add("border-width", f.BorderWidth)
	add("border-radius", f.BorderRadius)
	add("shadow", f.Shadow)
	add("modal", f.Modal)
	if hidden {
		parts = append(parts, "hidden=yes")
	} else {
		parts = append(parts, "hidden=no")
	}
	return strings.Join(parts, " ")
}

// Panel is one tend panel and where it lives in each Kitty tier.
type Panel struct {
	Role Role
	// Subcommand is the tend subcommand the panel runs.
	Subcommand string
	// Dock is the dock placement, used on stable and nightly. Nil for popups.
	Dock *DockSpec
	// Float is the nightly popup placement. When set, stable degrades to a Kitty
	// overlay that is launched and closed on demand (never at Up).
	Float *FloatSpec
	// OnDemand marks a float that must never idle hidden: an alive-but-invisible
	// window would still own its UI surface and silence tend.nvim's own popup.
	// It is launched visible and closed (not hidden) when toggled off.
	OnDemand bool
}

// IsPopup reports whether the panel is a popup (pre-warmed hidden on nightly,
// on-demand overlay on stable) rather than a persistent dock.
func (p Panel) IsPopup() bool { return p.Dock == nil }

// DefaultPanels returns the stock placement of every role.
func DefaultPanels() map[Role]Panel {
	shape := func(size, anchor string) *FloatSpec {
		return &FloatSpec{Type: "float-os-window", Size: size, Anchor: anchor, BorderRadius: "8px", Shadow: "12px"}
	}
	return map[Role]Panel{
		RoleStatusbar: {Role: RoleStatusbar, Subcommand: "statusbar",
			Dock: &DockSpec{Type: "os-window-dock", Edge: "bottom", Size: "1"}},
		RoleRoster: {Role: RoleRoster, Subcommand: "roster",
			Dock: &DockSpec{Type: "tab-dock", Edge: "right", Size: "28%", Focusable: true}},
		RoleApprovals: {Role: RoleApprovals, Subcommand: "approvals", Float: shape("75%x65%", "center"), OnDemand: true},
		RoleChat:      {Role: RoleChat, Subcommand: "chat", Float: shape("90%x45%", "top")},
	}
}

// launchArgs renders `launch` arguments (after "@ [--to X]") for panel p running
// command, or ok=false when this tier cannot host the panel. visible selects
// whether a nightly float starts shown; quiet keeps focus where it is (used when
// launching in the background at Up).
func (p Panel) launchArgs(caps Capabilities, command []string, visible, quiet bool) (args []string, ok bool) {
	args = []string{"launch"}
	switch {
	case p.Dock != nil:
		if !caps.Docks {
			return nil, false
		}
		args = append(args, "--type="+p.Dock.Type)
		if caps.DockSpec {
			focus := "no"
			if p.Dock.Focusable {
				focus = "yes"
			}
			args = append(args, "--dock-spec", "edge="+p.Dock.Edge+" size="+p.Dock.Size+" focusable="+focus)
		} else {
			args = append(args, "--dock-edge="+p.Dock.Edge, "--dock-size="+p.Dock.Size)
			if !p.Dock.Focusable {
				args = append(args, "--dock-skip-focus=yes")
			}
		}
	case caps.Floats && p.Float != nil:
		args = append(args, "--type="+p.Float.Type, "--float-spec", p.Float.spec(!visible))
	case p.Float != nil && caps.Docks:
		// Stable has no floats: degrade to an overlay on the active window.
		args = append(args, "--type=overlay")
	default:
		return nil, false
	}
	args = append(args, "--var", RoleVar+"="+string(p.Role), "--title", "tend "+string(p.Role))
	if quiet {
		args = append(args, "--keep-focus")
	}
	return append(args, command...), true
}

// TabScoped reports whether the panel lives in one tab (a tab or window dock,
// or a tab float) rather than across a whole OS window.
func (p Panel) TabScoped() bool {
	switch {
	case p.Dock != nil:
		return p.Dock.Type != "os-window-dock"
	case p.Float != nil:
		return p.Float.Type != "float-os-window"
	}
	return false
}

// matchID is the --match expression selecting exactly one window by id.
func matchID(id int) string { return "id:" + strconv.Itoa(id) }

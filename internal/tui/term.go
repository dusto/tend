package tui

import (
	"os"

	"golang.org/x/term"
)

// OpenTerminal builds a Terminal over in/out. When both are terminals and raw is
// set, input is switched to raw mode (single key presses) and restore must be
// called to undo it; otherwise restore is a no-op. Chat passes raw=false and
// reads cooked lines.
func OpenTerminal(in, out *os.File, raw bool) (t Terminal, restore func(), err error) {
	restore = func() {}
	t = Terminal{In: in, Out: out}
	if !term.IsTerminal(int(out.Fd())) {
		return t, restore, nil
	}
	t.TTY = true
	t.Size = func() (int, int) {
		w, h, err := term.GetSize(int(out.Fd()))
		if err != nil || w <= 0 || h <= 0 {
			return 80, 24
		}
		return w, h
	}
	if raw {
		if !term.IsTerminal(int(in.Fd())) {
			t.In = nil // no keyboard to read; signals still stop the shell
			return t, restore, nil
		}
		old, err := term.MakeRaw(int(in.Fd()))
		if err != nil {
			return t, restore, err
		}
		restore = func() { _ = term.Restore(int(in.Fd()), old) }
	}
	return t, restore, nil
}

package tui

import (
	"bufio"
	"context"
	"io"
)

// Key is one decoded key press. Printable keys are their own text ("a", "q");
// named keys use the constants below.
type Key string

// Named keys.
const (
	KeyUp    Key = "up"
	KeyDown  Key = "down"
	KeyPgUp  Key = "pgup"
	KeyPgDn  Key = "pgdn"
	KeyEnter Key = "enter"
	KeyEsc   Key = "esc"
	KeyCtrlC Key = "ctrl-c"
	KeyCtrlD Key = "ctrl-d"
)

// ReadKeys decodes r into key presses until r ends or ctx is done, then closes
// the returned channel. r is read from a dedicated goroutine; a terminal read
// that is still blocked when ctx ends is abandoned (it unblocks when r closes).
func ReadKeys(ctx context.Context, r io.Reader) <-chan Key {
	out := make(chan Key)
	go func() {
		defer close(out)
		br := bufio.NewReader(r)
		for {
			k, ok := readKey(br)
			if !ok {
				return
			}
			if k == "" {
				continue
			}
			select {
			case out <- k:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// readKey decodes one key. It returns ("", true) for an ignored sequence and
// ok=false at end of input.
func readKey(br *bufio.Reader) (Key, bool) {
	c, _, err := br.ReadRune()
	if err != nil {
		return "", false
	}
	switch c {
	case 3:
		return KeyCtrlC, true
	case 4:
		return KeyCtrlD, true
	case '\r', '\n':
		return KeyEnter, true
	case 0x1b:
		// A lone ESC arrives with nothing buffered behind it; CSI/SS3 sequences
		// arrive whole in one read.
		if br.Buffered() < 2 {
			return KeyEsc, true
		}
		intro, _, _ := br.ReadRune()
		if intro != '[' && intro != 'O' {
			return "", true
		}
		var params []rune
		for {
			f, _, err := br.ReadRune()
			if err != nil {
				return "", false
			}
			if f >= 0x40 && f <= 0x7e { // final byte
				switch f {
				case 'A':
					return KeyUp, true
				case 'B':
					return KeyDown, true
				case '~':
					switch string(params) {
					case "5":
						return KeyPgUp, true
					case "6":
						return KeyPgDn, true
					}
				}
				return "", true
			}
			params = append(params, f)
		}
	}
	if c < 0x20 {
		return "", true
	}
	return Key(string(c)), true
}

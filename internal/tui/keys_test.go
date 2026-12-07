package tui

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
)

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

func collectKeys(r io.Reader) []Key {
	var got []Key
	for k := range ReadKeys(context.Background(), r) {
		got = append(got, k)
	}
	return got
}

func TestReadKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want []Key
	}{
		{"letters", "aqj", []Key{"a", "q", "j"}},
		{"arrows", "\x1b[A\x1b[B", []Key{KeyUp, KeyDown}},
		{"ss3 arrows", "\x1bOA\x1bOB", []Key{KeyUp, KeyDown}},
		{"ignored csi", "\x1b[C\x1b[1;5Dx", []Key{"x"}},
		{"page keys", "\x1b[5~\x1b[6~\x1b[3~", []Key{KeyPgUp, KeyPgDn}},
		{"ctrl and enter", "\x03\x04\r\n", []Key{KeyCtrlC, KeyCtrlD, KeyEnter, KeyEnter}},
		{"lone esc", "\x1b", []Key{KeyEsc}},
		{"controls dropped", "\x00\x01a", []Key{"a"}},
		{"utf8", "é", []Key{"é"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := collectKeys(strings.NewReader(tc.in)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReadKeysStopsOnContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	keys := ReadKeys(ctx, strings.NewReader("abc"))
	<-keys
	cancel()
	for range keys { // must terminate, not block on the unread remainder
	}
}

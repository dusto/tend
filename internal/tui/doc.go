// Package tui holds the terminal-agnostic building blocks of tend's standalone
// TUI shells (statusbar, approvals, chat, roster). Each shell is a pure state
// model plus a string renderer, driven by a small runner that owns terminal I/O
// and the daemon connection (a reconnecting Link built on tend/client). The
// models never touch a terminal or a socket, so they test deterministically; the
// shells work unchanged in a Kitty dock or float, a tmux pane, or a plain
// terminal.
package tui

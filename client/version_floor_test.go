package client_test

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dusto/tend/api"
	"github.com/dusto/tend/client"
	"github.com/dusto/tend/internal/dispatch"
	"github.com/dusto/tend/internal/rpc"
)

// oldDaemon serves a handshake reporting plugin_to_daemon 0.30.0 (pre-surfaces)
// and counts client.register calls.
func oldDaemon(t *testing.T) (sock string, registers *int) {
	t.Helper()
	sock = filepath.Join(t.TempDir(), "old.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	n := new(int)
	m := dispatch.NewMux(api.PluginToDaemon)
	if err := dispatch.Handle(m, "daemon.hello", func(_ context.Context, _ api.HelloParams) (api.HelloResult, error) {
		v := api.CurrentVersions()
		v.PluginToDaemon = "0.30.0"
		return api.HelloResult{Versions: v, DaemonEpoch: "old"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := dispatch.Handle(m, "client.register", func(_ context.Context, p api.ClientRegisterParams) (api.ClientRegisterResult, error) {
		*n++
		return api.ClientRegisterResult{ClientID: p.ClientID}, nil
	}); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			sc := rpc.NewConn(c, m)
			t.Cleanup(func() { _ = sc.Close() })
		}
	}()
	return sock, n
}

func TestDialRequiresSurfacesContractForSurfacesOrWorkspace(t *testing.T) {
	for name, opts := range map[string]client.Options{
		"surfaces":  {Surfaces: []string{"chat"}},
		"workspace": {WorkspaceID: "ws1"},
		"stricter caller minimum is kept": {
			Surfaces: []string{"chat"}, MinPluginToDaemon: "99.0.0",
		},
	} {
		t.Run(name, func(t *testing.T) {
			sock, registers := oldDaemon(t)
			opts.Socket, opts.ClientID = sock, "c"
			_, err := client.Dial(testCtx(t), opts)
			if err == nil || !strings.Contains(err.Error(), "handshake") {
				t.Fatalf("err = %v, want a handshake version failure", err)
			}
			if *registers != 0 {
				t.Error("must not register against a daemon that would drop surfaces")
			}
		})
	}
}

func TestDialWithoutSurfacesAcceptsOlderDaemon(t *testing.T) {
	sock, registers := oldDaemon(t)
	conn, err := client.Dial(testCtx(t), client.Options{Socket: sock, ClientID: "c", MinPluginToDaemon: "0.8.0"})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if *registers != 1 {
		t.Errorf("registers = %d", *registers)
	}
}

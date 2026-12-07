package daemon

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/dusto/tend/internal/acp"
)

func bwrapConfig(enabled bool) *acp.Config {
	return &acp.Config{ACP: acp.Settings{Providers: []acp.Provider{
		{ID: "boxed", Command: "agent", Sandbox: acp.SandboxBwrap, Enabled: enabled},
	}}}
}

func TestDefaultRunnerWithoutBwrapProvidersHasNoBwrap(t *testing.T) {
	for _, cfg := range []*acp.Config{nil, acp.DefaultConfig(), bwrapConfig(false)} {
		mr, err := defaultRunner(cfg, "", "/run/user/1/tend/tend.sock", nil)
		if err != nil {
			t.Fatalf("defaultRunner: %v", err)
		}
		if _, ok := mr.RunnerFor(acp.SandboxBwrap); ok {
			t.Error("bwrap runner registered without an enabled bwrap provider")
		}
	}
}

func TestDefaultRunnerBwrapRequiresWorkerSocket(t *testing.T) {
	_, err := defaultRunner(bwrapConfig(true), "", "/run/user/1/tend/tend.sock", nil)
	if err == nil || !strings.Contains(err.Error(), "worker socket") {
		t.Fatalf("err = %v, want worker socket error", err)
	}
}

func TestDefaultRunnerBwrapRequiresBinary(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no bwrap here
	_, err := defaultRunner(bwrapConfig(true), "/run/user/1/tend/worker.sock", "/run/user/1/tend/tend.sock", nil)
	if !errors.Is(err, acp.ErrBwrapUnavailable) {
		t.Fatalf("err = %v, want ErrBwrapUnavailable", err)
	}
}

func TestDefaultRunnerRegistersBwrap(t *testing.T) {
	dir := t.TempDir()
	writeExecutable(t, dir+"/bwrap")
	t.Setenv("PATH", dir)
	mr, err := defaultRunner(bwrapConfig(true), "/run/user/1/tend/worker.sock", "/run/user/1/tend/tend.sock", nil)
	if err != nil {
		t.Fatalf("defaultRunner: %v", err)
	}
	r, ok := mr.RunnerFor(acp.SandboxBwrap)
	if !ok {
		t.Fatal("bwrap runner not registered")
	}
	if _, isBwrap := r.(*acp.BwrapRunner); !isBwrap {
		t.Fatalf("runner = %T, want *acp.BwrapRunner", r)
	}
	// Dispatch through the MultiRunner rejects an empty worker socket.
	_, err = mr.Spawn(context.Background(), acp.SpawnRequest{
		Provider: bwrapConfig(true).ACP.Providers[0], WorktreeRoot: "/wt",
	})
	if !errors.Is(err, acp.ErrNoWorkerSocket) {
		t.Fatalf("err = %v, want ErrNoWorkerSocket", err)
	}
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultRunnerRegistersRemote(t *testing.T) {
	cfg := &acp.Config{ACP: acp.Settings{Providers: []acp.Provider{
		{ID: "far", Command: "agent", Sandbox: acp.SandboxRemote, RunnerEndpoint: "runner:7443", RunnerInsecure: true, Enabled: true},
	}}}
	mr, err := defaultRunner(cfg, "", "/run/user/1/tend/tend.sock", nil)
	if err != nil {
		t.Fatalf("defaultRunner: %v", err)
	}
	r, ok := mr.RunnerFor(acp.SandboxRemote)
	if !ok {
		t.Fatal("remote runner not registered")
	}
	if _, isGRPC := r.(*acp.GRPCRunner); !isGRPC {
		t.Fatalf("runner = %T, want *acp.GRPCRunner", r)
	}
	cfg.ACP.Providers[0].Enabled = false
	mr, _ = defaultRunner(cfg, "", "/run/user/1/tend/tend.sock", nil)
	if _, ok := mr.RunnerFor(acp.SandboxRemote); ok {
		t.Error("remote runner registered without an enabled remote provider")
	}
}

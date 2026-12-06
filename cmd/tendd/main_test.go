package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	"github.com/dusto/tend/internal/rpc"
)

func TestWorkerSocketFlagDefault(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	if prev, ok := os.LookupEnv("TEND_WORKER_SOCKET"); ok {
		t.Cleanup(func() { _ = os.Setenv("TEND_WORKER_SOCKET", prev) })
		_ = os.Unsetenv("TEND_WORKER_SOCKET")
	}

	app := newApp()
	var got string
	app.Action = func(_ context.Context, cmd *cli.Command) error {
		got = cmd.String("worker-socket")
		return nil
	}
	if err := app.Run(context.Background(), []string{"tendd"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := rpc.WorkerSocketPath(); got != want {
		t.Fatalf("default --worker-socket = %q, want %q", got, want)
	}
}

func TestWorkerSocketFlagOverride(t *testing.T) {
	app := newApp()
	var got string
	app.Action = func(_ context.Context, cmd *cli.Command) error {
		got = cmd.String("worker-socket")
		return nil
	}
	want := filepath.Join(t.TempDir(), "custom-worker.sock")
	if err := app.Run(context.Background(), []string{"tendd", "--worker-socket", want}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got != want {
		t.Fatalf("--worker-socket = %q, want %q", got, want)
	}
}

func TestRunRejectsSameMainAndWorkerSocket(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	same := rpc.SocketPath()
	err := run(context.Background(), same)
	if err == nil || !strings.Contains(err.Error(), "must differ") {
		t.Fatalf("run with identical main and worker socket = %v, want mismatch error", err)
	}
}

func TestResolveWorkerSocketPathAbsolutizesRelativePath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	mainPath := filepath.Join(dir, "tend.sock")
	got, err := resolveWorkerSocketPath(mainPath, filepath.Join("sub", "worker.sock"))
	if err != nil {
		t.Fatalf("resolveWorkerSocketPath: %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("resolved path %q is not absolute", got)
	}
	want := filepath.Join(dir, "sub", "worker.sock")
	if got != want {
		t.Fatalf("resolved path = %q, want %q", got, want)
	}

	// Relative path resolving to the same location as mainPath is rejected.
	if _, err := resolveWorkerSocketPath(mainPath, "./tend.sock"); err == nil || !strings.Contains(err.Error(), "must differ") {
		t.Fatalf("relative collision err = %v, want mismatch error", err)
	}
}

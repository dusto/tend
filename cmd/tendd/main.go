// Command tendd is the TEND daemon: the durable local core that owns ACP
// provider processes, task-scoped sessions, the event bus, approvals, and
// editor/pane/LSP tool services.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/urfave/cli/v3"

	"github.com/dusto/tend/internal/acp"
	"github.com/dusto/tend/internal/daemon"
	"github.com/dusto/tend/internal/obs"
	"github.com/dusto/tend/internal/rpc"
	"github.com/dusto/tend/internal/version"
)

func main() {
	if err := newApp().Run(context.Background(), os.Args); err != nil {
		slog.Error("tendd", "err", err)
		os.Exit(1)
	}
}

func newApp() *cli.Command {
	return &cli.Command{
		Name:    "tendd",
		Usage:   "TEND local daemon",
		Version: version.Version,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "worker-socket",
				Usage:   "path to the scoped worker Unix socket for agent/MCP bridges",
				Sources: cli.EnvVars("TEND_WORKER_SOCKET"),
				Value:   rpc.WorkerSocketPath(),
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			return run(ctx, cmd.String("worker-socket"))
		},
	}
}

func run(parentCtx context.Context, workerPath string) error {
	level := obs.ParseLevel(os.Getenv(obs.EnvLogLevel))
	slog.SetDefault(obs.NewLogger(os.Stderr, level))
	slog.Info("tendd starting", "version", version.Version)
	if level > slog.LevelDebug {
		slog.Info("tendd: request tracing off; set TEND_LOG=debug to trace interactions")
	}

	path := rpc.SocketPath()
	ln, err := rpc.Listen(path)
	if errors.Is(err, rpc.ErrDaemonRunning) {
		slog.Info("tendd: a daemon is already listening; deferring to it", "socket", path)
		return nil
	}
	if err != nil {
		return err
	}

	workerPath, err = resolveWorkerSocketPath(path, workerPath)
	if err != nil {
		_ = ln.Close()
		return err
	}
	workerLn, err := rpc.Listen(workerPath)
	if err != nil {
		_ = ln.Close()
		return err
	}

	// Optional ACP wire trace: when TEND_ACP_TRACE names a file, every inbound
	// frame from every provider process is appended to it as JSON lines. It is a
	// debug tap for learning an agent's exact output (e.g. where it reports token
	// usage); off unless the env var is set. Best-effort: a bad path logs and
	// continues rather than failing startup.
	if tracePath := os.Getenv("TEND_ACP_TRACE"); tracePath != "" {
		tf, terr := os.OpenFile(tracePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if terr != nil {
			slog.Warn("tendd: could not open ACP trace file; tracing off", "path", tracePath, "err", terr)
		} else {
			defer func() { _ = tf.Close() }()
			acp.SetTraceWriter(tf)
			slog.Warn("tendd: ACP wire tracing ON; capturing raw provider frames", "path", tracePath)
		}
	}

	cfgPath := acp.ConfigPath()
	cfg, loaded, err := acp.Load(cfgPath)
	if err != nil {
		_ = workerLn.Close()
		_ = ln.Close()
		return err
	}
	if loaded {
		slog.Info("tendd: loaded config", "path", cfgPath)
	} else {
		slog.Info("tendd: no config file; using built-in defaults", "path", cfgPath)
	}

	srv, err := daemon.New(ln, filepath.Join(filepath.Dir(path), "events.log"),
		daemon.WithACPConfig(cfg),
		daemon.WithWorkerListener(workerLn, workerPath),
		daemon.WithTaskFactory(cfg.Tasks.Factory()),
		daemon.WithMemoryFactory(cfg.Memory.Factory()),
	)
	if err != nil {
		_ = workerLn.Close()
		_ = ln.Close()
		return err
	}
	slog.Info("tendd: listening", "socket", path, "worker_socket", workerPath, "epoch", srv.Epoch())

	ctx, stop := signal.NotifyContext(parentCtx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve() }()

	select {
	case <-ctx.Done():
		stop()
		slog.Info("tendd: shutting down")
		srv.Shutdown()
		return nil
	case err := <-errCh:
		return err
	}
}

// resolveWorkerSocketPath normalizes the worker socket path to an absolute path
// (defaulting to rpc.WorkerSocketPath when empty) and ensures it does not
// collide with the main daemon socket path. Using an absolute path guarantees
// spawned `tend mcp` bridges dial the same socket even when a provider runs
// with cwd_mode = "workspace".
func resolveWorkerSocketPath(mainPath, workerPath string) (string, error) {
	if workerPath == "" {
		workerPath = rpc.WorkerSocketPath()
	}
	absWorker, err := filepath.Abs(workerPath)
	if err != nil {
		return "", fmt.Errorf("tendd: resolve worker socket path %q: %w", workerPath, err)
	}
	absMain, err := filepath.Abs(mainPath)
	if err != nil {
		return "", fmt.Errorf("tendd: resolve main socket path %q: %w", mainPath, err)
	}
	if absWorker == absMain {
		return "", fmt.Errorf("tendd: worker socket path %q must differ from main socket path", absWorker)
	}
	return absWorker, nil
}

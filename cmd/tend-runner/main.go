// Command tend-runner is the remote ACP runner: a gRPC server (G-0007 R4) that
// tendd dials to execute an allowlisted ACP provider inside a pod or container,
// relaying ACP frames and reverse-tunnelling MCP tool calls over the stream.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"

	runnerv1 "github.com/dusto/tend/gen/tend/runner/v1"
	"github.com/dusto/tend/internal/acp"
	"github.com/dusto/tend/internal/obs"
	"github.com/dusto/tend/internal/version"
)

const maxMsgBytes = 32 << 20

// keepalivePolicy is the enforcement policy for client pings. MinTime must not
// exceed acp.RunnerKeepaliveTime (tendd's ping interval) or healthy quiet
// streams are dropped with too_many_pings.
var keepalivePolicy = keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}

func main() {
	if err := newApp().Run(context.Background(), os.Args); err != nil {
		slog.Error("tend-runner", "err", err)
		os.Exit(1)
	}
}

func newApp() *cli.Command {
	return &cli.Command{
		Name:    "tend-runner",
		Usage:   "TEND remote ACP runner",
		Version: version.Version,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "listen", Usage: "gRPC listen address", Value: "127.0.0.1:7443", Sources: cli.EnvVars("TEND_RUNNER_LISTEN")},
			&cli.StringFlag{Name: "tls-cert", Usage: "server TLS certificate (PEM)", Sources: cli.EnvVars("TEND_RUNNER_TLS_CERT")},
			&cli.StringFlag{Name: "tls-key", Usage: "server TLS private key (PEM)", Sources: cli.EnvVars("TEND_RUNNER_TLS_KEY")},
			&cli.StringFlag{Name: "tls-client-ca", Usage: "CA bundle (PEM) that client certificates must chain to (enables mTLS)", Sources: cli.EnvVars("TEND_RUNNER_TLS_CLIENT_CA")},
			&cli.BoolFlag{Name: "insecure", Usage: "serve plaintext (local testing / port-forward only)", Sources: cli.EnvVars("TEND_RUNNER_INSECURE")},
			&cli.StringFlag{Name: "worktree-root", Usage: "absolute directory providers run in", Value: "/workspace", Sources: cli.EnvVars("TEND_RUNNER_WORKTREE_ROOT")},
			&cli.StringFlag{Name: "worker-socket", Usage: "pod-local Unix socket for the tend mcp bridge (its directory is created 0700 if missing)", Value: acp.SandboxWorkerSocket, Sources: cli.EnvVars("TEND_RUNNER_WORKER_SOCKET")},
			&cli.StringSliceFlag{Name: "provider-allowlist", Usage: "provider commands sessions may launch (required)", Sources: cli.EnvVars("TEND_RUNNER_PROVIDER_ALLOWLIST")},
			&cli.StringFlag{Name: "sandbox-kind", Usage: "isolation reported by Health (e.g. gvisor)", Value: "none", Sources: cli.EnvVars("TEND_RUNNER_SANDBOX_KIND")},
		},
		Action: run,
	}
}

func run(parent context.Context, cmd *cli.Command) error {
	slog.SetDefault(obs.NewLogger(os.Stderr, obs.ParseLevel(os.Getenv(obs.EnvLogLevel))))

	creds, err := serverCredentials(cmd.String("tls-cert"), cmd.String("tls-key"), cmd.String("tls-client-ca"), cmd.Bool("insecure"))
	if err != nil {
		return err
	}
	allow := cmd.StringSlice("provider-allowlist")
	if len(allow) == 0 {
		return errors.New("tend-runner: --provider-allowlist is required (the runner fails closed)")
	}
	srv, err := NewServer(Config{
		Version:           version.Version,
		SandboxKind:       cmd.String("sandbox-kind"),
		WorktreeRoot:      cmd.String("worktree-root"),
		WorkerSocket:      cmd.String("worker-socket"),
		ProviderAllowlist: allow,
	})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cmd.String("listen"))
	if err != nil {
		return fmt.Errorf("tend-runner: listen: %w", err)
	}

	opts := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(maxMsgBytes), grpc.MaxSendMsgSize(maxMsgBytes),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: acp.RunnerKeepaliveTime, Timeout: 10 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalivePolicy),
		grpc.WaitForHandlers(true),
	}
	if creds != nil {
		opts = append(opts, grpc.Creds(creds))
	}
	gs := grpc.NewServer(opts...)
	runnerv1.RegisterRunnerServiceServer(gs, srv)

	ctx, stop := signal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() { errCh <- gs.Serve(ln) }()
	slog.Info("tend-runner: listening", "addr", ln.Addr().String(), "tls", creds != nil, "mtls", cmd.String("tls-client-ca") != "", "providers", allow)

	select {
	case <-ctx.Done():
		slog.Info("tend-runner: shutting down")
		gs.Stop()      // cancels live sessions' streams and closes connections
		srv.Shutdown() // ...and wait for providers to be killed and reaped, sockets removed
		return nil
	case err := <-errCh:
		return err
	}
}

// serverCredentials builds mutual-TLS credentials (a client CA is mandatory
// whenever TLS is on), or nil for plaintext. Plaintext requires the explicit
// insecure flag.
func serverCredentials(certFile, keyFile, clientCA string, insecureOK bool) (credentials.TransportCredentials, error) {
	if certFile == "" && keyFile == "" {
		if clientCA != "" {
			return nil, errors.New("tend-runner: --tls-client-ca requires --tls-cert and --tls-key")
		}
		if !insecureOK {
			return nil, errors.New("tend-runner: TLS is required: set --tls-cert/--tls-key (and --tls-client-ca for mTLS), or --insecure for local testing")
		}
		return nil, nil
	}
	if insecureOK {
		return nil, errors.New("tend-runner: --insecure cannot be combined with TLS flags")
	}
	if clientCA == "" {
		return nil, errors.New("tend-runner: --tls-client-ca is required with --tls-cert/--tls-key: the runner executes providers and must verify client certificates (mTLS, G-0007 R4)")
	}
	if certFile == "" || keyFile == "" {
		return nil, errors.New("tend-runner: --tls-cert and --tls-key must be set together")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("tend-runner: load server certificate: %w", err)
	}
	pem, err := os.ReadFile(clientCA)
	if err != nil {
		return nil, fmt.Errorf("tend-runner: read client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("tend-runner: --tls-client-ca has no valid certificates")
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert},
		ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert,
	}
	return credentials.NewTLS(cfg), nil
}

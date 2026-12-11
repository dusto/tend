package acp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"
)

// SandboxWorkerSocket is where the daemon's scoped worker socket is mounted
// inside a bwrap sandbox. The agent's MCP bridge declaration for a sandboxed
// provider must dial this path rather than the host path.
const SandboxWorkerSocket = "/run/tend/worker.sock"

// DefaultBwrapPath is the bubblewrap binary BwrapRunner looks up on PATH.
const DefaultBwrapPath = "bwrap"

// Sentinel errors returned by BwrapRunner.Spawn.
var (
	// ErrBwrapUnavailable means the bubblewrap binary could not be found.
	ErrBwrapUnavailable = errors.New("acp: bubblewrap (bwrap) is not available")
	// ErrNoWorkerSocket means a sandboxed spawn had no worker socket to mount.
	// The sandbox never receives the main daemon socket, so there is no fallback.
	ErrNoWorkerSocket = errors.New("acp: sandbox requires a worker socket")
)

// sandboxROPaths are host paths mounted read-only when present. Top-level
// symlinks (merged-/usr layouts) are recreated as symlinks.
var sandboxROPaths = []string{
	"/usr", "/bin", "/sbin", "/lib", "/lib64", "/nix",
	"/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/passwd", "/etc/group",
	"/etc/localtime", "/etc/ssl", "/etc/ca-certificates", "/etc/pki",
}

// sandboxStdRoots are roots already visible in the sandbox; a provider or
// bridge binary under one needs no extra mount.
var sandboxStdRoots = []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/nix"}

// sandboxEnvPassthrough are the only host variables copied into the sandbox
// (besides the explicit provider Env overrides).
var sandboxEnvPassthrough = []string{"HOME", "USER", "LOGNAME", "LANG", "TERM", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// BwrapRunner is a Runner that launches the provider inside a bubblewrap
// sandbox: private pid/ipc/uts namespaces, a minimal read-only root, the
// worktree mounted read-only (or read-write) at its real path, and only the
// scoped worker socket from the daemon. The main daemon socket is never mounted.
type BwrapRunner struct {
	// BwrapPath is the bubblewrap binary; empty means DefaultBwrapPath.
	BwrapPath string
	// ExtraROBinds are host paths mounted read-only at the same path in every
	// sandbox (for example the directory holding the tend bridge binary).
	ExtraROBinds []string
	// MainSocketPath is the daemon's main control socket. No mount source may
	// equal or contain it, so it can never be reachable inside a sandbox.
	MainSocketPath string

	lookPath   func(string) (string, error)
	resolveExe func(string) (string, error)
	probe      func(path string) (exists bool, linkTarget string)
}

// NewBwrapRunner returns a BwrapRunner using bwrapPath (empty = "bwrap") that
// keeps mainSocket out of every sandbox.
func NewBwrapRunner(bwrapPath, mainSocket string, extraROBinds ...string) *BwrapRunner {
	return &BwrapRunner{BwrapPath: bwrapPath, MainSocketPath: mainSocket, ExtraROBinds: extraROBinds}
}

// Check reports whether the bubblewrap binary is available, returning its
// resolved path or an error wrapping ErrBwrapUnavailable.
func (r *BwrapRunner) Check() (string, error) {
	name := r.BwrapPath
	if name == "" {
		name = DefaultBwrapPath
	}
	look := r.lookPath
	if look == nil {
		look = exec.LookPath
	}
	path, err := look(name)
	if err != nil {
		return "", fmt.Errorf("%w: %q: %w", ErrBwrapUnavailable, name, err)
	}
	return path, nil
}

// Spawn launches req.Provider under bwrap and performs the ACP initialize
// handshake, with the same lifecycle and teardown as LocalRunner. If the
// handshake fails, a bounded, sanitized copy of bwrap's stderr is attached to
// the error so sandbox setup failures are distinguishable from protocol ones.
func (r *BwrapRunner) Spawn(ctx context.Context, req SpawnRequest) (*Client, error) {
	bwrap, err := r.Check()
	if err != nil {
		return nil, err
	}
	args, env, err := r.BuildLaunch(req)
	if err != nil {
		return nil, err
	}
	// bwrap inherits exactly this scrubbed environment (no --setenv), so secret
	// values never appear in its argv.
	stderr := &boundedBuffer{max: bwrapStderrLimit}
	cmd := Command{Path: bwrap, Args: args, Env: env, Stderr: stderr}
	cl, _, err := SpawnAndInitialize(ctx, cmd, req.InitParams, req.Handler)
	if err != nil {
		if msg := sanitizeDiagnostics(stderr.String(), req.Provider.Env); msg != "" {
			return nil, fmt.Errorf("%w (bwrap stderr: %s)", err, msg)
		}
		return nil, err
	}
	return cl, nil
}

// bwrapStderrLimit bounds the bwrap stderr kept for diagnostics.
const bwrapStderrLimit = 4 << 10

// boundedBuffer keeps the first max bytes written and discards the rest.
type boundedBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.max - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// sanitizeDiagnostics makes captured stderr safe to embed in an error: provider
// env values are redacted and control characters (other than newline/tab) are
// dropped.
func sanitizeDiagnostics(s string, providerEnv []string) string {
	for _, kv := range providerEnv {
		if _, v, ok := strings.Cut(kv, "="); ok && v != "" {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, s)
	return strings.TrimSpace(s)
}

// BuildArgs returns the bwrap argv (excluding the bwrap binary) that runs
// req.Provider's launch command inside the sandbox.
func (r *BwrapRunner) BuildArgs(req SpawnRequest) ([]string, error) {
	args, _, err := r.BuildLaunch(req)
	return args, err
}

// BuildLaunch returns the bwrap argv and the environment bwrap must be started
// with. The sandbox environment travels in env (inherited by bwrap and its
// child), never in argv, which is world-readable via /proc/<pid>/cmdline.
func (r *BwrapRunner) BuildLaunch(req SpawnRequest) (args, env []string, err error) {
	if req.WorkerSocket == "" {
		return nil, nil, fmt.Errorf("%w (provider %q)", ErrNoWorkerSocket, req.Provider.ID)
	}
	if !filepath.IsAbs(req.WorkerSocket) {
		return nil, nil, fmt.Errorf("acp: worker socket %q must be an absolute path", req.WorkerSocket)
	}
	if req.WorktreeRoot == "" || !filepath.IsAbs(filepath.Clean(req.WorktreeRoot)) {
		return nil, nil, fmt.Errorf("acp: sandbox needs an absolute worktree root, got %q", req.WorktreeRoot)
	}
	prov := req.Provider
	if prov.CwdMode == CwdInherit {
		return nil, nil, fmt.Errorf("acp: provider %q: cwd_mode %q is not allowed with sandbox = %q", prov.ID, CwdInherit, SandboxBwrap)
	}
	probe := r.probe
	if probe == nil {
		probe = probeHostPath
	}
	wt := resolveHostPath(req.WorktreeRoot)
	main := ""
	if r.MainSocketPath != "" {
		main = resolveHostPath(r.MainSocketPath)
	}
	// guard rejects any mount source that is, or contains, the main socket.
	guard := func(src string) error {
		if main == "" {
			return nil
		}
		if rs := resolveHostPath(src); rs == main || strings.HasPrefix(main, strings.TrimSuffix(rs, "/")+"/") {
			return fmt.Errorf("acp: refusing to mount %q into sandbox: it contains the main daemon socket %q", src, main)
		}
		return nil
	}
	if main != "" && resolveHostPath(req.WorkerSocket) == main {
		return nil, nil, fmt.Errorf("acp: worker socket %q is the main daemon socket", req.WorkerSocket)
	}

	// Resolve the provider executable once on the host; the sandbox runs that
	// exact path, so its PATH cannot select a different binary.
	resolveExe := r.resolveExe
	if resolveExe == nil {
		resolveExe = resolveExecutable
	}
	launch := prov.LaunchCommand(wt)
	exe, err := resolveExe(launch.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("acp: provider %q: resolve %q: %w", prov.ID, launch.Path, err)
	}

	args = []string{
		"--unshare-pid", "--unshare-ipc", "--unshare-uts",
		"--die-with-parent", "--new-session",
	}
	if prov.SandboxNetwork == SandboxNetworkNone {
		args = append(args, "--unshare-net")
	}
	args = append(args, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--tmpfs", "/run")

	for _, p := range sandboxROPaths {
		exists, link := probe(p)
		switch {
		case !exists:
		case link != "" && filepath.Dir(p) == "/":
			args = append(args, "--symlink", link, p)
		default:
			if err := guard(p); err != nil {
				return nil, nil, err
			}
			args = append(args, "--ro-bind", p, p)
		}
	}

	senv := sandboxEnv(prov.Env)
	if home := senv["HOME"]; filepath.IsAbs(home) {
		args = append(args, "--dir", home)
	}

	// Binaries outside the standard roots (provider, tend bridge) and any
	// user-requested paths are mounted read-only at their real paths.
	binDirs := executableDirs(exe)
	extras := slices.Concat(r.ExtraROBinds, prov.SandboxROBinds, binDirs)
	seen := map[string]bool{wt: true}
	for _, p := range extras {
		p = resolveHostPath(p)
		if seen[p] || underAny(p, sandboxStdRoots) {
			continue
		}
		seen[p] = true
		if exists, _ := probe(p); exists {
			if err := guard(p); err != nil {
				return nil, nil, err
			}
			args = append(args, "--ro-bind", p, p)
		}
	}

	if err := guard(wt); err != nil {
		return nil, nil, err
	}
	if prov.EffectiveSandboxWriteMode() == SandboxWriteRW {
		args = append(args, "--bind", wt, wt)
	} else {
		args = append(args, "--ro-bind", wt, wt)
	}

	// Only the scoped worker socket enters the sandbox, read-only: connect()
	// still works, but the host socket inode cannot be chmod'ed or replaced.
	args = append(args, "--dir", filepath.Dir(SandboxWorkerSocket), "--ro-bind", req.WorkerSocket, SandboxWorkerSocket)

	senv["PATH"] = sandboxPath(binDirs, senv["PATH"])
	senv["TEND_SOCKET"] = SandboxWorkerSocket
	keys := make([]string, 0, len(senv))
	for k := range senv {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		env = append(env, k+"="+senv[k])
	}
	if env == nil {
		env = []string{}
	}

	chdir := wt
	if launch.Dir != "" && underAny(launch.Dir, []string{wt}) {
		chdir = launch.Dir
	}
	args = append(args, "--chdir", chdir, "--", exe)
	args = append(args, launch.Args...)
	return args, env, nil
}

// resolveHostPath returns p with symlinks resolved, falling back to the
// absolute, cleaned path when it does not exist.
func resolveHostPath(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

// resolveExecutable finds command on the host (exec.LookPath) as an absolute path.
func resolveExecutable(command string) (string, error) {
	p, err := exec.LookPath(command)
	if err != nil {
		return "", err
	}
	return filepath.Abs(p)
}

// executableDirs returns the directories that must be visible for the resolved
// absolute executable to run: its own and, if it is a symlink, its target's.
func executableDirs(exe string) []string {
	dirs := []string{filepath.Dir(exe)}
	if real, err := filepath.EvalSymlinks(exe); err == nil && filepath.Dir(real) != dirs[0] {
		dirs = append(dirs, filepath.Dir(real))
	}
	return dirs
}

// sandboxEnv builds the sandbox environment: a fixed passthrough allowlist from
// the daemon's environment, then the provider's explicit "K=V" overrides. The
// ambient environment never leaks in wholesale — in particular a host
// TEND_SOCKET naming the main daemon socket.
func sandboxEnv(overrides []string) map[string]string {
	env := make(map[string]string)
	for _, k := range sandboxEnvPassthrough {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	for _, kv := range overrides {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			env[k] = v
		}
	}
	return env
}

// sandboxPath returns the sandbox PATH: standard dirs, then extra binary dirs,
// unless the provider overrode PATH explicitly.
func sandboxPath(binDirs []string, override string) string {
	if override != "" {
		return override
	}
	return strings.Join(slices.Concat([]string{"/usr/local/bin", "/usr/bin", "/bin"}, binDirs), ":")
}

func underAny(p string, roots []string) bool {
	for _, r := range roots {
		if p == r || strings.HasPrefix(p, r+"/") {
			return true
		}
	}
	return false
}

func probeHostPath(p string) (bool, string) {
	fi, err := os.Lstat(p)
	if err != nil {
		return false, ""
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(p)
		if err != nil {
			return false, ""
		}
		return true, target
	}
	return true, ""
}

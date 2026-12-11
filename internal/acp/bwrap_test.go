package acp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeHost describes a host filesystem for BuildArgs: paths present, and
// top-level symlinks with their targets.
func fakeHost(present map[string]string) func(string) (bool, string) {
	return func(p string) (bool, string) {
		target, ok := present[p]
		return ok, target
	}
}

func testRunner(present map[string]string, extra ...string) *BwrapRunner {
	return &BwrapRunner{
		ExtraROBinds: extra,
		lookPath:     func(s string) (string, error) { return "/usr/bin/" + s, nil },
		resolveExe: func(s string) (string, error) {
			if filepath.IsAbs(s) {
				return s, nil
			}
			return "/usr/bin/" + s, nil
		},
		probe: fakeHost(present),
	}
}

func testReq(mode SandboxWriteMode) SpawnRequest {
	return SpawnRequest{
		Provider: Provider{
			ID: "p", Command: "/usr/bin/agent", Args: []string{"acp", "--x"},
			CwdMode: CwdWorkspace, Sandbox: SandboxBwrap, SandboxWriteMode: mode,
		},
		WorktreeRoot: "/work/repo",
		WorkerSocket: "/run/user/1000/tend/worker.sock",
	}
}

// hasSeq reports whether args contains the consecutive sequence seq.
func hasSeq(args []string, seq ...string) bool {
	for i := 0; i+len(seq) <= len(args); i++ {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

func mustBuild(t *testing.T, r *BwrapRunner, req SpawnRequest) []string {
	t.Helper()
	args, err := r.BuildArgs(req)
	if err != nil {
		t.Fatalf("BuildArgs: %v", err)
	}
	return args
}

func TestBuildArgsIsolationBasics(t *testing.T) {
	args := mustBuild(t, testRunner(nil), testReq(""))
	for _, f := range []string{"--unshare-pid", "--unshare-ipc", "--unshare-uts", "--die-with-parent", "--new-session"} {
		if !slices.Contains(args, f) {
			t.Errorf("missing %s in %v", f, args)
		}
	}
	for _, seq := range [][]string{
		{"--proc", "/proc"}, {"--dev", "/dev"}, {"--tmpfs", "/tmp"}, {"--tmpfs", "/run"},
		{"--chdir", "/work/repo", "--", "/usr/bin/agent", "acp", "--x"},
	} {
		if !hasSeq(args, seq...) {
			t.Errorf("missing %v in %v", seq, args)
		}
	}
	if slices.Contains(args, "--unshare-net") {
		t.Error("network must be shared by default")
	}
}

func TestBuildArgsWriteModes(t *testing.T) {
	for _, tc := range []struct {
		mode            SandboxWriteMode
		want, notWant   string
		wantMountOnRepo []string
		forbiddenOnRepo []string
	}{
		{"", "--ro-bind", "--bind", []string{"--ro-bind", "/work/repo", "/work/repo"}, []string{"--bind", "/work/repo", "/work/repo"}},
		{SandboxWriteRO, "--ro-bind", "--bind", []string{"--ro-bind", "/work/repo", "/work/repo"}, []string{"--bind", "/work/repo", "/work/repo"}},
		{SandboxWriteRW, "--bind", "--ro-bind", []string{"--bind", "/work/repo", "/work/repo"}, []string{"--ro-bind", "/work/repo", "/work/repo"}},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			args := mustBuild(t, testRunner(nil), testReq(tc.mode))
			if !hasSeq(args, tc.wantMountOnRepo...) {
				t.Errorf("want %v in %v", tc.wantMountOnRepo, args)
			}
			if hasSeq(args, tc.forbiddenOnRepo...) {
				t.Errorf("unexpected %v in %v", tc.forbiddenOnRepo, args)
			}
		})
	}
}

func TestBuildArgsWorkerSocketOnly(t *testing.T) {
	req := testReq("")
	args := mustBuild(t, testRunner(nil), req)
	if !hasSeq(args, "--dir", "/run/tend", "--ro-bind", req.WorkerSocket, SandboxWorkerSocket) {
		t.Errorf("worker socket not bound to %s: %v", SandboxWorkerSocket, args)
	}
	// The worker socket is the only socket mounted, and its bind comes after
	// the /run tmpfs so it is not hidden.
	if slices.Index(args, "/run/tend") < slices.Index(args, "/run") {
		t.Error("/run/tend created before /run tmpfs")
	}
	for i, a := range args {
		if strings.HasSuffix(a, "tend.sock") {
			t.Errorf("main daemon socket leaked at arg %d: %v", i, args)
		}
	}
}

func TestBuildArgsRejectsBadInputs(t *testing.T) {
	r := testRunner(nil)
	t.Run("empty worker socket", func(t *testing.T) {
		req := testReq("")
		req.WorkerSocket = ""
		if _, err := r.BuildArgs(req); !errors.Is(err, ErrNoWorkerSocket) {
			t.Fatalf("err = %v, want ErrNoWorkerSocket", err)
		}
	})
	t.Run("relative worker socket", func(t *testing.T) {
		req := testReq("")
		req.WorkerSocket = "worker.sock"
		if _, err := r.BuildArgs(req); err == nil {
			t.Fatal("want error")
		}
	})
	for _, wt := range []string{"", "relative/wt"} {
		t.Run("worktree "+wt, func(t *testing.T) {
			req := testReq("")
			req.WorktreeRoot = wt
			if _, err := r.BuildArgs(req); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestBuildArgsSystemPathsOnlyWhenPresent(t *testing.T) {
	r := testRunner(map[string]string{
		"/usr": "", "/etc/ssl": "", "/etc/resolv.conf": "", "/nix": "",
		"/bin": "usr/bin", "/lib64": "usr/lib64",
	})
	args := mustBuild(t, r, testReq(""))
	for _, p := range []string{"/usr", "/etc/ssl", "/etc/resolv.conf", "/nix"} {
		if !hasSeq(args, "--ro-bind", p, p) {
			t.Errorf("missing ro-bind %s", p)
		}
	}
	for _, p := range []string{"/bin", "/lib64"} {
		if !hasSeq(args, "--symlink", map[string]string{"/bin": "usr/bin", "/lib64": "usr/lib64"}[p], p) {
			t.Errorf("missing symlink for %s: %v", p, args)
		}
	}
	for _, p := range []string{"/sbin", "/lib", "/etc/hosts", "/etc/pki"} {
		if slices.Contains(args, p) {
			t.Errorf("absent path %s should not be mounted", p)
		}
	}
}

func TestBuildArgsExtraBinds(t *testing.T) {
	r := testRunner(map[string]string{"/opt/tools": "", "/home/u/.nvm": "", "/opt/agent": ""}, "/opt/tools", "/usr/share/tend")
	req := testReq("")
	req.Provider.Command = "/opt/agent/bin/agent"
	req.Provider.SandboxROBinds = []string{"/home/u/.nvm", "/missing"}
	args := mustBuild(t, r, req)

	for _, p := range []string{"/opt/tools", "/home/u/.nvm"} {
		if !hasSeq(args, "--ro-bind", p, p) {
			t.Errorf("missing extra bind %s: %v", p, args)
		}
	}
	if slices.Contains(args, "/usr/share/tend") {
		t.Error("path under a standard root needs no extra bind")
	}
	if slices.Contains(args, "/missing") {
		t.Error("nonexistent extra bind must be skipped")
	}
	// Provider binary dir is not probed as present here, so it is skipped, but
	// when it exists it must be mounted and put on PATH.
	r = testRunner(map[string]string{"/opt/agent/bin": ""})
	args = mustBuild(t, r, req)
	if !hasSeq(args, "--ro-bind", "/opt/agent/bin", "/opt/agent/bin") {
		t.Errorf("provider binary dir not mounted: %v", args)
	}
	if _, env, _ := r.BuildLaunch(req); !slices.Contains(env, "PATH=/usr/local/bin:/usr/bin:/bin:/opt/agent/bin") {
		t.Errorf("PATH missing provider dir: %v", env)
	}
}

func TestBuildArgsNetworkNone(t *testing.T) {
	req := testReq("")
	req.Provider.SandboxNetwork = SandboxNetworkNone
	if !slices.Contains(mustBuild(t, testRunner(nil), req), "--unshare-net") {
		t.Error("sandbox_network=none must add --unshare-net")
	}
	req.Provider.SandboxNetwork = SandboxNetworkAllow
	if slices.Contains(mustBuild(t, testRunner(nil), req), "--unshare-net") {
		t.Error("sandbox_network=allow must keep the network")
	}
}

// launchEnv returns the sandbox environment BuildLaunch hands bwrap as a map.
func launchEnv(t *testing.T, r *BwrapRunner, req SpawnRequest) map[string]string {
	t.Helper()
	_, env, err := r.BuildLaunch(req)
	if err != nil {
		t.Fatalf("BuildLaunch: %v", err)
	}
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestBuildArgsScrubsEnvironment(t *testing.T) {
	t.Setenv("TEND_SOCKET", "/run/user/1000/tend/tend.sock")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "hunter2")
	t.Setenv("ANTHROPIC_API_KEY", "host-key")
	t.Setenv("LANG", "C.UTF-8")
	t.Setenv("HOME", "/home/u")

	req := testReq("")
	req.Provider.Env = []string{"MY_FLAG=1", "TEND_SOCKET=/evil/main.sock", "EMPTYVAL="}
	args := mustBuild(t, testRunner(nil), req)
	env := launchEnv(t, testRunner(nil), req)

	if env["TEND_SOCKET"] != SandboxWorkerSocket {
		t.Errorf("TEND_SOCKET = %q, want %q", env["TEND_SOCKET"], SandboxWorkerSocket)
	}
	for _, k := range []string{"AWS_SECRET_ACCESS_KEY", "ANTHROPIC_API_KEY"} {
		if _, ok := env[k]; ok {
			t.Errorf("host variable %s leaked into sandbox", k)
		}
	}
	if env["MY_FLAG"] != "1" || env["LANG"] != "C.UTF-8" || env["HOME"] != "/home/u" {
		t.Errorf("expected provider overrides and allowlisted vars, got %v", env)
	}
	if v, ok := env["EMPTYVAL"]; !ok || v != "" {
		t.Errorf("empty override lost: %v", env)
	}
	if !hasSeq(args, "--dir", "/home/u") {
		t.Error("HOME dir should be created inside the sandbox")
	}
	if slices.Contains(args, "--setenv") || slices.Contains(args, "--clearenv") {
		t.Errorf("env must not travel in argv: %v", args)
	}
}

func TestBuildArgsRespectsProviderPATH(t *testing.T) {
	req := testReq("")
	req.Provider.Env = []string{"PATH=/custom/bin"}
	if got := launchEnv(t, testRunner(nil), req)["PATH"]; got != "/custom/bin" {
		t.Errorf("PATH = %q, want provider override", got)
	}
}

func TestCheckMissingBwrap(t *testing.T) {
	r := &BwrapRunner{BwrapPath: "definitely-not-bwrap-xyz"}
	if _, err := r.Check(); !errors.Is(err, ErrBwrapUnavailable) {
		t.Fatalf("Check err = %v, want ErrBwrapUnavailable", err)
	}
	_, err := r.Spawn(context.Background(), testReq(""))
	if !errors.Is(err, ErrBwrapUnavailable) {
		t.Fatalf("Spawn err = %v, want ErrBwrapUnavailable", err)
	}
	if !strings.Contains(err.Error(), "definitely-not-bwrap-xyz") {
		t.Errorf("error should name the binary: %v", err)
	}
}

func TestSpawnRejectsEmptyWorkerSocketBeforeLaunch(t *testing.T) {
	r := testRunner(nil)
	req := testReq("")
	req.WorkerSocket = ""
	if _, err := r.Spawn(context.Background(), req); !errors.Is(err, ErrNoWorkerSocket) {
		t.Fatalf("err = %v, want ErrNoWorkerSocket", err)
	}
}

// TestSpawnRunsBwrapBinary drives Spawn against a fake bwrap script that records
// its argv and then execs the test binary as a fake ACP agent, so no kernel
// namespace privileges are required.
func TestSpawnRunsBwrapBinary(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	argvFile := filepath.Join(dir, "argv")
	script := filepath.Join(dir, "fake-bwrap")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argvFile + "'\nTEND_FAKE_ACP=respond exec '" + exe + "'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	r := &BwrapRunner{BwrapPath: script, probe: fakeHost(nil), resolveExe: func(s string) (string, error) { return s, nil }}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := testReq("")
	req.InitParams = InitializeParams{ProtocolVersion: ProtocolVersion}
	cl, err := r.Spawn(ctx, req)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer func() { _ = cl.Close() }()
	if cl.PID() == 0 {
		t.Error("expected a running process")
	}
	got, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("fake bwrap did not run: %v", err)
	}
	if lines := strings.Split(strings.TrimSpace(string(got)), "\n"); !slices.Contains(lines, SandboxWorkerSocket) || !slices.Contains(lines, "--unshare-pid") {
		t.Errorf("argv not passed to bwrap: %q", got)
	}
}

func TestMultiRunnerDispatchesBwrap(t *testing.T) {
	var gotMode []SandboxMode
	rec := func(mode SandboxMode) Runner {
		return RunnerFunc(func(_ context.Context, req SpawnRequest) (*Client, error) {
			gotMode = append(gotMode, mode)
			return nil, errors.New("stub")
		})
	}
	mr := NewMultiRunner()
	mr.Register(SandboxNone, rec(SandboxNone))
	mr.Register(SandboxBwrap, rec(SandboxBwrap))

	for _, sb := range []SandboxMode{SandboxBwrap, SandboxNone, ""} {
		req := testReq("")
		req.Provider.Sandbox = sb
		_, _ = mr.Spawn(context.Background(), req)
	}
	want := []SandboxMode{SandboxBwrap, SandboxNone, SandboxNone}
	if !slices.Equal(gotMode, want) {
		t.Errorf("dispatch = %v, want %v", gotMode, want)
	}

	// Real BwrapRunner registered: an empty worker socket is rejected through
	// the dispatcher rather than falling back to an unsandboxed spawn.
	mr.Register(SandboxBwrap, testRunner(nil))
	req := testReq("")
	req.WorkerSocket = ""
	if _, err := mr.Spawn(context.Background(), req); !errors.Is(err, ErrNoWorkerSocket) {
		t.Errorf("err = %v, want ErrNoWorkerSocket", err)
	}

	// Without a registration the mode is unsupported, never silently local.
	mr.Register(SandboxBwrap, nil)
	if _, err := mr.Spawn(context.Background(), testReq("")); !errors.Is(err, ErrUnsupportedSandbox) {
		t.Errorf("err = %v, want ErrUnsupportedSandbox", err)
	}
}

func TestParseBwrapSandboxFields(t *testing.T) {
	cfg, err := Parse([]byte(`
[[acp.providers]]
id = "p"
command = "agent"
sandbox = "bwrap"
sandbox_write_mode = "rw"
sandbox_network = "none"
sandbox_ro_binds = ["/opt/node"]
enabled = true
`))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.ACP.Providers[0]
	if p.SandboxNetwork != SandboxNetworkNone || p.EffectiveSandboxWriteMode() != SandboxWriteRW || !slices.Equal(p.SandboxROBinds, []string{"/opt/node"}) {
		t.Errorf("parsed %+v", p)
	}
	for name, body := range map[string]string{
		"bad network":   `sandbox_network = "lan"`,
		"relative bind": `sandbox_ro_binds = ["rel"]`,
	} {
		if _, err := Parse([]byte("[[acp.providers]]\nid=\"p\"\ncommand=\"a\"\n" + body + "\n")); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestBuildLaunchKeepsSecretsOutOfArgv(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	req := testReq("")
	req.Provider.Env = []string{"API_KEY=s3cr3t-value", "TOKEN=tok-123"}
	r := testRunner(nil)
	args, env, err := r.BuildLaunch(req)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range args {
		if strings.Contains(a, "s3cr3t-value") || strings.Contains(a, "tok-123") {
			t.Errorf("secret leaked into argv: %q", a)
		}
	}
	if !slices.Contains(env, "API_KEY=s3cr3t-value") || !slices.Contains(env, "TEND_SOCKET="+SandboxWorkerSocket) {
		t.Errorf("env missing entries: %v", env)
	}
}

func TestBuildArgsRejectsMainSocketMounts(t *testing.T) {
	const main = "/run/user/1000/tend/tend.sock"
	present := map[string]string{"/run/user/1000": "", "/run/user/1000/tend": "", "/opt/x": ""}
	for name, mod := range map[string]func(*BwrapRunner, *SpawnRequest){
		"worktree is ancestor": func(_ *BwrapRunner, q *SpawnRequest) { q.WorktreeRoot = "/run/user/1000" },
		"ro bind is ancestor":  func(_ *BwrapRunner, q *SpawnRequest) { q.Provider.SandboxROBinds = []string{"/run/user/1000/tend"} },
		"extra bind is ancestor": func(r *BwrapRunner, _ *SpawnRequest) {
			r.ExtraROBinds = []string{"/run/user/1000"}
		},
		"provider dir is ancestor": func(_ *BwrapRunner, q *SpawnRequest) { q.Provider.Command = "/run/user/1000/tend/agent" },
		"worker is main socket":    func(_ *BwrapRunner, q *SpawnRequest) { q.WorkerSocket = main },
	} {
		t.Run(name, func(t *testing.T) {
			r := testRunner(present)
			r.MainSocketPath = main
			req := testReq("")
			mod(r, &req)
			if _, err := r.BuildArgs(req); err == nil {
				t.Fatal("want error")
			}
		})
	}
	t.Run("symlinked worktree resolves to ancestor", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(t.TempDir(), "wt")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		r := testRunner(nil)
		r.MainSocketPath = filepath.Join(dir, "tend.sock")
		req := testReq("")
		req.WorktreeRoot = link
		if _, err := r.BuildArgs(req); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("unrelated mounts ok", func(t *testing.T) {
		r := testRunner(present)
		r.MainSocketPath = main
		if _, err := r.BuildArgs(testReq("")); err != nil {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestBuildArgsUsesResolvedProviderPath(t *testing.T) {
	r := testRunner(map[string]string{"/opt/agent/bin": ""})
	r.resolveExe = func(string) (string, error) { return "/opt/agent/bin/agent", nil }
	req := testReq("")
	req.Provider.Command = "agent"
	args := mustBuild(t, r, req)
	if !hasSeq(args, "--", "/opt/agent/bin/agent", "acp", "--x") {
		t.Errorf("resolved path not used after --: %v", args)
	}
	if !hasSeq(args, "--ro-bind", "/opt/agent/bin", "/opt/agent/bin") {
		t.Errorf("resolved dir not mounted: %v", args)
	}
	r.resolveExe = func(string) (string, error) { return "", errors.New("not found") }
	if _, err := r.BuildArgs(req); err == nil {
		t.Error("unresolvable provider must fail")
	}
}

func TestBuildArgsRejectsInheritCwd(t *testing.T) {
	req := testReq("")
	req.Provider.CwdMode = CwdInherit
	if _, err := testRunner(nil).BuildArgs(req); err == nil {
		t.Fatal("want error for cwd_mode inherit")
	}
}

func TestParseRejectsBwrapInheritCwd(t *testing.T) {
	_, err := Parse([]byte("[[acp.providers]]\nid=\"p\"\ncommand=\"a\"\nsandbox=\"bwrap\"\ncwd_mode=\"inherit\"\n"))
	if err == nil || !strings.Contains(err.Error(), "cwd_mode") {
		t.Fatalf("err = %v", err)
	}
	if _, err := Parse([]byte("[[acp.providers]]\nid=\"p\"\ncommand=\"a\"\ncwd_mode=\"inherit\"\n")); err != nil {
		t.Fatalf("unsandboxed inherit must stay valid: %v", err)
	}
}

func TestSpawnAttachesBwrapStderrAndScrubsEnv(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env")
	script := filepath.Join(dir, "fake-bwrap")
	body := "#!/bin/sh\nenv > '" + envFile + "'\necho 'bwrap: setting up uid map: Permission denied \033[31m'  >&2\necho leaked-s3cr3t >&2\nexit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_SECRET_ACCESS_KEY", "hostsecret")
	r := &BwrapRunner{BwrapPath: script, probe: fakeHost(nil), resolveExe: func(s string) (string, error) { return s, nil }}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := testReq("")
	req.Provider.Env = []string{"API_KEY=leaked-s3cr3t"}
	req.InitParams = InitializeParams{ProtocolVersion: ProtocolVersion}
	_, err := r.Spawn(ctx, req)
	if err == nil {
		t.Fatal("want error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "setting up uid map") || strings.Contains(msg, "leaked-s3cr3t") || strings.Contains(msg, "\x1b") {
		t.Errorf("error not sanitized/annotated: %q", msg)
	}
	got, _ := os.ReadFile(envFile)
	if !strings.Contains(string(got), "API_KEY=leaked-s3cr3t") || strings.Contains(string(got), "hostsecret") {
		t.Errorf("bwrap env wrong: %q", got)
	}
}

func TestBoundedBuffer(t *testing.T) {
	b := &boundedBuffer{max: 4}
	_, _ = b.Write([]byte("abc"))
	_, _ = b.Write([]byte("defg"))
	if b.String() != "abcd" {
		t.Errorf("got %q", b.String())
	}
}

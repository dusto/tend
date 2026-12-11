package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const deployDir = "../../deploy"

func readDeploy(t *testing.T, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(deployDir, rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// manifest is the subset of a Deployment this test inspects.
type manifest struct {
	Spec struct {
		Template struct {
			Spec struct {
				RuntimeClassName             string `yaml:"runtimeClassName"`
				AutomountServiceAccountToken *bool  `yaml:"automountServiceAccountToken"`
				SecurityContext              struct {
					RunAsNonRoot *bool `yaml:"runAsNonRoot"`
					RunAsUser    int   `yaml:"runAsUser"`
					SeccompType  struct {
						Type string `yaml:"type"`
					} `yaml:"seccompProfile"`
				} `yaml:"securityContext"`
				Containers []struct {
					Args            []string `yaml:"args"`
					SecurityContext struct {
						Privileged               *bool `yaml:"privileged"`
						AllowPrivilegeEscalation *bool `yaml:"allowPrivilegeEscalation"`
						ReadOnlyRootFilesystem   *bool `yaml:"readOnlyRootFilesystem"`
						Capabilities             struct {
							Drop []string `yaml:"drop"`
						} `yaml:"capabilities"`
					} `yaml:"securityContext"`
					Resources struct {
						Requests map[string]string `yaml:"requests"`
						Limits   map[string]string `yaml:"limits"`
					} `yaml:"resources"`
				} `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

func isFalse(b *bool) bool { return b != nil && !*b }
func isTrue(b *bool) bool  { return b != nil && *b }

func TestManifestsParse(t *testing.T) {
	for _, f := range []string{"namespace.yaml", "runtimeclass-gvisor.yaml", "deployment.yaml", "service.yaml", "networkpolicy.yaml", "kustomization.yaml"} {
		dec := yaml.NewDecoder(strings.NewReader(string(readDeploy(t, "k8s/"+f))))
		n := 0
		for {
			var doc map[string]any
			err := dec.Decode(&doc)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("%s: decode document %d: %v", f, n, err)
			}
			if doc["apiVersion"] == nil || doc["kind"] == nil {
				t.Errorf("%s: document %d missing apiVersion/kind", f, n)
			}
			n++
		}
		if n == 0 {
			t.Errorf("%s: no YAML documents", f)
		}
	}
}

func TestNamespaceEnforcesRestrictedPSS(t *testing.T) {
	if !strings.Contains(string(readDeploy(t, "k8s/namespace.yaml")), "pod-security.kubernetes.io/enforce: restricted") {
		t.Error("namespace must enforce the restricted Pod Security Standard")
	}
}

func TestDeploymentHardening(t *testing.T) {
	var m manifest
	if err := yaml.Unmarshal(readDeploy(t, "k8s/deployment.yaml"), &m); err != nil {
		t.Fatal(err)
	}
	ps := m.Spec.Template.Spec
	if ps.RuntimeClassName != "gvisor" {
		t.Errorf("runtimeClassName = %q, want gvisor", ps.RuntimeClassName)
	}
	if !isFalse(ps.AutomountServiceAccountToken) {
		t.Error("automountServiceAccountToken must be false")
	}
	if !isTrue(ps.SecurityContext.RunAsNonRoot) || ps.SecurityContext.RunAsUser != 10001 {
		t.Error("pod must run as non-root UID 10001")
	}
	if ps.SecurityContext.SeccompType.Type != "RuntimeDefault" {
		t.Error("pod seccompProfile must be RuntimeDefault")
	}
	if len(ps.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(ps.Containers))
	}
	c := ps.Containers[0]
	sc := c.SecurityContext
	if !isFalse(sc.Privileged) || !isFalse(sc.AllowPrivilegeEscalation) || !isTrue(sc.ReadOnlyRootFilesystem) {
		t.Error("container must set privileged=false, allowPrivilegeEscalation=false, readOnlyRootFilesystem=true")
	}
	if !slices.Equal(sc.Capabilities.Drop, []string{"ALL"}) {
		t.Errorf("capabilities.drop = %v, want [ALL]", sc.Capabilities.Drop)
	}
	for _, r := range []string{"cpu", "memory", "ephemeral-storage"} {
		if c.Resources.Requests[r] == "" || c.Resources.Limits[r] == "" {
			t.Errorf("resources must set %s request and limit", r)
		}
	}
}

// TestDeploymentFlagsMatchRunner ensures every flag in the manifest exists in
// the real CLI and that the runner's fail-closed requirements are satisfied.
func TestDeploymentFlagsMatchRunner(t *testing.T) {
	var m manifest
	if err := yaml.Unmarshal(readDeploy(t, "k8s/deployment.yaml"), &m); err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, f := range newApp().Flags {
		for _, n := range f.Names() {
			known[n] = true
		}
	}
	seen := map[string]bool{}
	for _, a := range m.Spec.Template.Spec.Containers[0].Args {
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "--") || !known[name] {
			t.Errorf("arg %q is not a tend-runner flag", a)
		}
		seen[name] = true
	}
	if !slices.Contains(m.Spec.Template.Spec.Containers[0].Args, "--worker-socket=/run/tend/sock/worker.sock") {
		t.Error("worker socket must live in the runner-owned subdirectory /run/tend/sock")
	}
	for _, req := range []string{"listen", "tls-cert", "tls-key", "tls-client-ca", "worktree-root", "worker-socket", "provider-allowlist"} {
		if !seen[req] {
			t.Errorf("deployment missing --%s", req)
		}
	}
	if seen["insecure"] {
		t.Error("deployment must not use --insecure")
	}
}

func TestContainerfile(t *testing.T) {
	cf := string(readDeploy(t, "tend-runner/Containerfile"))
	for _, want := range []string{
		"CGO_ENABLED=0",
		"./cmd/tend-runner",
		"./cmd/tend ",
		"USER 10001:10001",
		"EXPOSE 7443",
		"ENTRYPOINT [\"/usr/local/bin/tend-runner\"]",
	} {
		if !strings.Contains(cf, want) {
			t.Errorf("Containerfile missing %q", want)
		}
	}
	var stages, instr int
	for _, l := range strings.Split(cf, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "FROM ") {
			stages++
		}
		if l != "" && !strings.HasPrefix(l, "#") {
			instr++
		}
	}
	if stages != 2 {
		t.Errorf("FROM stages = %d, want 2 (multi-stage)", stages)
	}
	if strings.Contains(cf, "USER root") {
		t.Error("Containerfile must not switch to root")
	}
	if instr == 0 {
		t.Error("Containerfile has no instructions")
	}
}

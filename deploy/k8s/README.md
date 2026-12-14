# tend-runner on Kubernetes + gVisor

Runs the remote ACP runner (G-0007 R4) in a hardened
pod: gVisor (`runtimeClassName: gvisor`), non-root UID 10001, read-only rootfs, no service
account token, default-deny `NetworkPolicy`, and mandatory mTLS.

## 1. Pull or build the image

Published multi-arch (`linux/amd64`, `linux/arm64`) release images are pushed to GHCR on every
`v*` release tag with GitHub Artifact Attestations:

```sh
gh attestation verify oci://ghcr.io/dusto/tend-runner:v0.2.0 --repo dusto/tend
podman pull ghcr.io/dusto/tend-runner:v0.2.0
```

To build a local development image from source instead:

```sh
podman build -f deploy/tend-runner/Containerfile -t registry.example.com/tend-runner:dev .
podman push registry.example.com/tend-runner:dev
```

The image contains `tend-runner` and `tend` (the `tend mcp` bridge) only. Add provider CLIs
by deriving an image (e.g. `FROM ghcr.io/dusto/tend-runner:v0.2.0`) or mounting them read-only;
see the comments in the Containerfile. Then update `image:` and the `--provider-allowlist`
flags in `deployment.yaml`.

## 2. Generate mTLS certificates

Generate keys outside the git checkout so private keys are never created in the repo:

```sh
CERT_DIR="${XDG_STATE_HOME:-$HOME/.local/state}/tend-runner-certs"
install -d -m 0700 "$CERT_DIR"
umask 077
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 365 \
  -subj "/CN=tend-runner-ca" -keyout "$CERT_DIR/ca.key" -out "$CERT_DIR/ca.crt"

# Server (SANs must match what tendd dials)
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -subj "/CN=tend-runner" -keyout "$CERT_DIR/tls.key" -out "$CERT_DIR/server.csr"
openssl x509 -req -in "$CERT_DIR/server.csr" -CA "$CERT_DIR/ca.crt" -CAkey "$CERT_DIR/ca.key" \
  -CAcreateserial -days 90 \
  -extfile <(printf "subjectAltName=DNS:localhost,DNS:tend-runner.tend-runners.svc,IP:127.0.0.1\nextendedKeyUsage=serverAuth") \
  -out "$CERT_DIR/tls.crt"

# Client (tendd)
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -subj "/CN=tendd" -keyout "$CERT_DIR/client.key" -out "$CERT_DIR/client.csr"
openssl x509 -req -in "$CERT_DIR/client.csr" -CA "$CERT_DIR/ca.crt" -CAkey "$CERT_DIR/ca.key" \
  -CAcreateserial -days 90 \
  -extfile <(printf "extendedKeyUsage=clientAuth") -out "$CERT_DIR/client.crt"
```

## 3. Create the TLS secret

The namespace must exist first, and the Secret is deliberately not part of the kustomization.

```sh
kubectl apply -f deploy/k8s/namespace.yaml
kubectl -n tend-runners create secret generic tend-runner-tls \
  --from-file=tls.crt="$CERT_DIR/tls.crt" --from-file=tls.key="$CERT_DIR/tls.key" --from-file=ca.crt="$CERT_DIR/ca.crt"
```

Only the CA certificate goes in the Secret as `ca.crt`; clients must chain to it.

## 4. Deploy

```sh
kubectl apply -k deploy/k8s
kubectl -n tend-runners rollout status deploy/tend-runner
```

If your cluster already has a `gvisor` RuntimeClass, delete `runtimeclass-gvisor.yaml` from
`kustomization.yaml` first. Label the namespace of your gateway with
`tend.dev/runner-client=true` if it connects in-cluster (see `networkpolicy.yaml`).

## 5. Connect tendd

```sh
kubectl -n tend-runners port-forward svc/tend-runner 7443:7443
```

`port-forward` bypasses NetworkPolicy but not mTLS. For a private ingress, use a TCP/TLS
passthrough listener so client certificates reach the runner.

## 6. Verify isolation

```sh
kubectl -n tend-runners get pod -l app.kubernetes.io/name=tend-runner \
  -o jsonpath='{.items[0].spec.runtimeClassName}{"\n"}'          # gvisor
kubectl -n tend-runners logs deploy/tend-runner                  # "listening ... mtls=true"
```

Inside a debug session in the pod, `dmesg` under gVisor shows the runsc sentry banner rather than
the host kernel log. The runner reports `sandbox-kind=gvisor` via the `Health` RPC. Confirm
egress policy: from the pod, `169.254.169.254` and cluster IPs must be unreachable. (Requires a
CNI that enforces NetworkPolicy.)

## 7. Configure tend.toml

```toml
[[acp.providers]]
id = "claude"
command = "claude-agent-acp"      # must be on the runner's --provider-allowlist
sandbox = "remote"
runner_endpoint = "127.0.0.1:7443"
runner_ca_file = "/path/to/tend-runner-certs/ca.crt"
runner_cert_file = "/path/to/tend-runner-certs/client.crt"
runner_key_file = "/path/to/tend-runner-certs/client.key"
enabled = true
```

Set `runner_worker_socket` to match the manifest's `--worker-socket`:

```toml
runner_worker_socket = "/run/tend/sock/worker.sock"
```

The socket lives in `/run/tend/sock`, a directory tend-runner (UID 10001) creates with mode
0700, because Kubernetes mounts `/run/tend` itself as a root-owned emptyDir that the runner
refuses to use.

## Security boundaries

**TLS private key.** The Secret is mounted with `defaultMode: 0400`, but provider subprocesses
share tend-runner's UID and mounts, so a compromised provider can read `tls.key`. For
defense-in-depth in multi-tenant or untrusted clusters, terminate mTLS in a separate sidecar
that holds the TLS Secret, and run tend-runner without it:

- Sidecar (e.g. Envoy or a service-mesh proxy) mounts `tend-runner-tls`, requires client
  certificates signed by `ca.crt`, and forwards plaintext to `127.0.0.1:7443`.
- tend-runner runs with `--listen=127.0.0.1:7443 --insecure` and no `--tls-*` flags, and the
  `tls` volume mount is removed from its container.
- The sidecar's Service port replaces the runner's `7443` as the exposed port.

Kustomize patch sketch (add under `patches:` in `kustomization.yaml`; the sidecar image and
its config are yours to supply):

```yaml
- target: {kind: Deployment, name: tend-runner}
  patch: |-
    - op: replace
      path: /spec/template/spec/containers/0/args
      value:
        - --listen=127.0.0.1:7443
        - --insecure
        - --worktree-root=/worktree
        - --worker-socket=/run/tend/sock/worker.sock
        - --sandbox-kind=gvisor
        - --provider-allowlist=claude-agent-acp
    - op: remove
      path: /spec/template/spec/containers/0/volumeMounts/0   # the tls mount
    - op: add
      path: /spec/template/spec/containers/-
      value:
        name: mtls-proxy
        image: registry.example.com/mtls-proxy:dev   # e.g. envoy, listening on :7443
        ports: [{name: grpc, containerPort: 7443}]
        securityContext:
          allowPrivilegeEscalation: false
          readOnlyRootFilesystem: true
          runAsNonRoot: true
          runAsUser: 10002   # distinct UID so providers cannot read its files
          capabilities: {drop: ["ALL"]}
        volumeMounts:
          - {name: tls, mountPath: /etc/proxy/tls, readOnly: true}
```

Because the pod-level `fsGroup: 10001` grants group read on Secret files, also drop `fsGroup`
(or give the sidecar its own pod-level group) so the runner's UID cannot read the key. Replace
the runner's probes with ones that target the proxy's port.

**Egress.** `networkpolicy.yaml` allows TCP 443 to `0.0.0.0/0` except RFC 1918, link-local
(`169.254.0.0/16`), loopback, and RFC 6598 (`100.64.0.0/10`). It is IPv4 only. Clusters with
custom pod/service CIDRs or IPv6 should replace this rule with an explicit approved
egress-proxy CIDR and verify it against their CNI (test that cluster IPs and the metadata
endpoint are unreachable).

## Notes

- Probes are TCP: the gRPC probe cannot present a client certificate.
- Hardening fields and flag alignment with `cmd/tend-runner` are checked by
  `cmd/tend-runner/manifests_test.go`.

# Releasing

Releases are published by `.github/workflows/release.yml` on any `v*` SemVer tag
(pre-1.0 `v0.x` tags are marked prerelease):

- **GitHub Release archives** (built by [GoReleaser](https://goreleaser.com)):
  `tend_<ver>_<os>_<arch>.tar.gz` containing `tendd` and `tend` for all four Unix
  targets (`linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`), plus
  SHA-256 `checksums.txt`. The version is stamped into `internal/version` at build
  time (`tend --version`, and `tendd` logs it at startup).
- **Multi-arch `tend-runner` OCI image**:
  `ghcr.io/dusto/tend-runner:<tag>` (`linux/amd64`, `linux/arm64`) built from
  `deploy/tend-runner/Containerfile` with `internal/version.Version` stamped into
  both `tend-runner` and `tend`.
- **GitHub Artifact Attestations**: SLSA build provenance emitted via
  `actions/attest-build-provenance` for every release archive, `checksums.txt`,
  and the pushed `ghcr.io/dusto/tend-runner` OCI digest.

There are three ways to cut a release; all end in the `release` workflow running
on an exact `v*` tag ref.

## 1. Merge a PR with a release label (the usual path)

Add one label to the PR before it merges:

| Label           | Bump  | Example        |
| --------------- | ----- | -------------- |
| `release:patch` | patch | v0.1.0 → v0.1.1 |
| `release:minor` | minor | v0.1.0 → v0.2.0 |
| `release:major` | major | v0.1.0 → v1.0.0 |

On merge, the `tag` workflow runs `.github/scripts/tag_release.py` to compute the
next version from the latest `v*` tag, push the annotated tag, and dispatch
`release.yml`. A PR with no release label does not release.

> One-time setup: create the labels in the repo, e.g.
> `gh label create release:patch release:minor release:major` (any color).

## 2. Trigger manually

Run the **tag** workflow from the Actions tab (or
`gh workflow run tag.yml -f bump=minor`) with a bump level. It tags and releases
the same way as the label path — useful for a release that isn't tied to a
single PR.

## 3. Push a tag yourself

A maintainer can push a tag directly and the `release` workflow builds it:

```sh
git tag -a v0.2.0 -m "Release v0.2.0"
git push origin v0.2.0
```

To re-run a release for an existing tag, dispatch the **release** workflow with
that tag selected as the ref.

## Verify published artifacts

```sh
# Verify a downloaded release archive or checksums.txt
gh attestation verify tend_0.2.0_linux_amd64.tar.gz --repo dusto/tend
gh attestation verify checksums.txt --repo dusto/tend

# Verify the published tend-runner OCI image
gh attestation verify oci://ghcr.io/dusto/tend-runner:v0.2.0 --repo dusto/tend
```

## Validate locally

```sh
python3 -m unittest discover -s .github/scripts -p 'test_*.py' -v
goreleaser check
goreleaser release --snapshot --clean
```

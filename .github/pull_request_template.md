## What changes

<!-- One or two sentences. Reference the tracking bead below (`Refs: tend-xxx`). -->

- Work item: `Refs: tend-xxx`
- OpenSpec Store change PR: `tend-planning/openspec/changes/<id>/` (PR: `<url>`)

## Checklist

- [ ] Behavior changed → linked OpenSpec change exists in `tend-planning` (or N/A: no behavior change)
- [ ] Permanent rules this depends on are **accepted** ADRs in `tend-planning` (link ADR PRs, decided first):
- [ ] Rules respected are cited by ID (`G-NNNN Rn`, `T-NNNN Rn`)
- [ ] No ADR files and no local `openspec/specs/` or `openspec/changes/` added to this repo (G-0008 R1)
- [ ] Cross-repo contract change? Contract spec merged in `tend-planning` first (G-0009 R4); `.architecture-version` bumped if pinned
- [ ] Local checks pass (`go build/test/vet`, `gofmt`, `golangci-lint`, `go generate` drift, `../tend-planning/scripts/check-adr-refs.sh .`)

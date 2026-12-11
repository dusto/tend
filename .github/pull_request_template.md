## What changes

<!-- One or two sentences. Reference the tracking bead below (`Refs: tend-xxx`). -->

Refs: <!-- tend-xxx -->

OpenSpec change: `openspec/changes/<id>/` (folded into `openspec/specs/` before merge)

## Checklist

- [ ] Behavior changed → spec delta included (or N/A: no behavior change)
- [ ] Permanent rules this depends on are **accepted** ADRs in `tend-planning` (link ADR PRs, decided first):
- [ ] Rules respected are cited by ID (`G-NNNN Rn`, `T-NNNN Rn`)
- [ ] No ADR files added to this repo (`docs/adr/` is forbidden; ADRs live in `tend-planning`)
- [ ] Cross-repo contract change? Contract merged + tagged in `tend-planning`; `.architecture-version` bumped
- [ ] Local checks pass (`go build/test/vet`, `gofmt`, `golangci-lint`, `go generate` drift, `../tend-planning/scripts/check-adr-refs.sh .`)

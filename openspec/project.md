# Project context: tend (`tendd` daemon, `tend` CLI, `tend-runner`)

- Role: provider of the daemon JSON-RPC 2.0 contract (`../tend-planning/design/contracts/daemon-jsonrpc.md`),
  scoped worker socket (`../tend-planning/design/contracts/worker-socket.md`), and remote runner
  gRPC contract (`../tend-planning/design/contracts/runner-grpc.md`); consumer of `editor.*`
  reverse RPCs served by `tend.nvim`.
- Constraints: accepted ADRs in `../tend-planning/adr/global/` (`G`) and
  `../tend-planning/adr/tend/` (`T`) — this repo holds no ADRs (G-0001 R1). Cite by ID
  (`G-NNNN Rn`, `T-NNNN Rn`) in every proposal and spec.
- New permanent rules: open an ADR PR in `tend-planning` and decide it before writing code.
- Changes: draft in `openspec/changes/<id>/` during a PR; fold deltas into `openspec/specs/`
  and remove the change folder before merge.
- Work tracking: beads in `../tend-planning/.beads/` (`BEADS_DIR=../tend-planning/.beads bd ...`,
  label `repo:tend`).

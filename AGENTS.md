# AGENTS.md

Entry point for any AI coding agent (Claude Code, Cursor, Codex, Copilot). Read in this order and stop
once you have what you need. Don't read everything up front, because it wastes tokens.

1. **`CLAUDE.md`**: the hard rules and how to work. **They apply to every agent, not only Claude.**
2. **`docs/tasks.md`**: what's done, what's next, and the acceptance criteria. Pick the first unchecked task
   in the current week.
3. **`docs/architecture.md`**: read only the section for your task (the section numbers are listed in `tasks.md`).

## Repo map (only what exists today)

| Path | What |
|---|---|
| `cmd/trikor/main.go` | entry point; the only place that wires concrete types |
| `internal/domain` | core types (§4). No internal imports. **Ask before changing.** |
| `internal/config` | `.trikor.yaml` defaults, strict decode, validation, `14d` durations |
| `internal/cli` | cobra commands: `version`, `config validate`, `scan`, `recommend`, `pr`, `report`, `mcp`, `check`, `verify`, `serve`; `pool.go` = bounded worker pool |
| `internal/collector/kube` | read-only workloads/HPAs/nodes; `CheckContext` allowlist (default `kind-gitsize`); reserved `in-cluster` context = pod service account |
| `internal/collector/prom` | stdlib Prometheus client + CPU/mem queries + optional DCGM GPU (`AttachGPU`) |
| `internal/pricing` | embedded gcp/aws/azure tables, Catalog blend, spot discount, `GPUIdleMonthly` (report-only) |
| `internal/schema` | versioned machine output (`-o json-v1`, `trikor.recommendations/v1`; `trikor.check/v1`, `trikor.baseline/v1`, `trikor.verification/v1`) + `Assumptions` (pricing, policy); reshapes recommender numbers only |
| `internal/verify` | `trikor verify`: PR baseline (`trikor.baseline/v1`) vs live cluster; statuses, regression rules, rollback suggestion; pure |
| `internal/guard` | `trikor check`: CI guardrail on manifest changes (no cluster); costs via `recommender.MonthlyRequestCost` only |
| `internal/quantity` | `Parse`: bounded `resource.ParseQuantity` for values read from repo files (huge exponents hang the original) |
| `internal/recommender` | **all numbers**: `Recommend` (§8 rules), `IdleMonthlyCost` |
| `internal/locator/{search,argocd,flux,helmlabels,helmprobe}` | workload → Git file; `locator.Chain` |
| `internal/patcher/{yamledit,manifest,helm,kustomize}` | minimal text edits (yamledit is the core) |
| `internal/validate` | before/after check: only target resources changed |
| `internal/gitops`, `internal/provider/{github,gitlab}` | temp clone via `git` CLI; PRs/MRs via net/http |
| `internal/prflow` | Plan (group per file) + Runner + deterministic PR body; optional `Explainer` |
| `internal/report` | waste audit HTML/MD/JSON + idle CPU/mem + idle GPU section |
| `internal/metrics` | Prometheus text format for `trikor serve` (`internal/cli/serve.go`); stdlib only; formats recommender numbers |
| `internal/mcpserver` | stdlib MCP over stdio (newline-delimited JSON-RPC); 7 tools behind interfaces (`check_manifests`, `verify_pr` return `internal/schema` documents, read-only); PR tool needs `AllowPR` |
| `internal/explain` | optional LLM PR-body rewrite (Anthropic via net/http); number check + redact; off by default |
| `internal/testutil` | `Golden()` helper (`-update` flag) |
| `charts/trikor` | Helm chart: `serve` Deployment + Service, ServiceMonitor, PrometheusRule, Grafana dashboard, opt-in PR CronJob; `make chart` |
| `Dockerfile` | multi-arch image (trikor + git + helm + kubectl); `make image` |
| `deploy/rbac` | standalone read-only ClusterRole |
| `test/fixtures/prom` | recorded Prometheus responses |
| `test/corpus` | `make corpus`: real-world GitOps repos (list in `repos.txt`, clones gitignored), `corpus` build tag |
| `test/golden/` | expected patcher outputs, PR body, report HTML |
| `Makefile` | `build test lint fmt vuln check chart` (`e2e` runs every command against the kind lab, `test/e2e/run.sh`; `corpus` runs the real-world repo suite) |
| `.goreleaser.yaml` | multi-OS binaries + Homebrew stub |
| `.github/workflows/ci.yml` | test, build, govulncheck, golangci-lint |

## Definition of done (every task)

- Tests are written first and are table-driven where there are several cases.
- `make test` and `make lint` are green. Paste any failures honestly; don't hide them.
- Tick the box in `docs/tasks.md` and add a one-line entry to its **Log**.
- Add any non-obvious decision to the **Decisions** section of `docs/tasks.md`.

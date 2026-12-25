# Changelog

## v0.1.3 (2026-12-26)

- Signed releases: keyless cosign signatures for `checksums.txt`, the container image and the Helm chart (see README "Verify a release").

## v0.1.2 (2026-12-26)

- Homebrew: `brew install trikorai/tap/trikor` (macOS and Linux, arm64 and amd64).

## v0.1.1 (2026-12-25)

- `trikor version` after `go install …@vX.Y.Z` reports the module version instead of `dev`.
- The container image reports the same version and build date as the release binaries.

## v0.1.0 (2026-12-25)

First public release.

- `scan`: workloads, usage and idle cost from Prometheus and node pricing.
- `recommend`: deterministic CPU/memory rightsizing with safety rules (OOM, throttling, HPA/VPA/KEDA
  awareness, per-PR reduction cap, policy profiles); `-o json-v1` versioned output.
- `pr`: pull requests against the file that owns each workload — raw manifests, Kustomize, Helm
  values, ArgoCD Applications, Flux Kustomizations/HelmReleases; GitHub and GitLab. Dry run by
  default.
- `report`: HTML / Markdown / JSON waste audit, including idle NVIDIA GPUs (report-only).
- `check`: CI cost guardrail for manifest changes, no cluster needed.
- `verify`: post-merge regression check from the PR's embedded baseline, with rollback PRs.
- `mcp`: read-only MCP server for Claude Code and Cursor; PR tool only with `--allow-pr`.
- `serve`: rescans on an interval and exposes `/metrics`, `/healthz`, `/readyz`.
- In-cluster mode through the reserved, allowlisted context `in-cluster`.
- Container image (linux/amd64, linux/arm64) on GHCR, with `git`, `helm` and `kubectl`.
- Helm chart (OCI on GHCR): hardened `serve` Deployment, ServiceMonitor, PrometheusRule, Grafana
  dashboard, optional PR CronJob.

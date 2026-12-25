# trikor

**Kubernetes rightsizing that stays in Git.**
trikor finds over-provisioned workloads, calculates safe CPU and memory values from real usage,
and opens a Pull Request against the exact Helm values, Kustomize overlay, or manifest that owns
each workload. No runtime mutation. No ArgoCD drift. Every change is a reviewable diff.

> **Status: pre-alpha, under active development.** Interfaces and flags will change.

---

## Why

Most cost tools either **show** you waste (dashboards that turn into a backlog nobody touches) or
**mutate** your cluster at runtime (webhooks that change requests behind Git's back, so ArgoCD shows
`OutOfSync` and nobody knows why a pod was OOMKilled at 3 AM).

trikor does neither. It behaves like a careful senior SRE: it reads metrics, works out the change,
finds the file that owns the workload, and opens a PR with the numbers and reasoning. You review and
merge, and your GitOps tool rolls it out as usual.

## How it works

```
cluster (read-only) ─┐
Prometheus ──────────┼─▶ recommender ─▶ locate file in Git ─▶ patch + validate ─▶ Pull Request
pricing ─────────────┘   (deterministic)  (ArgoCD/Flux/Helm/      (only resources
                                           Kustomize/manifest)     may change)
```

1. **Scan.** Reads workloads, HPAs, and usage history (p95/p99 CPU, peak memory, OOM kills, throttling).
2. **Recommend.** A deterministic, tested algorithm proposes new requests and limits with headroom,
   skips anything risky, and caps each reduction step.
3. **Locate.** Traces each workload to its source file through ArgoCD Applications, Flux, Helm labels,
   or a repository search.
4. **Patch and validate.** Edits only the `resources` fields while keeping comments and formatting,
   renders before and after, and refuses to open a PR if anything else changed.
5. **Open a PR.** Shows before and after values, usage evidence, monthly savings, confidence, and how
   to roll back.

## Safety model

- **Read-only cluster access.** The ClusterRole has only `get`/`list`/`watch`, and no access to secrets.
- **Dry run by default.** Nothing is written anywhere unless you pass `--create-pr`.
- **Conservative rules:**
  - Memory is never set below its observed peak.
  - No reductions for workloads that were OOMKilled or CPU-throttled.
  - Never fights an autoscaler: workloads under an active VPA (any mode but `Off`) are skipped,
    memory is never lowered when an HPA scales on memory, KEDA external triggers are not modeled,
    and if trikor can't check for VPA/KEDA it refuses instead of guessing.
  - CronJobs, Jobs and GPU workloads are report-only in v0.1. Per-kind policy profiles
    (`stateless`, `stateful`, `cronjob`, `jvm`, `gpu`) live in `.trikor.yaml`.
  - Each change is capped at 50% per PR.
  - HPA-aware: changes that would only trigger scale-out are skipped.
- **The AI never decides numbers.** The optional LLM explainer only writes the PR description from
  values the algorithm computed, using your own API key.
- **No telemetry.** Your data stays on your machine.

## Quickstart

Lab / pre-alpha: the kube context allowlist is `kind-gitsize` only until you widen it.

```bash
make build
./bin/trikor version

# Show waste per namespace and workload
./bin/trikor scan --context kind-gitsize --kubeconfig ~/.kube/gitsize-kind.yaml \
  --prometheus http://localhost:9090

# See recommendations
./bin/trikor recommend --context kind-gitsize --prometheus http://localhost:9090 -o table
# Machine-readable, versioned (assumptions, evidence, honest savings split)
./bin/trikor recommend --context kind-gitsize --prometheus http://localhost:9090 -o json-v1

# Shareable HTML audit (includes idle CPU/mem and idle GPU when DCGM is present)
./bin/trikor report --context kind-gitsize --prometheus http://localhost:9090 > report.html

# Preview diffs against your GitOps repo (dry run; never modifies your checkout)
./bin/trikor pr --context kind-gitsize --prometheus http://localhost:9090 --repo /path/to/gitops

# Open PRs (needs $GITHUB_TOKEN or GitLab + git.provider: gitlab)
./bin/trikor pr --context kind-gitsize --prometheus http://localhost:9090 \
  --repo github.com/acme/gitops --create-pr
```

Homebrew / release binaries: `.goreleaser.yaml` is ready; publishing needs the GitHub org and tap.

## Guard cost in CI: `trikor check`

`trikor check` reviews a pull request's Kubernetes manifests before they merge. It needs no cluster
and no network. It prices the change in requested CPU and memory at static rates from `.trikor.yaml`
and flags containers without requests or limits. Exit codes: `0` pass, `1` a rule failed, `2` the
check could not run.

```bash
# What changed since the merge base with main (uncommitted files included)
./bin/trikor check --base origin/main deploy/

# Helm/Kustomize: render both sides, then compare
helm template app ./chart -f values.yaml > head.yaml   # on the PR branch
./bin/trikor check --before base.yaml head.yaml -o json
```

```yaml
# GitHub Actions: annotations on the PR's files
- uses: actions/checkout@v4
  with: {fetch-depth: 0}
- run: trikor check --base origin/${{ github.base_ref }} deploy/ -o github
```

```yaml
# .trikor.yaml
check:
  maxMonthlyIncrease: 50        # USD/month for the whole change; over it fails
  pricing: {cpuCoreHour: 0.0316, memGiBHour: 0.0042}
  rules: {missingRequests: error, missingMemoryLimit: warn}
```

Outputs: `-o table|json|md|github`. GitLab CI and every rule are covered in
[docs/architecture.md](docs/architecture.md) §8.2. Costs are estimates of requested resources, not your bill.

## Check a merged PR: `trikor verify`

Every trikor PR body ends with a hidden baseline: the values before, the values it expected, and the
usage evidence. After the merge, `trikor verify` reads that body and the live cluster (read-only). It
tells you whether the change is deployed, the requested-resource change that is actually live, and
whether anything regressed: OOM kills, CPU throttling, or more restarts.

```bash
gh pr view 42 --json body -q .body > pr.md
./bin/trikor verify --baseline pr.md --context kind-gitsize --prometheus http://localhost:9090 --window 24h
# A regression? Prepare a validated rollback PR (dry run; add --create-pr to open it)
./bin/trikor verify --baseline pr.md --context kind-gitsize --prometheus http://localhost:9090 \
  --rollback --repo /path/to/gitops
```

Exit codes: `0` verified, `1` regressed, `2` could not run, `3` inconclusive (not deployed yet, drifted,
or not enough data). The cost of the live change is an estimate of requested resources at today's
prices. Real infrastructure savings stay "unavailable" without billing data. trikor never changes
the cluster: a rollback is a PR. Details: [docs/architecture.md](docs/architecture.md) §10.1.

## Use it from Claude Code or Cursor (MCP)

```bash
claude mcp add trikor -- ./bin/trikor mcp --context kind-gitsize --prometheus http://localhost:9090
```

Then ask: *"Find my five most over-provisioned deployments and open PRs for the high-confidence ones."*
PR creation through MCP is disabled unless you start the server with `--allow-pr --repo ...`.

Two more read-only tools return the same versioned JSON as the CLI:
- `check_manifests` runs `trikor check` on files inside `--check-dir` (default: the current directory). Nothing outside it is read, symlinks included.
- `verify_pr` runs `trikor verify` on a PR body against the server's cluster. It suggests rollback values and never applies them.

The agent reads the numbers; it never computes them.

## Supported setups

| Source | Status |
|---|---|
| Raw manifests | planned for v0.1 |
| Kustomize (bases and overlays) | planned for v0.1 |
| ArgoCD Applications | planned for v0.1 |
| Helm values (verified by test render) | planned for v0.1 |
| Flux Kustomization / HelmRelease (chart in Git, or inline `spec.values` per container) | planned for v0.1 |
| ArgoCD ApplicationSets, Helmfile, umbrella charts | later |

## Roadmap

- [ ] `scan`: waste report from Prometheus usage and node pricing
- [ ] `recommend`: deterministic rightsizing with safety rules
- [ ] `pr`: GitHub PRs for manifests, Kustomize, ArgoCD, and Helm
- [ ] MCP server for Claude Code and Cursor
- [ ] Idle and underused GPU report (NVIDIA DCGM)
- [ ] HTML waste-audit report
- [ ] `check`: CI cost guardrail for manifest changes (no cluster)
- [ ] `verify`: post-merge regression check from the PR's embedded baseline, with rollback PRs
- [ ] GitLab support
- [ ] In-cluster agent with scheduled PRs
- [ ] GPU rightsizing PRs (time-slicing/MIG, smaller GPU types, scale-to-zero)

## Configuration

Create a `.trikor.yaml` file. See [docs/architecture.md](docs/architecture.md) §13 for the full schema.

```yaml
prometheus:
  url: http://localhost:9090
window: 14d
namespaces:
  exclude: [kube-system, monitoring]
policy:
  cpuHeadroom: 0.15
  memHeadroom: 0.20
  maxReductionPerPR: 0.5
git:
  provider: github
  repo: github.com/acme/gitops
```

## Contributing

Issues and PRs are welcome. Please read [docs/architecture.md](docs/architecture.md) first.

- Every change needs tests. Recommender changes need a table-test case, and patcher changes need a golden file.
- Run `make test` and `make lint` before opening a PR.

## License

Apache 2.0

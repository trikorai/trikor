# trikor

**Kubernetes rightsizing that stays in Git.**
trikor finds over-provisioned workloads, calculates safe CPU and memory values from real usage,
and opens a Pull Request against the exact Helm values, Kustomize overlay, or manifest that owns
each workload. No runtime mutation. No ArgoCD drift. Every change is a reviewable diff.

![trikor demo: recommend with reasons and a node estimate, a colored PR diff, a QoS warning, and verify](docs/media/demo.gif)

<sub>46-second demo on a live kind cluster, trikor v0.3.1 · [MP4 version](docs/media/demo.mp4)</sub>

> **Status: pre-alpha, under active development.** Interfaces and flags will change.

---

## Why

Most cost tools either **show** you waste (dashboards that turn into a backlog nobody touches) or
**mutate** your cluster at runtime (webhooks that change requests behind Git's back, so ArgoCD shows
`OutOfSync` and nobody knows why a pod was OOMKilled at 3 AM).

trikor does neither. It behaves like a careful senior SRE: it reads metrics, works out the change,
finds the file that owns the workload, and opens a PR with the numbers and reasoning. You review and
merge, and your GitOps tool rolls it out as usual.

## How trikor compares

| | How a change reaches the cluster | Git stays the source of truth | Who reviews it |
|---|---|---|---|
| Cost dashboards | A person reads a report and edits files by hand, if anyone does | Yes, but the edits often never happen | Whoever picks up the backlog item |
| Live mutation agents | Requests are rewritten in the running cluster (webhook or controller) | No: the cluster drifts from Git | Nobody per change |
| trikor | A Pull Request against the file that owns the workload | Yes | Your normal PR review |

## What it produces

A PR titled `trikor: rightsize checkout (shop) — requested-resource cost change ~-$25/mo` whose diff
touches only `resources` (comments and formatting are kept):

```diff
           resources:
             requests:
-              cpu: 1000m   # set by the platform team
+              cpu: 500m   # set by the platform team
-              memory: 2Gi
+              memory: 1232Mi
             limits:
-              memory: 2Gi
+              memory: 1232Mi
```

The body shows the evidence and the arithmetic behind each value, for example:

```
- `api` cpu: p95 200m, +15% headroom → 230m (was 1000m)
- `api` cpu request: capped at -50% per PR → 500m (target 230m in a later PR)
```

A collapsed **How these numbers were computed** section gives each value's receipt: what was observed,
the formula, and every safety rule that changed the result:

```
- `checkout/api` CPU request: p95 200m × 1.15 → 230m; proposed 500m (capped at the per-PR reduction limit, maxReductionPerPR)
- `checkout/api` memory limit: equal-to-request → lowered to 1232Mi
```

`-o json-v1` carries the same receipt per container (`receipt`: `basis`, `observed`, `headroom`,
`target`, `proposed`, `guards`, and each limit's `rule` and `outcome`).

It separates the requested-resource change, its estimated cost (−$24.82/month), and real
infrastructure savings, which it reports as unavailable without billing data.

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
- **Explicit cluster choice.** Pass `--context`, or set `TRIKOR_CONTEXT` once per shell. The
  kubeconfig's current-context is never used, and the context must be in `kube.allowedContexts`.
- **Dry run by default.** Nothing is written anywhere unless you pass `--create-pr`.
- **Conservative rules:**
  - Memory is never set below its observed peak.
  - Workloads younger than the usage window are skipped: their history can't show a full cycle yet.
  - Containers without requests are left alone unless you opt in (`policy.missingRequests: propose`,
    see below). Containers with only a limit are never given a request.
  - No reductions for workloads that were OOMKilled or CPU-throttled.
  - Never fights an autoscaler: workloads under an active VPA (any mode but `Off`) are skipped,
    memory is never lowered when an HPA scales on memory, KEDA external triggers are not modeled,
    and if trikor can't check for VPA/KEDA it refuses instead of guessing.
  - CronJobs, Jobs and GPU workloads are report-only. Per-kind policy profiles
    (`stateless`, `stateful`, `cronjob`, `jvm`, `gpu`) live in `.trikor.yaml`.
  - Each change is capped at 50% per PR.
  - HPA-aware: changes that would only trigger scale-out are skipped.
- **The AI never decides numbers.** The optional LLM explainer only writes the PR description from
  values the algorithm computed, using your own API key.
- **No telemetry.** trikor only talks to your Kubernetes API, your Prometheus, your Git host (for
  PRs) and, if you enable them, your LLM provider (explainer) and the Helm chart repositories your
  ArgoCD Applications and Flux HelmReleases name (`helm.pullRemoteCharts`, off by default).

## Install

From a [GitHub Release](https://github.com/trikorai/trikor/releases): download the archive for your platform,
`trikor_<version>_<os>_<arch>.tar.gz` (`.zip` on Windows), check it against `checksums.txt`, and put
`trikor` on your `PATH`:

```bash
VERSION=0.4.0 OS=darwin ARCH=arm64   # or linux / amd64
curl -fsSLO https://github.com/trikorai/trikor/releases/download/v${VERSION}/trikor_${VERSION}_${OS}_${ARCH}.tar.gz
curl -fsSLO https://github.com/trikorai/trikor/releases/download/v${VERSION}/checksums.txt
shasum -a 256 --check --ignore-missing checksums.txt
tar -xzf trikor_${VERSION}_${OS}_${ARCH}.tar.gz trikor && sudo mv trikor /usr/local/bin/
```

With Go (1.27+):

```bash
go install github.com/trikorai/trikor/cmd/trikor@v0.4.0
```

As a container (linux/amd64 and linux/arm64; includes `git`, `helm` and `kubectl`):

```bash
docker run --rm ghcr.io/trikorai/trikor:0.4.0 version
```

In the cluster with Helm (see [Run it in the cluster](#run-it-in-the-cluster-prometheus-metrics-and-grafana)):

```bash
helm install trikor oci://ghcr.io/trikorai/charts/trikor --version 0.4.0 -n trikor --create-namespace
```

With Homebrew (macOS and Linux):

```bash
brew install trikorai/tap/trikor
```

From source: `make build` → `./bin/trikor`.

### Verify a release

Releases from v0.1.3 are signed keylessly with [cosign](https://github.com/sigstore/cosign): the
signature proves the artifact was built by this repo's release workflow for that tag.

```bash
ID='https://github.com/trikorai/trikor/.github/workflows/release.yml@refs/tags/v0.4.0'
ISSUER=https://token.actions.githubusercontent.com

# Archives: verify checksums.txt, then check your archive against it
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity "$ID" --certificate-oidc-issuer "$ISSUER"

# Image and chart
cosign verify ghcr.io/trikorai/trikor:0.4.0 --certificate-identity "$ID" --certificate-oidc-issuer "$ISSUER"
cosign verify ghcr.io/trikorai/charts/trikor:0.4.0 --certificate-identity "$ID" --certificate-oidc-issuer "$ISSUER"
```

## Quickstart

trikor only talks to kube contexts you list. The built-in allowlist holds just the development lab
context, so add yours to `.trikor.yaml` first:

```yaml
kube:
  allowedContexts: [my-cluster]
```

```bash
make build
./bin/trikor version

# Show waste per namespace and workload
./bin/trikor scan --context my-cluster --kubeconfig ~/.kube/config \
  --prometheus http://localhost:9090

# See recommendations, each value next to the reason for it
./bin/trikor recommend --context my-cluster --prometheus http://localhost:9090 -o explain
# One line per container
./bin/trikor recommend --context my-cluster --prometheus http://localhost:9090 -o table
# Machine-readable, versioned (assumptions, evidence, honest savings split)
./bin/trikor recommend --context my-cluster --prometheus http://localhost:9090 -o json-v1

# Shareable HTML audit (includes idle CPU/mem and idle GPU when DCGM is present)
./bin/trikor report --context my-cluster --prometheus http://localhost:9090 > report.html

# Preview diffs against your GitOps repo (dry run; never modifies your checkout)
./bin/trikor pr --context my-cluster --prometheus http://localhost:9090 --repo /path/to/gitops

# Open PRs (needs $GITHUB_TOKEN or GitLab + git.provider: gitlab)
./bin/trikor pr --context my-cluster --prometheus http://localhost:9090 \
  --repo github.com/acme/gitops --create-pr
```

### Roll out one app at a time

`pr` is a dry run until you add `--create-pr`. To keep the first real PRs small, narrow what trikor
touches. The filters work the same on `recommend` and `report`, so you can preview first:

```bash
# Only one namespace (repeatable), or only workloads with a label
trikor pr --context my-cluster -n shop --repo github.com/acme/gitops
trikor pr --context my-cluster -l team=payments --repo github.com/acme/gitops

# Only one workload: name, Kind/name or namespace/Kind/name (repeatable)
trikor recommend --context my-cluster --workload shop/Deployment/checkout       # preview
trikor pr        --context my-cluster --workload shop/Deployment/checkout --repo github.com/acme/gitops --create-pr
```

`--workload` is strict: a value that matches no workload (a typo) or several (ambiguous) stops
the run with an error instead of patching more, or less, than you named. PRs are grouped per file
by default (`git.batch: per-file`). If one file holds many apps, `--workload` still limits the PR to
the workloads you named. To scope a deployment for good, list its namespaces in
`namespaces.include` in `.trikor.yaml`.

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

### GitHub Action

The repo is also a GitHub Action. On every pull request it posts **one** comment with the cost
change and the findings, and updates that comment on each push. It also adds annotations on the
changed lines. It needs no cluster, no kubeconfig and no secrets.

```yaml
# .github/workflows/trikor.yml
name: trikor
on:
  pull_request:
    paths: ["deploy/**", "**/*.yaml", "**/*.yml"]
permissions:
  contents: read
  pull-requests: write   # for the comment
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v5
        with: {fetch-depth: 0}   # check compares with the merge base
      - uses: trikorai/trikor@v0.4.0
        with:
          paths: deploy/
          # fail-on: warn        # default: error (check.failOn in .trikor.yaml)
```

- **Plain YAML only.** `check` reads the manifests as they are in Git. For **Helm or Kustomize**,
  render both sides first, then pass them as `before` and `paths`:

  ```yaml
      - env: {BASE: "origin/${{ github.base_ref }}"}
        run: |
          git worktree add "$RUNNER_TEMP/base" "$BASE"
          helm template app "$RUNNER_TEMP/base/chart" -f "$RUNNER_TEMP/base/chart/values-prod.yaml" > base.yaml
          helm template app ./chart -f ./chart/values-prod.yaml > head.yaml
      - uses: trikorai/trikor@v0.4.0
        with: {before: base.yaml, paths: head.yaml}
  ```
- **Pull requests from forks** get a read-only token, so there is no comment. The annotations and the
  job summary still show the report. Don't switch to `pull_request_target` for this: it runs with a
  write token next to the fork's code.
- The action downloads the trikor release that matches its tag. It first verifies the keyless cosign
  signature of the release's `checksums.txt` (identity: trikor's release workflow at that exact
  tag), then checks the archive against it. It uses the runner's `cosign`, or downloads a pinned
  cosign whose SHA-256 is fixed in the action. `verify-signature: false` falls back to the checksum
  alone. Linux and macOS runners. Outputs: `exit-code` (0/1/2) and `report` (the Markdown file).

Without the action, it's one command: `trikor check --base origin/${{ github.base_ref }} deploy/ -o github`.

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
./bin/trikor verify --baseline pr.md --context my-cluster --prometheus http://localhost:9090 --window 24h
# A regression? Prepare a validated rollback PR (dry run; add --create-pr to open it)
./bin/trikor verify --baseline pr.md --context my-cluster --prometheus http://localhost:9090 \
  --rollback --repo /path/to/gitops --pr 42
```

Exit codes: `0` verified, `1` regressed, `2` could not run, `3` inconclusive (not deployed yet, drifted,
or not enough data). The cost of the live change is an estimate of requested resources at today's
prices. Real infrastructure savings stay "unavailable" without billing data. trikor never changes
the cluster: a rollback is a PR. Details: [docs/architecture.md](docs/architecture.md) §10.1.

The values to restore come from the PR description, which anyone with access to the PR can edit.
So the rollback is checked against Git: its diff must undo only what trikor's own commit changed,
or it is refused. With `--pr 42` that commit is read from the PR's head ref (GitHub `refs/pull/42/head`,
GitLab `refs/merge-requests/42/head`), which also works after a squash merge. Without `--pr`, trikor
looks for its commit on the base branch (merge or rebase merges). If none is found, the rollback
still runs but says, in its output and PR body, that its values were not checked against Git.

## Run it in the cluster: Prometheus metrics and Grafana

`trikor serve` runs the same read-only scan and recommendations every `--interval` and serves them
on `/metrics`, so Prometheus can scrape them and Grafana can chart them. It never writes to the
cluster and never opens PRs. The Helm chart runs it as a hardened Deployment (non-root, read-only
root filesystem, no capabilities) with the read-only ClusterRole, using the pod's service account
through the reserved context `in-cluster`.

```bash
# With kube-prometheus-stack in "monitoring": scrape trikor and add its Grafana dashboard
helm install trikor oci://ghcr.io/trikorai/charts/trikor --version 0.4.0 -n trikor --create-namespace \
  --set prometheus.url=http://kube-prometheus-stack-prometheus.monitoring.svc:9090 \
  --set serve.serviceMonitor.enabled=true \
  --set serve.serviceMonitor.labels.release=kube-prometheus-stack \
  --set grafanaDashboard.enabled=true \
  --set prometheusRule.enabled=true

# Or run it anywhere with a kubeconfig
trikor serve --context my-cluster --prometheus http://localhost:9090 --interval 1h --listen :8080
```

Endpoints: `/metrics` (Prometheus text format), `/healthz`, and `/readyz` (ready after the first
successful scan). A failed scan keeps serving the last good result and sets
`trikor_last_scan_success` to 0.

| Metric | Labels | What |
|---|---|---|
| `trikor_monthly_savings_dollars` | `cluster` | Estimated monthly saving over all recommendations |
| `trikor_workload_monthly_savings_dollars` | `namespace`, `kind`, `workload`, `confidence` | Estimated saving per workload |
| `trikor_container_idle_cost_monthly_dollars` | `namespace`, `kind`, `workload`, `container` | Cost of requested-but-unused CPU and memory |
| `trikor_container_requests` / `trikor_container_limits` | … `resource` (`cpu` in cores, `memory` in bytes) | Current values |
| `trikor_container_recommended_requests` / `trikor_container_recommended_limits` | … `resource` | Recommended values (absent for skipped workloads) |
| `trikor_container_usage` | … `resource`, `quantile` (`0.5`, `0.95`, `0.99`, `1` = max) | Observed usage over the window |
| `trikor_container_data_coverage_ratio` | … | Share of the window with usage samples |
| `trikor_workload_skipped` | … `reason` | Why a workload is not resized: `too_young`, `no_requests`, `low_coverage`, `below_min_saving`, `already_rightsized`, `vpa_active`, `hpa_no_saving`, `opted_out`, `autoscaler_unknown`, `no_usage_data`, `no_containers` |
| `trikor_workloads` | `state` (`recommended`, `skipped`) | Counts |
| `trikor_last_scan_success`, `trikor_last_scan_timestamp_seconds`, `trikor_last_scan_duration_seconds`, `trikor_scans_total` | `result` | Scanner health |
| `trikor_info` | `version`, `window` | Build and settings |
| `trikor_workload_allocation` | `namespace`, `kind`, `workload`, `allocation_group`, `label_<key>` | Cost-allocation labels per workload (with `costAllocation.labels`); join on it to group any metric by team |

Every number comes from the same recommender as `trikor recommend`, and label values never carry
free text, so cardinality stays at a few series per container. The dashboard
([charts/trikor/dashboards/trikor.json](charts/trikor/dashboards/trikor.json), also importable by hand)
shows potential savings and idle cost over time, idle cost by namespace, requested vs recommended vs
used per container, and why workloads are skipped. The optional PrometheusRule alerts when scans fail
or go stale, and, if you set `prometheusRule.savingsThreshold`, when savings pass a dollar amount.

`/metrics` has no authentication. To let only your Prometheus reach it, set
`serve.networkPolicy.enabled=true`; by default it allows the `monitoring` namespace
(`serve.networkPolicy.from` takes standard NetworkPolicy peers). It restricts ingress only, and needs
a CNI that enforces NetworkPolicy.

To open PRs on a schedule from the cluster, enable the CronJob (`prs.enabled=true`, `prs.repo=...`,
a Secret with `GITHUB_TOKEN`). It runs as a dry run until you set `prs.createPR=true`. Each run
stops after `prs.timeout` (default `30m`); on the CLI, `--timeout` does the same for any command
except `serve` and `mcp`. Ctrl-C or SIGTERM stops a run cleanly (exit code 130): temporary clones
and charts are removed, and nothing is pushed half-way.

## Use it from Claude Code or Cursor (MCP)

```bash
claude mcp add trikor -- ./bin/trikor mcp --context my-cluster --prometheus http://localhost:9090
```

Then ask: *"Find my five most over-provisioned deployments and open PRs for the high-confidence ones."*

| Tool | What it does | Writes? |
|---|---|---|
| `scan_cluster` | Inventory with idle cost per container and per namespace | No |
| `list_recommendations` | Deterministic recommendations, biggest saving first | No |
| `explain_workload` | Usage, current vs proposed values, and the reasons for one workload | No |
| `savings_summary` | Estimated savings and counts, overall and per namespace | No |
| `check_manifests` | `trikor check` on files inside `--check-dir` (default: the current directory; nothing outside it is read, symlinks included) → `trikor.check/v1` | No |
| `verify_pr` | `trikor verify` of a PR body against the server's cluster → `trikor.verification/v1`; suggests rollback values, never applies them | No |
| `create_rightsizing_pr` | Opens PRs for selected recommendations. A dry run unless the call passes `dry_run: false`, and then it must name 1 to `--max-prs` (default 3) workloads | Only with `--allow-pr --repo ...` |

The model can't choose the cluster (only the server's `--context`) or the repo. It reads the numbers;
it never computes them.

## Supported setups

| Source | Status |
|---|---|
| Raw manifests | Supported. Tested end to end on the lab cluster (dry run) and on a corpus of public GitOps repos |
| Kustomize (bases and overlays) | Supported. Golden-file tests and the public-repo corpus |
| Helm values (verified by a full before/after render) | Supported, including keys no values file sets yet (added to the highest-precedence file) |
| ArgoCD Applications | Supported. Tested against a live ArgoCD 3.6 (located via the Application, before any sync) and the corpus |
| ArgoCD remote charts (`spec.source.chart` from an `https://` or `oci://` repo) | Supported with `helm.pullRemoteCharts: true`: inline `helm.valuesObject` / `helm.values: \|` in the committed Application, or multi-source `$values` files from this repo. Exact chart versions only; public repositories only |
| Flux Kustomization / HelmRelease (chart in Git, or inline `spec.values`) | Supported. Kustomization and an OCI-chart HelmRelease tested against a live Flux 2.10. A remote chart (`OCIRepository`, `HelmRepository`) whose `spec.values` has no block keyed by the container's name (e.g. a top-level `resources`) needs `helm.pullRemoteCharts: true` |
| ArgoCD ApplicationSets, Helmfile, umbrella charts | Later |

## Roadmap

Shipped:

- [x] `scan`: waste report from Prometheus usage and node pricing
- [x] `recommend`: deterministic rightsizing with safety rules (`-o json-v1` for machines)
- [x] `pr`: PRs for manifests, Kustomize, ArgoCD, Helm and Flux (tested end to end, including real PRs on GitHub.com, e.g. [this one](https://github.com/trikorai/trikor-lab-gitops/pull/1))
- [x] GitLab merge requests (not yet tested against a real GitLab)
- [x] `report`: HTML / Markdown / JSON waste audit
- [x] Idle and underused GPU report (NVIDIA DCGM; report-only)
- [x] `check`: CI cost guardrail for manifest changes (no cluster)
- [x] `verify`: post-merge regression check from the PR's embedded baseline, with rollback PRs
- [x] MCP server for Claude Code and Cursor (tested in a real Claude Code session; Cursor not yet tried)

- [x] `serve` + Helm chart: `/metrics` for Prometheus, Grafana dashboard, alerts, optional scheduled PR CronJob
  (installed from GHCR on a kind cluster with kube-prometheus-stack: scraped by Prometheus, dashboard loaded by Grafana)
- [x] Container image for linux/amd64 and linux/arm64

Later:

- [ ] GPU rightsizing PRs (time-slicing/MIG, smaller GPU types, scale-to-zero)

## Configuration

Create a `.trikor.yaml` file. See [docs/architecture.md](docs/architecture.md) §13 for the full schema.

```yaml
kube:
  allowedContexts: [my-cluster]   # trikor refuses every other context
prometheus:
  url: http://localhost:9090
  queryConcurrency: 4     # queries in flight per container (8 containers at a time); lower it for a busy Prometheus
  selector: ""            # e.g. cluster="prod-1": added to every query, for a backend holding several clusters
  tenant: ""              # X-Scope-OrgID for a multi-tenant Mimir or Cortex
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
costAllocation:
  labels: [team]          # group costs by team (or any label keys, max 10)
helm:
  pullRemoteCharts: false # true: download ArgoCD/Flux remote charts to find and validate the key
consolidation:
  enabled: true           # estimate whether recommendations free whole nodes
  utilizationThreshold: 0.5 # Cluster Autoscaler's default; 1 for Karpenter consolidation
  skipNodesWithSystemPods: true   # Cluster Autoscaler's defaults; false for Karpenter
  skipNodesWithLocalStorage: true
```

### Prometheus, Mimir, Grafana Cloud (and Grafana Alloy)

trikor needs a Prometheus-compatible query API (`/api/v1/query`). A collector such as Grafana
Alloy doesn't answer queries; point trikor at where it sends metrics:

| Backend | `prometheus.url` | Also set |
|---|---|---|
| Prometheus | `http://prometheus:9090` | |
| Mimir | `http://<mimir-nginx or query-frontend>/prometheus` | `tenant` if multi-tenant |
| Grafana Cloud | `https://prometheus-prod-XX.grafana.net/api/prom` | `TRIKOR_PROMETHEUS_USERNAME` (instance ID), `TRIKOR_PROMETHEUS_PASSWORD` (a token with metrics:read) |
| VictoriaMetrics | `http://vmselect:8481/select/<account>/prometheus` (cluster) or `http://vm:8428` | |
| Thanos | the thanos-query service | |

- **Credentials come from the environment only:** `TRIKOR_PROMETHEUS_TOKEN` (bearer), or
  `TRIKOR_PROMETHEUS_USERNAME` and `TRIKOR_PROMETHEUS_PASSWORD` (basic). A URL with credentials in
  it is refused, and so are credentials over plain `http` to anything but localhost (a
  port-forward). In the chart: `prometheus.existingSecret`.
- **Several clusters in one backend:** set `prometheus.selector` (e.g. `cluster="prod-1"`). It is
  added to every series selector of every query; only label matchers are accepted.
- **Dropped metrics are checked, not trusted.** Collectors often drop metrics by allowlist, and a
  missing metric would read as zero. trikor first checks which metric families exist:
  - no `container_cpu_usage_seconds_total` or `container_memory_working_set_bytes`: it stops;
  - no CPU throttling metrics (`container_cpu_cfs_throttled_periods_total`,
    `container_cpu_cfs_periods_total`): CPU requests are not reduced;
  - no OOM-kill metrics (`kube_pod_container_status_restarts_total`,
    `kube_pod_container_status_last_terminated_reason`): memory requests and limits are not
    reduced;
  - no `kube_pod_owner`: pods are matched by name alone.

  Each gap is said in every output (`assumptions.metric_gaps` in json-v1, a warning line, the PR
  body), and `verify` never calls a change verified without the metrics that would show its
  regression.

### Choosing the usage window

trikor never sets memory below the peak it has **seen**, so the window decides which peaks count.
A peak outside the window doesn't exist for trikor, for example a month-end batch job when the
window is 14 days. That job could be sized for its quieter weeks and get OOM-killed at month end.

- Make `window` cover the workload's full cycle: the default `14d` covers two weekly cycles; use
  `window: 35d` (or more) when anything runs monthly. `--window` overrides it for one run.
- Prometheus must keep at least that much data. Its retention is often only 10–15 days by default
  (`--storage.tsdb.retention.time`, or `prometheus.prometheusSpec.retention` in kube-prometheus-stack).
  With less data than the window, coverage drops below 80% and every workload is skipped as "not
  enough data", which is safe, but nothing gets recommended.
- Workloads younger than the window are skipped, each PR changes a value by at most 50%, and
  after an OOM kill memory is never reduced. These limit the damage of a peak trikor hasn't seen;
  they don't replace a window that covers it.

### Will it actually free a node?

Lower requests free capacity, but the bill only changes when a node goes away. `recommend` and
`pr` therefore estimate, with a read-only snapshot of every node and scheduled pod, whether the
recommendations let whole nodes be emptied:

```
nodes: 1 could be freed (estimate; pool ng-1: ip-10-0-3-17, ~$70.08/month list price; the autoscaler decides)
```

- trikor models the autoscaler's scale-down check. A node counts when its requested CPU and memory are
  under `utilizationThreshold` of allocatable and all its pods fit on the other nodes of its pool. It
  respects allocatable CPU, memory and pod count, `nodeSelector`, taints, cordoned nodes, and zones
  for pods with volumes. DaemonSet pods don't move; bare and static pods keep their node. Pod
  requests are counted the way the scheduler counts them: init containers and native sidecars,
  pod-level `resources`, pod overhead, and in-place resizes in progress.
- **Only the difference is credited.** trikor counts the freeable nodes with today's requests and
  again with the proposed ones, and reports `after − before`. A node that is already freeable today
  is kept by something trikor can't see, so it's never claimed.
- **It fails closed.** A node is not counted when a pod on it needs something trikor doesn't
  simulate on the destination node, and the assumptions name it:
  - required affinity, anti-affinity or `DoNotSchedule` topology spread;
  - any resource other than CPU and memory: GPUs (`nvidia.com/gpu`), other extended resources,
    `ephemeral-storage`, `hugepages-*`, or a DRA resource claim;
  - a host port;
  - a PersistentVolume pinned to the node (a `local` or `hostPath` volume, or node affinity on
    anything but a zone or region), or a claim that isn't bound. Zonal volumes still move within
    their zone. Without permission to read PersistentVolumes, every pod with a volume keeps its
    node.

  DaemonSet pods never move, so they never block a node (a GPU device plugin doesn't), and
  `safe-to-evict: "true"` doesn't override these: an evictable pod still needs a place to go.
- **It follows the autoscaler's eviction rules.** A node is not counted when:
  - a PodDisruptionBudget allows fewer disruptions than the pods it covers there (nodes are drained
    one after another, so disruptions one node uses are not available to the next);
  - it runs a pod annotated `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` or
    `karpenter.sh/do-not-disrupt: "true"`;
  - the node itself has scale-down disabled.

  Like Cluster Autoscaler's defaults, `kube-system` pods without a PDB and pods with `emptyDir` or
  `hostPath` volumes keep their node too. Turn these off with `skipNodesWithSystemPods: false` or
  `skipNodesWithLocalStorage: false` if your autoscaler runs with those flags off. Karpenter doesn't
  block on them. `safe-to-evict: "true"` and `safe-to-evict-local-volumes` are honored. Without
  permission to list PDBs, the estimate says so in its assumptions.
- Each PR body has a **Nodes** section: what this PR frees alone, and what all current
  recommendations free together. One PR often frees no node by itself.
- `-o json-v1` puts it in `savings.reclaimable_infrastructure`, per pool, with the assumptions.
  Without permission to list every node and pod, the estimate says `unavailable` and why; the
  command still runs. Node prices are list prices from the embedded tables; unknown instance types
  are `unpriced`. Each table holds one region (AWS us-east-1, GCP us-central1, Azure eastus): the
  output says which region's prices it used, and when the nodes are elsewhere or have no region
  label (`assumptions.pricing.price_regions`, the PR body, `scan`).

### Remote charts (ArgoCD and Flux)

An Application that installs a chart from a Helm or OCI repository (`spec.source.chart`) keeps its
values either inline in the Application manifest or in this repo's files through a multi-source
`$values` ref. To find which values key sets a container's resources, and to check the change with
a full render, trikor needs the chart itself. It downloads it only when you allow it:

```yaml
helm:
  pullRemoteCharts: true
```

- trikor runs `helm pull` for the exact `targetRevision` (ranges, `*` and `latest` are refused) from
  an `https://` or `oci://` repository, into a temp directory removed when the command ends.
- It sends no credentials, so private chart repositories fail with a clear message.
- The PR edits the committed Application (inline values) or your values file (`$values`). It
  never touches the chart. The PR body names the chart and version it rendered.
- Refused rather than guessed: an Application that isn't committed in this repo (created in the UI
  or by an ApplicationSet), one committed twice, `helm.parameters` that override the resources key,
  `values` and `valuesObject` both set, and value files that live inside the remote chart.
- **Flux:** a HelmRelease whose chart comes from an `OCIRepository` (`spec.chartRef`) or a
  `HelmRepository` uses the same switch. Many single-app charts read one top-level `resources:`;
  without the chart, trikor can't tell which container that controls, so it renders the chart to
  find out. The version is the pinned tag or version, else the one Flux reports as deployed (the
  `deployed` entry of `status.history`, never a failed attempt). The PR edits the HelmRelease's
  `spec.values`. Refused: `spec.valuesFrom` (values trikor doesn't read), `spec.postRenderers` (they
  can change the rendered resources), `${...}` substitution in `spec.values`, OCI refs pinned by
  digest (a tag pull can't prove the digest), and values files inside the chart.

### Containers without requests (opt-in)

A container with no CPU or memory request is scheduled anywhere and is the first to be evicted
(QoS `BestEffort`). trikor leaves such containers alone by default, and the skip reason says how to
opt in. With `policy.missingRequests: propose` (per profile too), or `--missing-requests propose` on
`recommend`, `report` and `pr`, it proposes requests from usage: CPU p95 plus headroom, and memory at
least the observed peak plus headroom (the OOM rule if the container was OOMKilled).

- Only requests are added, never limits (a new CPU limit could throttle the container).
- A container with only a limit is not touched: Kubernetes already uses the limit as its request.
- Adding requests to a pod that had none changes its QoS class from `BestEffort` to `Burstable`. The
  PR body opens with a **⚠ QoS change** section. Pods may stay Pending on full nodes, and they are no
  longer first to be evicted. Confidence is at most medium.
- If a LimitRange already injects default requests, trikor reads what the running pod was admitted
  with, so the cost change and QoS class are computed from what the pod reserves today. This pod
  lookup only happens when proposing is on.

### Cost per team

With `costAllocation.labels`, every recommendation carries those labels, taken from the workload,
else from its namespace (`namespaceFallback`, on by default). Workloads without a value are grouped
as `(unallocated)`, so group totals always add up to the cluster total. Grouping never changes a
number; it only sums the recommender's results differently.

```bash
trikor report --context my-cluster --group-by team -o md   # "By team" table (default: first key)
trikor scan   --context my-cluster --group-by team         # idle cost per team
```

The MCP tool `savings_summary` accepts `group_by` (only the configured keys), `-o json-v1` adds an
`allocation` object per workload, and `trikor serve` exports `trikor_workload_allocation` with the
keys as Prometheus labels (`app.kubernetes.io/part-of` → `label_app_kubernetes_io_part_of`) plus
`allocation_group` (the first key's value), which the Grafana dashboard's "By team" row joins on.

## Contributing

Issues and PRs are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md). Report security issues privately,
as described in [SECURITY.md](SECURITY.md).

## License

Apache 2.0

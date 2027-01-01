# Changelog

## Unreleased

- **Node estimate fails closed on what it does not simulate:** it checked only CPU, memory and pod
  count on the destination node, so a pod requesting a GPU could be "moved" to a node without one,
  and its node counted as freeable. A node is now never counted when a pod on it needs any other
  resource (`nvidia.com/gpu` and other extended resources, `ephemeral-storage`, `hugepages-*`, a
  DRA resource claim), a host port, or a PersistentVolume pinned to the node (`local`, `hostPath`,
  or node affinity on anything but a zone or region; an unbound claim too). The assumptions name
  what kept each node. DaemonSet pods still never block, and `safe-to-evict: "true"` does not
  override these. On a kwok fixture with a plain, a GPU, a host-port and a local-volume node
  (`make e2e-nodes`), v0.4.0 counted 4 of 5 nodes freeable today; this counts 2.
- RBAC: the chart and `deploy/rbac` grant read-only `persistentvolumes` and
  `persistentvolumeclaims`. Without them, every pod with a volume keeps its node (said in the
  assumptions).
- **Missing metrics are checked, not read as zero:** a collector (Grafana Alloy, an agent with an
  allowlist) may drop metric families, and a missing one read as zero: without the CPU
  throttling metrics, the "never reduce a throttled container" rule could not fire. trikor now
  checks which families exist before it trusts usage (`prom.Source.MissingMetrics`, one query
  each). No CPU or memory usage: the run stops. No throttling metrics: CPU requests are not
  reduced (new receipt guard `throttle_unknown_no_reduction`; the CPU limit is left as it is).
  No OOM-kill metrics: memory requests and limits are not reduced (`oom_unknown_no_reduction`).
  No `kube_pod_owner`: pods are matched by name alone. Each gap is said in json-v1
  (`assumptions.metric_gaps`, new, always a list), a warning line in table/explain/md and `scan`,
  and the PR body; `verify` reports insufficient data rather than verified when the metrics that
  would show a regression are missing. `make e2e-faults` F9 drops the throttling metrics through
  a proxy: every lab workload's CPU cut disappears (the control run, with every metric, cuts 12).
- **One cluster out of a shared backend:** `prometheus.selector` (e.g. `cluster="prod-1"`) is added
  to every series selector of every query, for Mimir, Thanos or Grafana Cloud holding several
  clusters. Only label matchers are accepted (no PromQL). Without it, same-named workloads in other
  clusters were read too.
- **Authentication:** `TRIKOR_PROMETHEUS_TOKEN` (bearer) or `TRIKOR_PROMETHEUS_USERNAME` and
  `TRIKOR_PROMETHEUS_PASSWORD` (basic; Grafana Cloud), from the environment only, and
  `prometheus.tenant` (X-Scope-OrgID, multi-tenant Mimir). Refused: credentials in the URL, a
  token and basic auth together, and credentials over plain http to anything but localhost. A
  401/403 says which variables to set. Chart: `prometheus.selector`, `prometheus.tenant`,
  `prometheus.existingSecret`. F10 checks the header, token and selector on every request.
- **Price region disclosed:** each embedded price table holds one region (AWS us-east-1, GCP
  us-central1, Azure eastus). Output now says which region's list prices priced the nodes, and
  when that is a fallback (nodes elsewhere) or the nodes have no region label:
  `assumptions.pricing.price_regions` in json-v1 (new, always a list), a line in the PR body's
  assumptions, and a note under `scan`. `trikor check` names the table's region in its pricing
  source.

## v0.4.0 (2026-12-31)

Decision receipts, rollbacks checked against Git, a node estimate that follows the autoscaler's
eviction rules, and large-cluster speed: a scan of 200 nodes and 1,000 workloads runs in about
16 s (it took 119 s). Tested against plain manifests, ArgoCD, ArgoCD with a remote Helm chart and
Flux with an OCI chart, under injected faults (Prometheus and API down, minimal RBAC, Ctrl-C),
and with fuzzing.

- **Prometheus queries batched per namespace:** 13 queries per namespace plus one coverage query
  per container, instead of 13 per container (about 13,000 down to about 1,650 for 1,000
  workloads in 50 namespaces). Same numbers: compared on every lab container and on full
  `recommend` output. A namespace whose batch is too large for Prometheus (its sample limit, its
  query timeout, a response over 32 MiB) falls back to the per-container queries; any other error
  (Prometheus down, 5xx, auth) fails at once instead of being retried per container. A workload
  whose pod names also match another owner's pods (a Job `api-db` next to a Deployment `api`) is
  read with the per-container queries, which drop those pods step by step.
- **GPU report: per container, and 4 fewer queries per container:** DCGM reports per pod, so a
  sidecar next to a GPU container was reported as a GPU container too. GPU info now needs the
  container's own GPU request (kube-state-metrics), and the four DCGM queries run only then. Before,
  every container ran all five GPU queries.
- **Faster on large clusters and repos** (same results):
  - each clone is read once, not once per workload: 200 workloads in a 400-file repo locate in
    11 ms instead of 1.95 s;
  - the node estimate indexes recommendations by workload: 5,000 pods in 15 ms instead of 55 ms;
  - the symlink check runs once per run;
  - every Kubernetes list is paged (500 per page), and nodes are listed once per run instead of
    three times;
  - a container's Prometheus queries run concurrently, up to `prometheus.queryConcurrency`
    (default 4; at most 8 × that reach Prometheus at once);
  - a rollback check fetches history once per clone.
- git runs in the C locale, and a refused push lease is read from `git push --porcelain`, so a
  branch that moved is skipped correctly under a translated git too (before, it failed the run).
- **Decision receipts:** every container's recommendation now records how each value was reached:
  the observed input (`p95`, `max(p99, peak)`, `oom: peak × 1.3`), headroom, the formula's target,
  the proposal, and each safety rule that changed it (`max_reduction_per_pr`, `oom_never_reduced`,
  …), plus each limit's rule and outcome. In `-o json-v1` as `containers[].receipt` (additive), and in
  the PR body as a collapsed "How these numbers were computed" section.
- **Rollbacks are checked against Git:** `verify --rollback` restores values from the PR
  description's baseline, which anyone with access to the PR can edit. The rollback's diff must
  now undo only what trikor's original commit changed in each file, or it is refused. The commit is
  read from the PR's head ref with the new `--pr N` (works after squash merges), or found on the base
  branch. When none is found, the output and the PR body say the values were not checked against Git.
- **Chart: optional NetworkPolicy for `/metrics`** (`serve.networkPolicy.enabled`, off by default):
  ingress to the serve pods only on the metrics port, only from `serve.networkPolicy.from`
  (default: the `monitoring` namespace). An empty `from` is refused, since it would allow everyone.
- **The GitHub Action verifies the release signature:** before trusting `checksums.txt`, it checks
  the release's keyless cosign bundle against trikor's release workflow for that exact tag, so a
  tampered release (archive and checksums swapped together) is refused. It uses the runner's
  `cosign`, or downloads cosign v3.1.7 and checks it against a SHA-256 fixed in the action. New
  input `verify-signature` (default `true`).
- **The Action's PR comment can't mention people or inject HTML:** workload names, file paths and
  messages come from the PR's own files. Names and paths are now code spans (the fence grows past
  any backtick inside), and prose gets a zero-width space after `@`, with `<`/`>` as entities and
  `|` escaped. Checked with GitHub's own Markdown renderer: no mention links, no HTML.
- **A PR contains only the files trikor patched:** the commit (and the dry-run diff) used to stage
  everything in the clone (`git add -A --force`), so leftovers from a render or a chart build could
  ride along. Now only the files the patchers wrote are staged, and a commit that would include any
  other file is refused.
- **`--timeout` and clean interrupts:** a global `--timeout` (e.g. `20m`; not for `serve`/`mcp`)
  stops a whole run and says so. Ctrl-C or SIGTERM now cancels git, helm and Prometheus calls and
  exits with code 130 after removing temporary clones and charts; a second Ctrl-C exits at once.
  The chart's PR CronJob passes `prs.timeout` (default `30m`).
- **Node estimate follows the autoscaler's eviction rules:** a node is no longer counted as freeable
  when a PodDisruptionBudget allows too few disruptions, a pod is annotated `safe-to-evict: "false"`
  or `karpenter.sh/do-not-disrupt`, or the node has scale-down disabled. Like Cluster Autoscaler's
  defaults, `kube-system` pods without a PDB and pods with local storage keep their node
  (`consolidation.skipNodesWithSystemPods` / `skipNodesWithLocalStorage`, default true). Each
  blocker is named in the assumptions. RBAC: the chart and `deploy/rbac` now grant read-only
  `poddisruptionbudgets` (`policy`); without it the estimate says PDBs were not checked. A PDB's
  disruptions are spent as nodes are removed (drained one after another), and DaemonSet pods,
  which are never evicted, don't count against it.
- **Node estimate counts pod requests like the scheduler:** a regular init container now runs
  alongside the native sidecars declared before it (before, it was compared with the app
  containers alone), pod-level `spec.resources.requests` replace the containers' sum, and during an
  in-place resize the larger of spec and running requests counts (what runs, when the resize is
  infeasible). Before, some pods were undercounted, which could overstate freeable nodes.
- **Usage counts only the workload's own pods:** pods are still found by the controller's naming
  scheme, but pods of another owner that match it are now excluded via kube-state-metrics'
  `kube_pod_owner`. Before, a Job `api-db` (or a DaemonSet `api-exporter`) could add its usage to
  Deployment `api`. Without kube-state-metrics, matching is by name alone, as before. On the lab, the
  12 Online Boutique workloads give identical values with and without the change.

## v0.3.3 (2026-12-29)

A correctness and safety release (no new features), from an independent audit of v0.3.2.

- **Reviewer commits are kept:** trikor rebuilds its `trikor/...` branch on every run and
  force-pushes it. If someone else changed that branch (a fix-up commit, an amend, a rebase), the
  run skips that PR (not a failure) and says who, instead of silently discarding their work. The
  push is a `--force-with-lease` on the tip trikor read, so a commit pushed while trikor runs is
  kept too.
- **CPU limit safety:** with `cpuLimits: keep-ratio` (the default), a CPU limit is raised with the
  request but never lowered: lowering it saves nothing (cost counts requests), and 5-minute usage
  cannot show that bursts fit under it. Before, a 2000m limit on a container peaking at 1800m was cut
  to 1000m. `match-request` sets limit = request only when the request covers the busiest 5 minutes
  × 1.25. Requested-resource savings are unchanged.
- **Memory peak accuracy:** the memory maximum (which sets the request: peak × headroom) reads every
  raw sample over the window. Before, it took an instant value every 5 minutes, so a spike between
  two steps was missed and the request could land below the real peak (an OOM kill after merge).
  Memory recommendations can come out higher where workloads spike. Percentiles are unchanged.
- **MCP contract change (safety):** `create_rightsizing_pr` is a dry run unless the call passes
  `dry_run: false`, and a real call must name its workloads (1 to `--max-prs`, default 3). Before,
  an agent that omitted both opened real PRs for every matching workload. Clients that relied on
  the old default must now pass `dry_run: false` and `workloads`.
- RBAC: the chart and `deploy/rbac` now grant `ocirepositories` and `helmrepositories`
  (`source.toolkit.fluxcd.io`, read-only). Without them, Flux remote charts (v0.3) never resolved
  in-cluster; a missing permission is now reported as such, not as "not found".
- README: how to choose the usage window (trikor only sees peaks inside it; Prometheus retention
  must cover it).

## v0.3.2 (2026-12-27)

- **Security (review follow-ups):** `helm pull` runs with an allowlisted environment (`PATH`,
  temp dirs, proxy and CA variables; helm homes and HOME in trikor's cache), so tokens, kubeconfig,
  cloud credentials and helm plugins never reach it; chart repository URLs with a query or fragment
  are refused. Repository walks skip symlinks, ArgoCD/Flux source paths must stay inside the repo,
  and helm/kustomize never render a tree with a symlink out of it. Flux remote charts use the
  deployed version from `status.history`, and refuse `postRenderers` and digest-pinned OCI refs.
- `trikor check` accepts absolute paths inside `--repo` (reported repo-relative, as before) and
  refuses ones outside it with a clear message; before, `/var/x` was read as `<repo>/var/x`.
- KEDA `minReplicaCount`/`maxReplicaCount` outside the int32 range are clamped instead of wrapping,
  and `check.daemonSetNodes` is bounded to the int32 range.
- CI scans the built image with Trivy (pinned action and Trivy version) and fails on any fixable
  HIGH/CRITICAL finding not documented in `.trivyignore`.
- SECURITY.md documents the HIGH findings in the bundled upstream helm and kubectl binaries (no
  fixed upstream release yet) and how far each is reachable; `.trivyignore` lists them with an expiry.
- Image: `apk upgrade` at build time takes the fixed Alpine package revisions (busybox, OpenSSL):
  13 HIGH CVEs in the base packages go to 0 (Trivy).
- **Security:** a repository file that is a symlink pointing outside the checkout could make
  `trikor pr` (even a dry run) overwrite that outside file. Repository reads and writes now go
  through `os.Root` (`internal/repofs`): paths that escape the checkout, by `..`, absolute path or
  symlink, are refused; the search skips symlinked files; every path a location names is checked
  before any patcher runs. Symlinks that stay inside the repository keep working.
- **Security:** `helm pull` (only with `helm.pullRemoteCharts`) now runs with an empty registry
  config, repository list and Docker config inside trikor's temp cache. Before, helm read the user's
  own registry logins, Docker credential store and saved repository passwords, so the documented
  "without credentials" did not hold for a logged-in user.
- **Flux remote charts:** with `helm.pullRemoteCharts: true` (still off by default), a HelmRelease
  whose chart comes from an `OCIRepository` or `HelmRepository` is located by rendering the chart,
  so a top-level `spec.values.resources` (common in single-app charts) is supported. The same full
  render validation as ArgoCD confirms every PR. Tested against a live Flux 2.10 with the podinfo OCI
  chart.
- HPA model, validated against the real controller: when a container has no CPU request the HPA
  cannot compute CPU utilization and does not scale on CPU; trikor no longer models a CPU-driven
  replica change then, and says when proposed requests (`missingRequests: propose`) switch the
  HPA on. An HPA with a `ContainerResource` utilization target (one container's CPU or memory) is
  not modeled per container: the workload is skipped instead of guessed (fails closed).
- The autoscaler skip reason reads "autoscaler not checked or not modeled: …" (it was "cannot tell
  whether an autoscaler manages this workload", which was wrong for a known but unmodeled HPA).
- A local `--repo` checkout passes its `origin` URL to ArgoCD/Flux, so they can say which file is
  deployed when the same workload appears in several files (before, only `--repo-url` or a URL
  `--repo` did). `--repo-url` still wins.
- The search's refusals say how to resolve them ("with --repo-url … ArgoCD/Flux can say which
  file is deployed") instead of ending in "unsupported yaml shape".

## v0.3.1 (2026-12-27)

- `pr` colors its diff on a terminal (green additions, red removals, like `git diff --color`).
  Pipes, files and CI logs stay plain; `NO_COLOR` and `TERM=dumb` turn it off.
- `TRIKOR_CONTEXT` sets `--context` once per shell. It is still checked against
  `kube.allowedContexts`, and the kubeconfig's current-context is still never used.
- `verify`'s table fits a terminal: shorter summary lines, long findings and notes wrapped at 100
  columns (JSON and Markdown keep every field). Exit codes 1 (regressed) and 3 (inconclusive) no
  longer add an `error:` line: the report already states the result.
- The nodes line says when nodes were already freeable before the changes (never credited).

## v0.3.0 (2026-12-27)

- **Will it actually free a node?** `recommend`, `pr` and `-o json-v1` estimate whether the
  recommendations let whole nodes go: a deterministic replay of the autoscaler's scale-down check on
  a read-only snapshot of nodes and pods, run with today's requests and with the proposed ones. Only
  `after − before` is credited, so nodes that are already freeable are never claimed. Pods with
  required affinity or `DoNotSchedule` spread keep their node (not modeled, so it fails closed). PR
  bodies get a Nodes section (this PR alone vs all recommendations); `-o json-v1` fills
  `savings.reclaimable_infrastructure` additively. New config: `consolidation.enabled` (default
  true) and `consolidation.utilizationThreshold` (default 0.5, Cluster Autoscaler's).
- **GitHub Action** (`uses: trikorai/trikor@v0.3.0`): runs `trikor check` on pull requests and
  keeps one PR comment up to date with the cost change and findings, plus line annotations. No cluster
  access. Forks (read-only token) get annotations and the job summary instead of a comment.
- `verify` reads usage only for the PR's workloads (it used to read every workload in their
  namespaces, which was slower and could fail on unrelated workloads).
- `verify` on a baseline younger than 5 minutes says when to try again and exits 3
  (inconclusive), instead of failing with "window … shorter than the 5m0s step" (exit 2).
- ArgoCD values files outside the chart directory but inside the repo work again
  (`../../envs/prod/values.yaml`); paths that leave the repo are refused as unsupported.
- Hardening: cluster-supplied values-file paths that resolve outside the repo are refused
  (absolute paths, `..`, `$values/..`); missing CPU-throttling or coverage data (NaN) fails closed
  with a readable reason instead of a literal `NaN%`; a JVM container whose memory limit alone
  changes gets the heap-flag warning.

## v0.2.2 (2026-12-27)

- Output reads cleanly in a terminal: a shorter `-o explain` summary line, the PR body's QoS
  section wrapped at a terminal-friendly width (GitHub renders it unchanged), and a shorter
  `verify` not-deployed reason.

## v0.2.1 (2026-12-27)

- `recommend -o explain`: a plain-text terminal view where each value sits next to the
  recommender's own reason for it (usage percentile, headroom, per-PR cap), plus the QoS class
  change and the confidence reasons. `-o md` stays the format for PR descriptions.
- Every changed limit now has a reason: the CPU limit keeping its limit/request ratio (or matching
  the request with `cpuLimits: match-request`), and the memory limit matching the request.

## v0.2.0 (2026-12-26)

New, all opt-in or safe by default:

- `--workload` on `pr`, `recommend` and `report`: one workload at a time (name, Kind/name or
  namespace/Kind/name). Strict: a typo or an ambiguous name stops the run.
- Cost per team: `costAllocation.labels` (workload label, else namespace label). `report` and
  `scan --group-by`, MCP `savings_summary` `group_by`, `json-v1` `allocation`, and the
  `trikor_workload_allocation` metric with a Grafana "By team" row.
- Age guard: workloads created less than one usage window ago are skipped (`too_young`).
- Helm: a `resources` key that no values file sets yet is added to the highest-precedence values
  file (`{}` and null count as unset). Helm changes are validated by a full before/after
  `helm template` render in the release namespace, skipping test hooks.
- ArgoCD remote charts (`spec.source.chart`), with `helm.pullRemoteCharts: true` (off by default:
  no outbound calls unless enabled). Supports inline `helm.valuesObject` / `helm.values: |` in the
  committed Application and multi-source `$values` files. Exact versions, https/oci, no credentials.
- Containers without requests: `policy.missingRequests: propose` / `--missing-requests propose`
  suggests requests only (never limits), leaves limit-only containers alone, and warns about the
  QoS change (`BestEffort → Burstable`) at the top of the PR body. The default (`leave`) skip now
  says how to opt in.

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

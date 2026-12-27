# Tasks

The living checklist. Agents should update it when they finish a task. § numbers refer to `docs/architecture.md`.

**Agents: skip every item marked `(HUMAN ONLY)`.** These are done by the user, not by AI agents.

## Week 1: foundation (§3, §4, §13, §15)

- [x] Go module, `cmd/trikor/main.go` with ldflags version injection
- [x] `internal/domain`: types from §4 + `WorkloadRef.String()`
- [x] `internal/config`: defaults, strict YAML decode (unknown keys fail), validation (all errors at once), `Nd` durations
- [x] `internal/cli`: root, `version`, `config validate`
- [x] Makefile, `.golangci.yaml` (v2), GitHub Actions CI, `.gitignore`
- [x] `git init` (branch `main`); all files staged
- [x] (HUMAN ONLY) Set git identity, first commit, GitHub repo, module path. Done 2026-12-25: module `github.com/trikorai/trikor`, history as `Trikor <trikorhq@gmail.com>`, pushed to the private repo `github.com/trikorai/trikor`.
- [x] Rename gitsize → **Trikor** (2026-12-25, own commit): module `github.com/trikorai/trikor`, binary/CLI and MCP server `trikor`, config `.trikor.yaml`, skip annotation `trikor.io/skip` (`trikor.io` is the planned domain; `trikor.ai` was dropped on 2026-12-25), PR marker `<!-- trikor:id=… -->` and branch prefix `trikor/`, chart `charts/trikor` + secret `trikor-secrets`, GoReleaser `project_name`/binary, Homebrew `owner: trikorai`, image `ghcr.io/trikorai/trikor`, `TRIKOR_LAB_*` / `TRIKOR_KUBECONFIG` env vars, docs. **Kept on purpose:** the lab's real infrastructure names (kind cluster `gitsize`, context `kind-gitsize`, `~/.kube/gitsize-kind.yaml`, `~/gitsize-lab-gitops`, images `gitsize-lab/*`) and therefore the default `kube.allowedContexts: [kind-gitsize]`; renaming them means recreating the lab.
- [x] Add `LICENSE` (Apache-2.0)
- [x] Lab: kind cluster `gitsize` (kubeconfig `~/.kube/gitsize-kind.yaml`, context `kind-gitsize`). On this Mac it runs on Docker Desktop (4 CPU / 8 GB), not Colima; recreated 2026-12-14.
- [x] (HUMAN ONLY) Lab: install kube-prometheus-stack + Online Boutique into kind, then run live tests. Done 2026-12-14 (user ran installs; agent fixed Boutique for arm64, see Decisions).

## Week 2: scan (§6, §7)

- [x] `internal/collector/kube`: Deployments, StatefulSets, DaemonSets + HPA (`autoscaling/v2`) → `[]domain.Workload`; JVM detection from the pod template
  - Fake-clientset tests; include/exclude/label filters; HPA mapped via `scaleTargetRef`.
  - **Safety:** `CheckContext` refuses an empty context and anything not in the allowlist (default `kind-gitsize`).
- [x] `trikor scan --context kind-gitsize --kubeconfig ~/.kube/gitsize-kind.yaml [-n ns] [-l sel]`: workload table (no usage/cost yet). An explicit `-n` overrides the config excludes. Verified against the real kind cluster.
- [x] `internal/collector/prom`: stdlib HTTP client + `Source.Usage` (11 PromQL queries, max of per-pod percentiles, coverage, OOM, throttle). Fixture and `httptest` tests.
  - [x] Checked against real Prometheus 3.17 (lab): every query in `prom.Queries` + `GPUQueries` runs and returns one aggregated value per container. Re-run with `go test -tags lab -run TestLiveQueries -v ./internal/collector/prom/` (needs the port-forward; see the file header).
  - [x] `oom_kills` counts **every** restart of a container that OOMed at least once (KSM keeps only the last termination reason), so it can overstate. The recommender only uses `> 0` (safe). Reworded (2026-12-14): reason line "N restart(s) in window, at least one OOMKilled", PR column "OOM restarts". Restarts are also fractional (`increase()` extrapolates; rounded).
  - [x] Bounded parallelism across containers in `scan` via `cli/pool.go` (`forEachLimit`, 8 workers).
- [x] `internal/pricing`: embedded `gcp.json` per-family rates (**approximate, us-central1, verify**), capacity-weighted `Blend`, `Static` price model
- [x] `kube.Inventory.ListNodes`: instance type, region, spot flag, capacity
- [x] `recommender.IdleMonthlyCost` / `IdleMonthlyBreakdown`: idle = request − p95 CPU / request − max memory, × replicas × 730 (CPU/mem split)
- [x] `trikor scan --prometheus URL [--window 14d]`: usage + idle $/mo table sorted by cost, plus a total. 8-worker stdlib pool (`cli/pool.go`).
- [x] Spot discount: `pricing.DefaultSpotDiscount` (0.6) applied when `kube.Node.Spot` (GKE/EKS/Karpenter labels).
- [x] Per-workload pricing: `kube.NodesForWorkloads` (pod→node) + per-ref blend; falls back to cluster blend when no pods are scheduled.
- [x] AWS/Azure approximate tables (`aws.json`, `azure.json`) + `pricing.Catalog` routes by instance-type shape (`m5.large`, `Standard_D*`).
- [x] `kube.allowedContexts` in config (default `["kind-gitsize"]`); widen deliberately for CronJob / non-lab.

## Weeks 3–4: recommender (§8)
- [x] `recommender.Recommend(w, usage, Policy, Rates)`: pure and deterministic. Implements every §8 rule:
  opt-out annotation, coverage guard, CPU pXX + headroom, throttle guard (request kept, limit raised ×1.25),
  memory max(p99, max) + headroom (never below the peak), OOM → max ×1.3 and never reduced, memory limit = request
  (only where a limit exists), CPU limits keep-ratio|remove|match-request, 50% step cap on every value,
  <10% reductions dropped as noise, HPA steady-state replica model (skips when scale-out cancels the saving),
  JVM caveat, confidence High/Medium/Low, $5 minimum saving (increases are exempt).
- [x] 20-case table test in `recommender/recommend_test.go` (each case shows its arithmetic in a comment).
- [x] `trikor recommend [-o table|json|md] [--confidence] [--min-saving] [--show-skipped]`
- [x] `config.cpuPercentile` restricted to 50|95|99 (the only stats collected)
- [x] Workload-age guard (v0.2, §8.1): `domain.Workload.CreatedAt` (approved) from `metadata.creationTimestamp`; `recommender.Policy.Now`/`Window` (set once per scan by the CLI); skip when `Now − CreatedAt < window`, category `too_young`. Zero `CreatedAt` or zero `Now` disables the guard. Live: lab workloads (11d18h old) are refused with `--window 14d`, not with `1h`.
- [x] Containers without requests (v0.2 item 4, opt-in `policy.missingRequests: propose` / `--missing-requests`): requests only, never limits; limit-only containers untouched; QoS before/after from effective values (`Container.PodRequests` from the running pod, read only when proposing; `Recommendation.QoSChange`), ⚠ QoS section in the PR body, `qos_change` in json-v1; manifest insert of a missing `resources` block (`yamledit.InsertContainerResources`, goldens); the default skip now says how to opt in (`no_requests`).
- [x] Multi-container HPA model uses the summed pod CPU. Validated on the lab (2026-12-27, metrics-server + autoscaling/v2): a pod with `burn` at 100m and `idle` at 0m, each requesting 100m, reports 50% utilization, the summed model. With one container missing its CPU request the controller reports `ScalingActive=False: missing request for cpu`; the model now says so (replicas stay) and flags when proposed requests switch the HPA on. `ContainerResource` utilization targets (per container) are not modeled: they fail closed as a detection gap.

## Weeks 5–6: locate → patch → validate → PR (§9, §10)
- [x] `patcher/yamledit`: text-level splicing at kyaml line/column positions. Comments, quoting and key order are preserved, and nothing is re-marshalled. Supports replace, delete (removing an emptied `limits:`) and insert. Flow style (`{cpu: 1}`) for inserts/deletes → `ErrUnsupported`. CPU keeps the file's `m` style.
- [x] `patcher/manifest`, `patcher/helm` (values file at a verified path), `patcher/kustomize` (edits an existing overlay patch, or adds `trikor-<kind>-<name>.yaml` + a `patches:` entry; **never edits a base**). Golden files in `test/golden/{manifest,helm,kustomize}`; regenerate with `go test ./internal/patcher/... -update` and review the diff.
- [x] `locator.Chain`, `locator/search` (refuses ambiguous matches and files in a kustomize base that overlays use), `locator/argocd` (instance label / status.resources → source matching repo → kustomize dir | Helm chart | manifest dir), `locator/helmprobe` (sentinel `777m` probe-render via `helm template`; includes a real-helm test)
- [x] `validate`: manifest and kustomize (`kubectl kustomize`, local only) compare whole objects, Helm compares values files. Fails unless only the target resources changed **and** they equal the proposed values.
- [x] `gitops` (`git` CLI in a temp clone; the token goes in via a `GIT_CONFIG_*` env header, never in argv or URLs), `provider/github` (net/http; marker dedupe, labels)
- [x] `prflow`: Plan (group per file) and Runner (branch per group, validate, diff or commit/push/PR). The PR body is deterministic (golden `test/golden/prflow/body.md`).
- [x] `trikor pr --repo <url|path> [--repo-url] [--base] [--create-pr] [--confidence medium]`. Dry run by default. The user's repo is never modified.
- [x] Real GitHub PR: `trikor pr --create-pr` from the lab opened https://github.com/trikorai/trikor-lab-gitops/pull/1 (one file, +6/−6, only `resources`; evidence + rollback in the body); a rerun updated the same PR (dedupe). Test repo `trikorai/trikor-lab-gitops` is public: upstream Online Boutique manifests only.
- [x] Live ArgoCD 3.6.7 (core): Application with no auto-sync → `found via argocd` through `status.resources` (no instance label yet). Live Flux 2.10.2: GitRepository + Kustomization (prune off; no spec changes, no restarts) → `found via flux`. Both installed on the kind lab; Flux is still reconciling `boutique` from the test repo (interval 10m).
- [x] Helm: a key no values file sets yet is added to the highest-precedence file (`yamledit.InsertResources`, golden files for every shape; `{}`/null count as unset). Multi-source `$values` (remote chart): v0.2 item 3b, done.
- [x] Helm validation renders the chart before and after (`SourceLocation.Chart`, approved), twice each to detect non-deterministic charts; tested with the real `helm`.
- [x] Render in the release namespace (`ChartRef.Namespace`, approved; `helm template --namespace`, validated as a DNS-1123 name) and with `--skip-tests`. Found by the live podinfo test: random test-hook names made every render differ, and `{{ .Release.Namespace }}` charts rendered into `default`. Live: podinfo 7.1.0 via ArgoCD → validated insert into the committed Application.
- [x] Kustomize JSON6902 patches (`target:`) are ignored, so a new SMP is added instead. Checked on the corpus (0 broken) and with real `kubectl kustomize` tests; trikor now registers its own SMP with a `target:` too.
- [x] `locator/flux`, `locator/helmlabels`, GitLab provider (`provider/gitlab`); locator chain in main: ArgoCD → Flux → Helm labels → search.

## Week 7: explain (§11)

- [x] `internal/explain`: optional LLM PR-body rewriter (off by default: `explain.enabled: false`)
  - Input = recommendation JSON + deterministic `prflow.Body`; output may only rephrase.
  - Post-check: every number in the LLM text must appear as a JSON *value* (keys ignored); else fall back.
  - `--redact` / `explain.redact` replace namespace + workload names before the API call and restore after.
  - API key from `ANTHROPIC_API_KEY` only (never logged); `explain.model` configurable (default `claude-sonnet-4-5`).
  - Anthropic Messages API via `net/http` (no SDK) — same pattern as `provider/github`.
  - `prflow.Explainer` interface; wired only in `cmd/trikor/main.go`.

## Week 8: MCP server (§12)

- [x] `internal/mcpserver`: minimal MCP over stdio with `encoding/json` only. Newline-delimited JSON-RPC 2.0; `initialize`, `ping`, `tools/list`, `tools/call`; notifications ignored; batches rejected. Imports only `domain`; tools sit behind `Scanner` / `Recommender` / `PROpener` interfaces.
- [x] Tools: `scan_cluster`, `list_recommendations`, `explain_workload` (deterministic reasons, no LLM), `savings_summary`, `create_rightsizing_pr` (a tool error unless `AllowPR`).
- [x] `trikor mcp [--context] [--kubeconfig] [-n] [--prometheus] [--window] [--allow-pr --repo ...]`. Adapter in `cli/mcp.go` reuses `gatherCtx` / `recommendAll` / `executePR` (extracted from `runPR`).
- [x] Real MCP client: a headless Claude Code session (`claude -p --mcp-config`, trikor as the only server, only trikor tools allowed) called `savings_summary` and `list_recommendations` against the lab and reported the same numbers as the CLI; `create_rightsizing_pr` was refused without `--allow-pr`. `make e2e` also drives all 7 tools over stdio. Cursor not tried.
- [x] Cost per team/label (v0.2): `domain.Recommendation.Allocation` (approved), `costAllocation.labels` + `namespaceFallback`; `report`/`scan --group-by`, MCP `savings_summary` `group_by` (configured keys only), `json-v1` `allocation`, `trikor_workload_allocation` (sanitized label names + `allocation_group`), Grafana "By team" row.

## Week 9: report + GPU idle (§16, §17)

- [x] `internal/report`: `HTML` / `Markdown` / `JSON` from `report.Data` (recommendations, skipped, optional `IdleRow`s, totals per namespace). `html/template` + `go:embed`, inline CSS, no JS. Golden: `test/golden/report/sample.html`.
- [x] `trikor report [-o html|md|json] [--confidence] [--min-saving] [--show-skipped]` (same pipeline as `recommend`, plus idle cost rows from `recommender.IdleMonthlyCost`).
- [x] GPU idle (report-only): `prom.GPUQueries` + `AttachGPU` (DCGM + kube-state-metrics); `report.GPURow` + HTML/MD section; `pricing.GPUIdleMonthly` (approx T4 $/hr). No PRs. Not live-tested against DCGM.
- [x] Idle rows include CPU vs memory breakdown (`IdleRow.CPUCost` / `MemCost`, report tables + namespace totals).

## Week 10: release scaffolding (§14, §16)

- [x] `.goreleaser.yaml` (multi-OS binaries, checksums, Homebrew tap stub — needs real org/token to publish).
- [x] `charts/trikor` Helm chart: `serve` Deployment + Service, ServiceMonitor, PrometheusRule, Grafana dashboard, opt-in PR CronJob, read-only ClusterRole, generated ConfigMap (`make chart` renders with all options and validates the config).
- [x] `deploy/rbac/readonly-clusterrole.yaml`.
- [x] Signed releases (v0.1.3): keyless cosign (GitHub OIDC) for `checksums.txt` (bundle), image and chart by digest; image has BuildKit provenance + SBOM. Verified with `cosign verify`/`verify-blob`; wrong identity and a tampered file are rejected.
- [x] Container image: `Dockerfile` (trikor + git + helm v3 + kubectl, pinned and SHA-256-checked, non-root, read-only rootfs OK); release pushes `ghcr.io/trikorai/trikor:<ver>` for amd64/arm64 and the chart to `oci://ghcr.io/trikorai/charts`. CI builds + smoke-tests the image. Tested locally: `serve` in the container against the lab.
- [x] GHCR packages `trikor` and `charts/trikor` are public (org setting "Package creation: Public" had to be enabled first). Repo public since 2026-12-25; private vulnerability reporting on.
- [x] Homebrew: `homebrew_casks` → `trikorai/homebrew-tap` (secret `HOMEBREW_TAP_GITHUB_TOKEN`, tap-only token). v0.1.2: `brew install trikorai/tap/trikor` installed and ran 0.1.2 on macOS.
- [x] In-cluster mode: reserved context `in-cluster` (must be allowlisted and passed explicitly; `--kubeconfig` with it is refused).
- [x] `trikor serve`: rescan every `--interval`, `/metrics` (stdlib exposition, bounded labels via `recommender.RejectionCategory`), `/healthz`, `/readyz`; keeps the last result on a failed scan. Tested live against the lab (197 series, 12 workloads) natively and in the container.
- [x] Chart installed on the kind lab: pod Ready via `in-cluster`, ServiceMonitor scraped (`up{job="trikor"}=1`), 4 alert rules healthy, Grafana sidecar loaded the dashboard (reload 200), all 21 panel queries return data. Also installed anonymously from `oci://ghcr.io/trikorai/charts/trikor:0.1.0` with the published image. Still open: a visual check of the dashboard in the Grafana UI.
- [x] `prs` CronJob in a pod (published chart + image 0.1.2, `in-cluster`): cloned the GitHub test repo, located via Flux, patched and validated in the image, dry run. Real `--create-pr` is proven from the CLI; in-cluster `createPR: true` only adds the token Secret.
- [x] Demo video / install docs polish (v0.3.1 demo GIF + MP4 in the README, 2026-12-27).

## Handoff (for the next agent)

**Status (2026-12):** Implementable Weeks 1–10 code is done. Unit tests green. No more product code
without either (a) a lab/live environment, (b) a domain-type change the user approved, or (c) a
product decision (e.g. propose unset requests).

**Read first:** `AGENTS.md` → `CLAUDE.md` → `docs/tasks.md` (unchecked boxes) → only the needed
`docs/architecture.md` § for your task.

**Do not** invent “next week” work that needs new deps or domain changes without asking.

## Hardening (2026-12-14)

- [x] A. Package-by-package bug review (recommender → … → cli). Each fix has a regression test, written before the fix.
- [x] B. Every package ≥ 80% coverage (lowest: patcher/manifest 83.3%). `cmd/trikor` 21% → 86%, `locator` 0 → 100%, `patcher/yamledit` no tests → 92%.
- [x] C. Real-world corpus: `make corpus` (12 public repos, `test/corpus/`). 201 pass / 137 unsupported / **0 broken**. Results in `test/corpus/results.md` (gitignored, regenerated).
- [x] E. `make e2e` (`test/e2e/run.sh`): 8 checks of every command against the live lab: context refusals, scan, recommend, report ×3, pr dry run (diff only touches resources, lab repo untouched), MCP over stdio, live PromQL. Verified it fails on broken preconditions.
- [x] F. `make vuln`: Go 1.27.4 stdlib + golang.org/x/net v0.57.0 had 9 reachable vulnerabilities; now Go 1.27.5 + x/net v0.64.0, "No vulnerabilities found".
- [x] D. `FuzzSetResources` in `patcher/yamledit` (invariant: decoded YAML differs only in the target values). Found 5 editor bugs; ~6M execs clean after the fixes.
- [x] Helm validation now renders the chart in the product too (v0.2 item 3a).
- [x] Flux `HelmRelease` inline `spec.values` (2026-12-14, "match by values", see Decisions). Corpus onedr0p/home-ops: 26 pass, 14 unsupported (top-level `spec.values.resources`), 0 broken.
- [x] Top-level `spec.values.resources` (single-workload charts: echo, recyclarr, cloudnative-pg …, 14 in onedr0p) and per-component maps (`resources.osd`, rook-ceph): decided (2026-12-27) to render instead of a rule. With `helm.pullRemoteCharts` the Flux locator resolves the chart (OCIRepository / HelmRepository), pulls it and probes it like charts in Git; validated live (Flux 2.10, podinfo OCI chart). The corpus never pulls, so its count is unchanged.
- [x] ArgoCD remote charts (v0.2 item 3b, opt-in `helm.pullRemoteCharts`): inline `valuesObject` / `values: |` in the committed Application (`ChartRef.Inline`, approved; `HelmValuesInline` + `helm.InlinePatcher`) and multi-source `$values` files; chart pulled once per run (`helmprobe.ExecPuller`, exact versions, https/oci, inputs validated); validated by a full render with the pulled chart.
- [x] 123 of 137 corpus "unsupported" are search ambiguity (same Deployment in several files, e.g. `*-all-in-one.yaml` + `kustomize/base`). Checked on the lab (2026-12-27): with a duplicate of `besteffort/worker.yaml` in `legacy/`, the ArgoCD locator picks the deployed file (`found via argocd`); search alone refuses. A local `--repo` checkout now passes its `origin` URL to ArgoCD/Flux (`gitops.SourceOrigin`), so that case resolves without `--repo-url`; the search refusal now says how to resolve it. The corpus has no cluster, so its count is unchanged by design.
- [x] The drift check (validate) refuses a PR when the file declares a value the cluster isn't running. Checked with a real drift on the lab (2026-12-27: `kubectl set resources` cartservice cpu 200m → 300m): the PR is refused with `drift: file declares requests.cpu = 200m but the cluster runs 300m; sync the cluster or the file first`. Decision: keep refusing, not warn. The recommendation is computed from the running value while the PR edits the file's, so the diff and saving would disagree, and merging would silently revert a manual (often emergency) change.

## Later
Weeks 11–12 are launch (Show HN, etc.) — mostly HUMAN. Remaining eng polish: e2e/corpus against the lab, live Prom/Argo/GitHub checks, cosign.

## v0.1 launch (Trikor)

- [x] Commit 1: rename gitsize → Trikor (`b9a0091`).
- [x] Commit 2: explainable recommendations + honest PR output (memory p50, confidence reasons, all rejections, unit totals, `-o json-v1`, PR title/body split, pricing assumptions; `recommend -o json` `[]` fix).
- [x] Commit 3: workload-aware safety: VPA (skip Auto/Recreate), KEDA ScaledObject detection, memory-target HPA, chart RBAC (`keda.sh`, `autoscaling.k8s.io`, read-only), CronJob/Job report-only, per-kind policy profiles + all tunables in `.trikor.yaml`.
- [x] Commit 4: `trikor check` (CI guardrail, no cluster): `--base` (merge base, read-only git) / `--before` / snapshot; static rates from `check.pricing`, an instance type, or the embedded default; rules with configurable severities + net and per-workload budgets; `-o table|json|md|github`; exit 0/1/2; GitHub Actions / GitLab CI docs (§8.2).
- [x] Commit 5: `trikor verify`: `trikor.baseline/v1` marker in every PR body (`pr --body-dir` saves bodies), statuses verified/regressed/not-deployed/drifted/missing/insufficient-data, rules (OOM, throttling, restarts, usage vs new requests/limits), requested-resource verification at live replicas with billing still unavailable, suggested rollback + `--rollback` PR via the validated flow, `-o table|md|json` (`trikor.verification/v1`), exit 0/1/2/3 (§10.1).
- [x] Commit 6: read-only MCP tools `check_manifests` (`trikor.check/v1`, files confined to `--check-dir` via `os.Root`) and `verify_pr` (`trikor.verification/v1`, server's `--context` only, no rollback/PR), sharing `checkDoc`/`verifyDoc` with the CLI.

## Decisions

- 2026-12-25: Pre-launch audit (external review, each item checked against the code before fixing): Homebrew publishing commented out until the tap exists; standalone RBAC synced with the chart (it lacked batch/VPA/KEDA, so `scan` failed or refused workloads); recommender: a NaN throttle fraction counts as throttled, and `match-request` adds no CPU limit to a throttled container that has none; several VPAs on one workload: an active one always wins over `Off`; `helm template` args: release names must match Helm's rule (a cluster-supplied `--post-renderer=…` would have run a program), chart/values paths may not start with `-`; MCP `scan_cluster` idle cost now uses per-workload rates, like `scan` (shared `clusterData.idleCost`).
- 2026-12-25: The Helm chart's CronJob is a **preview**: trikor v0.1 has no in-cluster mode (it always needs `--context` from a kubeconfig), so it does not run as-is. NOTES.txt and values.yaml say so. In-cluster support is an open design item.

- 2026-12-25: The annotation domain is `trikor.io` (the user is not buying `trikor.ai`). It only needs to be a domain the project controls, so names don't collide with other tools' annotations.

- 2026-12-25: MCP `check_manifests` reads only through `os.Root` on `--check-dir` (default `.`): a model chooses the paths, so absolute paths, `..` and escaping symlinks are refused (an escaping symlink fails the whole call: fail closed). `base_ref` must not start with `-`. A failing check is a normal result (`result: fail`), not a tool error.
- 2026-12-25: MCP `verify_pr` takes the PR body as text (≤ 1 MiB; the agent gets it from the Git host), uses only the server's `--context`, has no rollback option, and never calls the PR opener, even with `--allow-pr`. Rollback stays a deliberate CLI action (`trikor verify --rollback`).
- 2026-12-25: `internal/mcpserver` now imports `internal/schema` (leaf wire types, imports only domain) so the tools return the exact versioned documents instead of a re-shaped copy.

- 2026-12-25: `verify` is stateless: the claim is the `trikor.baseline/v1` marker in the PR body. The user passes the body (`--baseline`; `gh pr view N --json body -q .body`). No GitHub API call is added, so it works the same for GitLab and offline. Fetching the body by PR number can come later through the provider.
- 2026-12-25: `verify` never passes on missing evidence: not-deployed, drifted, missing and low-coverage workloads make the result `inconclusive` (exit 3, distinct from regressed = 1 and could-not-run = 2). An observed OOM kill or throttling regression counts even with low coverage.
- 2026-12-25: `verify` window defaults to 24h (not the config's 14d analysis window) and is cut to the time since the baseline was recorded. trikor can't see the sync time, which the report states.
- 2026-12-25: Requested-resource verification uses the **live** replica count for both the expected and the live change, so HPA scaling isn't attributed to the PR. Cost is `recommender.MonthlyRequestCost` at today's node prices, shown next to the PR's recorded estimate. Billing and reclaimable savings stay unavailable.
- 2026-12-25: Regression thresholds: OOM kill (any) and throttling above the profile's `throttleThreshold` that is also worse than before are errors. Non-OOM restarts above 2× the earlier rate, memory peak above the new request or ≥ 90% of the new limit, and CPU p95 above the new request are warnings. A workload's own profile sets `minCoverage`/`throttleThreshold`.
- 2026-12-25: Rollback PRs reuse the validated PR flow, with values taken from the baseline. `prflow.Group.Purpose = rollback` changes the id hash, branch (`trikor/rollback-…`), title and labels. Rightsizing ids are unchanged (stable dedupe).

- 2026-12-25: `trikor check` lives in a new pure package `internal/guard` (parse → pair → rules → `schema.Check`). Its only cost formula is `recommender.MonthlyRequestCost`, extracted from the recommender unchanged, so "numbers come only from the recommender" still holds. No domain change, no new deps.
- 2026-12-25: `check --base` diffs against the **merge base** of the ref and HEAD (not the ref itself), so newer commits on main don't show up as the PR's changes. Uncommitted and untracked files are included. `gitops.ChangedSince` is the one read-only function that looks at the user's own checkout.
- 2026-12-25: `check` reads plain manifests only, using the search locator's file rules. Templates that aren't plain YAML, and kustomize patches (no container image), are reported as "not checked", never guessed at. For Helm/Kustomize, render both sides and use `--before`.
- 2026-12-25: `check` defaults: `missing-requests` error, `missing-memory-limit` warn, `cost-increase` warn, `missing-cpu-limit` off (CPU limits are often deliberately absent). No budget by default. In diff mode the rules apply only to added or changed workloads. The budget is the **net** change, so moving resources between workloads isn't penalised.
- 2026-12-25: `check` replica model: `spec.replicas` (default 1); an HPA in the same files → `minReplicas`; DaemonSets → `check.daemonSetNodes` (default 1); CronJobs/Jobs → no cost (as in recommend). An unset request takes the limit's value (Kubernetes defaulting).
- 2026-12-25: `check` exit codes: 1 = policy failure, 2 = could not run (`cli.ExitError`, honoured by main). Other commands still exit 1 on any error (backward compatible). An unknown `check.pricing.instanceType` fails closed (exit 2).
- 2026-12-25: `check` USD figures are rounded to cents, and budgets compare the same rounded figures the messages print.


- 2026-12-01: The module path was a placeholder until the product name was chosen; renamed to `github.com/trikorai/trikor` on 2026-12-25.
- 2026-12-01: Config YAML is decoded with `sigs.k8s.io/kustomize/kyaml/yaml` (already required for the patcher, §9.2), so no extra YAML dep.
- 2026-12-01: Config uses `KnownFields(true)`, so typos in `.trikor.yaml` fail loudly instead of silently using defaults.
- 2026-12-01: `config.Policy` has no `minCPU`/`minMem`/rounding fields yet. They need k8s `resource.Quantity` parsing; add them in week 3 with the recommender.
- 2026-12-01: The `--config` default file is optional. A file passed explicitly must exist.

- 2026-12-01: client-go v0.37.3 (approved by the user). kyaml is pinned to **v0.21.2**: v0.21.3 needs a newer kube-openapi (structured-merge-diff v7) that breaks apimachinery 0.37. Upgrade both together.
- 2026-12-01: `kube.Filter` lives in `collector/kube`, not `domain`, to avoid changing domain types without asking.
- 2026-12-01: The kind lab uses a separate kubeconfig (`~/.kube/gitsize-kind.yaml`), so the user's `~/.kube/config` is never modified.
- 2026-12-01: No List pagination yet. Fine for the lab; add `Limit`/`Continue` before testing on large clusters.
- 2026-12-01: `collector/prom` uses `net/http` + `encoding/json` rather than `prometheus/client_golang`. Only instant queries are needed, which avoids a big dependency. Pod regexes are `strconv.Quote`d, which makes them valid PromQL string literals.
- 2026-12-01: The recommender's `Policy` lives in `recommender`, and `cli.policyFromConfig` maps the config onto it. The rounding and minimum values (5m, 8Mi, 10m, 32Mi) are recommender-only defaults, not configurable yet.
- 2026-12-01: `ceilMul` uses integer math (factor scaled by 1e6), so headroom results are exact. Floats gave off-by-one-step rounding (320Mi × 1.2).
- 2026-12-01: A memory limit is only set where one already exists. Adding a new limit could cause OOM kills that weren't happening before.
- 2026-12-01: The noise filter and step cap apply only to reductions. Increases (OOM, throttling, under-provisioning) always go through and skip the $ minimum.
- 2026-12-01: Weeks 5–6 use **no new Go deps**: the `git` CLI instead of go-git, net/http instead of go-github, `kubectl kustomize` instead of krusty, and `helm template` (already in §9.1).
- 2026-12-01: The Helm values key is found in the locator phase (probe-render), so `SourceLocation.FilePath` = the values file and `YAMLPaths` = verified keys. No domain change was needed.
- 2026-12-01: `prflow.Group.Locs` holds one location per recommendation, because two workloads in one values file may both have a container named `api` at different paths.
- 2026-12-01: trikor commits in its temp clone as `trikor <trikor@users.noreply.github.com>` and force-pushes its own `trikor/*` branches (re-runs update the same PR via the marker).
- 2026-12-01: A git commit is ON HOLD at the user's request. Don't commit until the user sets their git identity and says to.
- 2026-12-01: Week 7 `explain` uses **net/http** against Anthropic Messages API (no anthropic-sdk-go), matching the Weeks 5–6 “no new deps” decision for GitHub. Number allowlist walks JSON values only so field names like `CPUP99Milli` cannot authorize inventing `99`.
- 2026-12-01: Week 8 `mcpserver` uses **no MCP SDK** (architecture §12 names the official one). stdlib JSON-RPC over newline-delimited stdio is enough for initialize/tools. The tools are behind interfaces, so the SDK can replace the transport later.
- 2026-12-01: MCP tool failures (backend errors, `create_rightsizing_pr` without `--allow-pr`) are in-band results with `isError: true`; malformed requests and bad arguments are JSON-RPC errors (-32602). Unknown argument keys are rejected.
- 2026-12-01: `create_rightsizing_pr` is always listed, so clients discover it, but it is refused without `--allow-pr`. The target repo comes only from the server's `--repo`, never from tool arguments. It defaults to medium+ confidence and supports `dry_run`.
- 2026-12-01: `report` and `mcpserver` only display or sum numbers produced by the recommender (`MonthlySavings`, `IdleMonthlyCost`); neither computes any. `report.Data` is input only; `report.Summarize` adds totals and sorts a copy.
- 2026-12-01: `trikor report` defaults `--show-skipped` to true (an audit should say what was left out), unlike `recommend`.
- 2026-12-01: Spot discount default 0.6; AWS/Azure tables are approximate (same honesty note as GCP). GPU idle $ uses `ApproxGPUHourlyUSD` (T4-class) and never feeds the recommender/PRs.
- 2026-12-01: Locator chain is ArgoCD → Flux → Helm labels → search. Flux/helmlabels/GitLab landed without new deps.
- 2026-12-01: Week 10 ships release *scaffolding* only (GoReleaser + chart + RBAC). Publishing needs the real GitHub org and cosign keys.
- 2026-12-01: `kube.allowedContexts` defaults to `kind-gitsize` only; empty context still refused. Per-workload rates use currently scheduled pods (not historical node placement).
- 2026-12-14: After an OOM kill the memory **limit** is never reduced either (the sampled max can miss the spike that hit it).
- 2026-12-14: Adding a CPU limit where none existed (`cpuLimits: match-request`) is not an "increase", so it no longer bypasses the $ minimum or the HPA check.
- 2026-12-14: `yamledit.SetResources` verifies its own output: it re-decodes both versions and refuses (`ErrUnsupported`) unless only the target values changed. Text splicing stays for minimal diffs; the check makes odd layouts a refusal, never a bad file.
- 2026-12-14: yamledit refuses YAML anchors/aliases that share the edited block (editing it would change every alias), bare-CR / NEL / LS / PS line breaks, and a block scalar ending the file without a newline.
- 2026-12-14: New kustomize patches are registered with `target: {kind, name}` (no namespace), and use the name before the overlay's own `namePrefix`/`nameSuffix`. A plain SMP must repeat the incoming namespace exactly, which the patcher cannot know (verified against kubectl's kustomize v5.0.4). Patch files outside the overlay dir (`../shared`) are never edited.
- 2026-12-14: validate checks drift (any target value the file declares must equal the cluster's current value) and compares every non-cpu/memory key in the target resources block (GPUs, ephemeral-storage).
- 2026-12-14: PR/MR dedupe requires head branch == ours **in the same repo/project**, not just the marker: anyone can paste the marker into a PR from a fork.
- 2026-12-14: The `gitops` clone includes gitignored files in Diff/Commit/Reset (`--force`, `clean -x`). The clone is fresh, so only trikor wrote them; without this, a new patch under an ignored path was left out of the commit while its kustomization entry went in.
- 2026-12-14: Lab desired state lives in a separate local repo `~/gitsize-lab-gitops` (`boutique/manifests.yaml`, built from `.lab-build/`, hidden so trikor's search skips the duplicate upstream copy). The manifest is **upstream Online Boutique v0.10.7 except image names**: the upstream images are amd64-only and ran under qemu on Apple Silicon (macOS 12: no Rosetta), which inflated CPU/memory several-fold (currency/payment "OOMs" at 128Mi; natively they use ~25Mi) and stopped .NET from starting. Every service now runs a native arm64 build of the same source (`gitsize-lab/<svc>:v0.10.7-arm64`, `kind load`ed); rebuild steps in that repo's README. Lab numbers are now representative.
- 2026-12-14: Go 1.27.4 → 1.27.5 and golang.org/x/net v0.57.0 → v0.64.0 (pulls x/sys, x/term, x/text patch bumps; kyaml/apimachinery/client-go unchanged) to fix 9 reachable vulnerabilities from govulncheck. No new modules. CI reads the version from go.mod.
- 2026-12-14: Money math wraps each product in an explicit `float64(...)` (recommender `monthlyCost`, `IdleMonthlyBreakdown`, `pricing.blend`). The Go spec lets the compiler fuse `x*y+z` into FMA (arm64 does), so identical costs could differ in the last bit and numbers could differ between amd64 and arm64; an explicit conversion forces separate rounding.
- 2026-12-14: When the memory request is raised, the memory limit is not reduced in the same PR (kept, or raised to the request). Usage that outgrew its request is the likeliest to keep growing; cutting the cushion at the same time invites an OOM kill. Found on the lab: emailservice (max 64.2Mi, request 64Mi, limit 128Mi) got request 80Mi **and** limit 128Mi → 80Mi.
- 2026-12-14: Flux HelmRelease inline values: **match by values, no chart download** (user's choice over rendering the remote chart). Remote chart (OCI/Helm repo/`chartRef`/`chart.spec.url`) or inline override → find the HelmRelease's file under its Flux Kustomization's path (by name; namespace must match if set); use the `spec.values` block keyed by the container name whose cpu/memory equal what the cluster runs; exactly one, else refuse. Location reuses `HelmValues` + a `spec.values.…` path (no domain change). Patcher and validator pick the document by path: the first document if it has it (plain values files, unchanged), else the single later document that does.
- 2026-12-25: Domain additions for commit 2 (approved: memory p50, `ConfidenceReasons`, `Rejections`; flagged in the report: `CPURequestChangeMilli` / `MemRequestChangeBytes`, needed because unit totals depend on replicas and the HPA model, which only the recommender knows). Machine output is versioned in `internal/schema` (`-o json-v1`) instead of adding `json` tags to domain types, so `-o json` and MCP stay unchanged.
- 2026-12-25: VPA: every `updateMode` except `Off` is skipped (not only Auto/Recreate): `Initial` and `InPlaceOrRecreate` also overwrite Git's requests on pods. Unset mode reads as `Auto` (the VPA default).
- 2026-12-25: Autoscaler detection fails closed: a CRD that is not installed means none; no permission to list it (or no dynamic client) refuses the workload with the reason.
- 2026-12-25: CronJobs/Jobs: report-only with **no** cost or unit totals (transient pods; requests × replicas × 730 h would overstate). The cronjob profile cannot leave report-only in v0.1 (config validation). The gpu profile is report-only by default but may be set false.
- 2026-12-25: Domain additions for commit 3 beyond the approved list, both required by it: `Container.GPUs` (selects the gpu profile) and `Recommendation.ReportOnly` (reason no PR is opened). Profiles resolve in the recommender (`Profiles.PolicyFor`), so numbers still come only from there.
- 2026-12-14: Corpus harness lives in `test/corpus` behind the `corpus` build tag (never part of `make test`). It models API-server defaulting (missing request = limit) and adds a full Helm render check the product doesn't have yet.

## Log

- 2026-12-25: Pre-launch fixes from an external audit (all claims verified first; see Decisions). New tests: recommender NaN-throttle and throttled match-request cases, `TestActiveVPAWins`, `TestRenderRefusesFlagLikeArgs`, `TestIdleCostUsesWorkloadRates`. README: install (Release + `go install`), all 7 MCP tools, `kube.allowedContexts`. Help/chart examples use `my-cluster`. Architecture layout and tool descriptions match the code. `make check` green, `make chart` ok.
- 2026-12-25: Pre-push: skip annotation `trikor.ai/skip` → `trikor.io/skip` (pinned by `TestSkipAnnotationName`). Git history rewritten so every commit's author and committer is `Trikor <trikorhq@gmail.com>`, with the original dates kept; this repo's local git config is set to that identity. No tracked file or commit message in any commit contains a personal name or email.
- 2026-12-25: Commit 6, read-only MCP tools: `check_manifests` and `verify_pr` (mcpserver `Checker`/`Verifier` interfaces; mcpserver now also imports the leaf `internal/schema`). CLI `checkDoc` (with a `checkFiles` reader: `osFiles` for the CLI, `rootFiles` over `os.Root` for MCP) and `verifyDoc` are shared by the command and the tool. `mcp --check-dir` (opened once, fails fast). `gitops.ChangedSince` refuses refs/paths starting with `-`. `make check` green; `make e2e` 11/11 (10m window; the MCP step calls both tools on the lab and checks that `../` is refused).
- 2026-12-25: Commit 5, `trikor verify`: `schema.Baseline` + marker (HTML-escaped JSON in a hidden comment, appended after any LLM rewrite, also in dry runs; `prflow.Result.Body`, `Runner.Now`), `pr --body-dir`, pure `internal/verify` (statuses, rules, honest requested-resource verification, rollback suggestion), `verify` CLI (baseline from file/stdin, cluster must match `--context`, window cut to time since recording, profile thresholds per workload, `--rollback` reusing `executePR` with `prflow.PurposeRollback`: own id/branch/title/labels), `trikor.verification/v1` golden. `make check` green; `make e2e` 11/11 (10m window); live: lab PR body → verify: 12 not-deployed (exit 3); same baseline with live values as expected → 12 verified, live change = expected (exit 0); lab repo untouched.
- 2026-12-25: Commit 4, `trikor check`, the CI cost guardrail (no cluster): `internal/guard` (parse manifests, pair base/head by kind/ns/name, rules, budgets), `trikor.check/v1` (`internal/schema/check.go`, golden), `gitops.ChangedSince` (merge base, read-only), `search.Walk`/`IsManifest`/`InManifestDir` shared with the locator, `recommender.MonthlyRequestCost` extracted (existing tests unchanged), `check:` config section, `-o table|json|md|github`, exit 0/1/2. `make check` green; `make e2e` 10/10 (10m window: a fresh Prometheus gap made 30m 67% coverage, and `pr` correctly refused); live on a throwaway clone of the lab repo: +1.9 CPU cores on checkoutservice → +$30.25/month, over a $25 budget → exit 1 with annotations; bad ref → exit 2; lab repo untouched.
- 2026-12-25: Commit 3, workload-aware safety: VPA (skip any mode but Off) and KEDA ScaledObjects via the dynamic client, detection gaps fail closed; memory-target HPA never lowers memory and the replica model takes max(CPU, memory); KEDA external triggers not modeled; CronJob/Job inventory (report-only, no cost); `Container.GPUs`; per-kind profiles (stateless, stateful, cronjob, jvm, gpu) and every recommender tunable in `.trikor.yaml`; report-only recommendations never reach `pr` / MCP PRs; chart RBAC read-only for `batch`, `autoscaling.k8s.io`, `keda.sh`. `make check`, `make chart` green; `make e2e` 9/9 (30m); live: StatefulSets get the stateful profile.
- 2026-12-25: Commit 2, explainable recommendations + honest PR output: memory p50 collected; `ConfidenceReasons`, `Rejections` (every skip reason) and `CPURequestChangeMilli`/`MemRequestChangeBytes` on `Recommendation`; `-o json-v1` (`internal/schema`, golden); PR title "requested-resource cost change", body splits units / estimated cost / "reclaimable / verified: unavailable (no billing data)", observed-usage table, pricing assumptions; fixed `recommend -o json` printing `null` when nothing is shown. `make check` green, `make e2e` 9/9 (30m window).
- 2026-12-25: Renamed gitsize → Trikor (own commit; see the checklist item). Lab infrastructure names kept. `make check` green, `make chart` ok, corpus 227/151/0, `make e2e` 8/8 (30m window: the last hour had a ~20-minute gap, so recommend correctly refused at 67% coverage).
- 2026-12-14: OOM wording fixed ("N restart(s) in window, at least one OOMKilled"; PR column "OOM restarts"). Flux HelmRelease inline values added (locator/flux `inline.go`, multi-document values in helm patcher + validate, golden `helm/helmrelease-inline`, corpus HelmRelease mode: 227/151/0). Fuzz found a self-check bug: keys of different YAML types that print alike (`000` vs `.00`) collapsed, and the path to a block under a non-string key never resolved; both refused valid edits (fail-safe), fixed with type-tagged keys. Rename checklist added under the GitHub item. Fuzz also found a **hang**: `resource.ParseQuantity` spins on huge decimal exponents (`10E0001000000007000`), so a garbage value in a repo file could hang `trikor pr`; every quantity read from a file now goes through `internal/quantity.Parse` (≤ 64 chars, exponent within ±100). Final: `make check` green, fuzz 5m clean, corpus 227/151/0, `make e2e` 8/8, govulncheck clean.
- 2026-12-14: First clean native 1h window: `recommend` 12 recs, $13.62/mo; `pr` dry run 1 file, 12 workloads, 0 failed, lab repo untouched. Fixed: memory limit was cut while the request was raised (emailservice; see Decisions). `make check` green, `make e2e` 8/8.
- 2026-12-14: Regression + e2e: `make check`, `make vuln` (fixed, see Decisions), fuzz (1.7M execs), corpus (201/137/0, unchanged), live PromQL, new `make e2e` 8/8 on the native lab. Fixed: savings could be -2e-17 instead of 0 on arm64 (FMA), shown as "-0.00".
- 2026-12-14: Lab recreated on this Mac (Docker Desktop + kind). Boutique made to run on arm64 via local lab repo `~/gitsize-lab-gitops` (qemu-tuned probes/limits, native arm64 cartservice). All 12 Boutique (native arm64, upstream probes/limits, 0 restarts, no qemu) + 6 monitoring pods Running. PromQL verified live; `trikor scan`/`recommend` run end to end against the lab (all skipped for coverage until ~1h of data). Fixed: scan's unpriced-types note listed `""` once per workload (now de-duplicated, empty type named).
- 2026-12-14: Hardening A–D done. 37 fixes (recommender 4, prom 1, yamledit 11, kustomize patcher 7, validate 3, locators 4, prflow 2, providers 1 (GitHub + GitLab), gitops 3, explain 1), plus a test that read the real ~/.kube/config, coverage ≥ 80% everywhere, `make corpus` 0 broken, yamledit fuzzed. Toolchain: go 1.27.4 via `GOTOOLCHAIN=go1.27.4` (Homebrew go is 1.23.2), golangci-lint 2.15.0 in `~/go/bin`. `make check` is green.

- 2026-12-01: Pending code filled: idle CPU/mem breakdown, per-workload node pricing, `kube.allowedContexts`. `make test` and `make lint` are green.
- 2026-12-01: Wired flux+helmlabels into main; GPU idle report-only path; Week 10 scaffolding (GoReleaser, Helm CronJob chart, RBAC, release workflow). `make test` and `make lint` are green.
- 2026-12-01: Week 8 done (`internal/mcpserver`, `trikor mcp`) and Week 9 partial (`internal/report`, `trikor report`; GPU idle not started). `executePR` extracted from `runPR`, `gatherCtx` from `gather`. No new deps.
- 2026-12-01: Week 7 done: `internal/explain` + config `explain.model` + `prflow.Explainer` + `--redact` on `trikor pr`. `make test` and `make lint` are green. No live Anthropic/GitHub calls.
- 2026-12-01: Week 1 skeleton done. Toolchain: go 1.27.4, golangci-lint 2.15.0. `make test` and `make lint` are green.
- 2026-12-01: Weeks 5–6 are done: locators, patchers, validate, gitops, the GitHub provider, prflow and `trikor pr`. `make check` is green (20 packages).
- 2026-12-01: Weeks 3–4 are done: the recommender plus `trikor recommend`. `make check` is green. Handing off to Cursor for Week 5.
- 2026-12-01: The Week 2 code is complete (pricing, idle cost, scan with usage). Lab/live testing is deferred: the user will test it themselves.
- 2026-12-01: Week 2 started. Added `collector/kube` + `trikor scan` (inventory only) and the kind lab. Next up: lab Prometheus, then `collector/prom`.

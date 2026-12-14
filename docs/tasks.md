# Tasks

The living checklist. Agents should update it when they finish a task. § numbers refer to `docs/architecture.md`.

**Agents: skip every item marked `(HUMAN ONLY)`.** These are done by the user, not by AI agents.

## Week 1: foundation (§3, §4, §13, §15)

- [x] Go module, `cmd/gitsize/main.go` with ldflags version injection
- [x] `internal/domain`: types from §4 + `WorkloadRef.String()`
- [x] `internal/config`: defaults, strict YAML decode (unknown keys fail), validation (all errors at once), `Nd` durations
- [x] `internal/cli`: root, `version`, `config validate`
- [x] Makefile, `.golangci.yaml` (v2), GitHub Actions CI, `.gitignore`
- [x] `git init` (branch `main`); all files staged
- [ ] (HUMAN ONLY) Set git identity, first commit, GitHub repo, module path
- [x] Add `LICENSE` (Apache-2.0)
- [x] Lab: Colima + kind cluster `gitsize` (kubeconfig `~/.kube/gitsize-kind.yaml`, context `kind-gitsize`)
- [ ] (HUMAN ONLY) Lab: install kube-prometheus-stack + Online Boutique into kind, then run live tests

## Week 2: scan (§6, §7)

- [x] `internal/collector/kube`: Deployments, StatefulSets, DaemonSets + HPA (`autoscaling/v2`) → `[]domain.Workload`; JVM detection from the pod template
  - Fake-clientset tests; include/exclude/label filters; HPA mapped via `scaleTargetRef`.
  - **Safety:** `CheckContext` refuses an empty context and anything not in the allowlist (default `kind-gitsize`).
- [x] `gitsize scan --context kind-gitsize --kubeconfig ~/.kube/gitsize-kind.yaml [-n ns] [-l sel]`: workload table (no usage/cost yet). An explicit `-n` overrides the config excludes. Verified against the real kind cluster.
- [x] `internal/collector/prom`: stdlib HTTP client + `Source.Usage` (11 PromQL queries, max of per-pod percentiles, coverage, OOM, throttle). Fixture and `httptest` tests.
  - [ ] **Not yet checked against a real Prometheus.** The PromQL is only string-tested. Once the lab Prometheus is up, run each query from `prom.Queries` (especially `oom_kills` and `coverage`) and fix any syntax or semantics problems.
  - [x] Bounded parallelism across containers in `scan` via `cli/pool.go` (`forEachLimit`, 8 workers).
- [x] `internal/pricing`: embedded `gcp.json` per-family rates (**approximate, us-central1, verify**), capacity-weighted `Blend`, `Static` price model
- [x] `kube.Inventory.ListNodes`: instance type, region, spot flag, capacity
- [x] `recommender.IdleMonthlyCost` / `IdleMonthlyBreakdown`: idle = request − p95 CPU / request − max memory, × replicas × 730 (CPU/mem split)
- [x] `gitsize scan --prometheus URL [--window 14d]`: usage + idle $/mo table sorted by cost, plus a total. 8-worker stdlib pool (`cli/pool.go`).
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
- [x] `gitsize recommend [-o table|json|md] [--confidence] [--min-saving] [--show-skipped]`
- [x] `config.cpuPercentile` restricted to 50|95|99 (the only stats collected)
- [ ] Workload-age guard (§8.1, "younger than window"): `domain.Workload` has no creation time. Low coverage covers most of it for now. Adding `CreatedAt` changes domain, so **ask the user first**.
- [ ] Unset requests are left alone. Decide whether to propose requests where none exist (that changes QoS class).
- [ ] Multi-container HPA model uses the summed pod CPU. Validate against real HPA behaviour.

## Weeks 5–6: locate → patch → validate → PR (§9, §10)
- [x] `patcher/yamledit`: text-level splicing at kyaml line/column positions. Comments, quoting and key order are preserved, and nothing is re-marshalled. Supports replace, delete (removing an emptied `limits:`) and insert. Flow style (`{cpu: 1}`) for inserts/deletes → `ErrUnsupported`. CPU keeps the file's `m` style.
- [x] `patcher/manifest`, `patcher/helm` (values file at a verified path), `patcher/kustomize` (edits an existing overlay patch, or adds `gitsize-<kind>-<name>.yaml` + a `patches:` entry; **never edits a base**). Golden files in `test/golden/{manifest,helm,kustomize}`; regenerate with `go test ./internal/patcher/... -update` and review the diff.
- [x] `locator.Chain`, `locator/search` (refuses ambiguous matches and files in a kustomize base that overlays use), `locator/argocd` (instance label / status.resources → source matching repo → kustomize dir | Helm chart | manifest dir), `locator/helmprobe` (sentinel `777m` probe-render via `helm template`; includes a real-helm test)
- [x] `validate`: manifest and kustomize (`kubectl kustomize`, local only) compare whole objects, Helm compares values files. Fails unless only the target resources changed **and** they equal the proposed values.
- [x] `gitops` (`git` CLI in a temp clone; the token goes in via a `GIT_CONFIG_*` env header, never in argv or URLs), `provider/github` (net/http; marker dedupe, labels)
- [x] `prflow`: Plan (group per file) and Runner (branch per group, validate, diff or commit/push/PR). The PR body is deterministic (golden `test/golden/prflow/body.md`).
- [x] `gitsize pr --repo <url|path> [--repo-url] [--base] [--create-pr] [--confidence medium]`. Dry run by default. The user's repo is never modified.
- [ ] **Not run against a real GitHub or ArgoCD yet.** All paths are unit-tested with fakes, a local git origin, real `helm` and real `kubectl kustomize`.
- [ ] Helm: adding a key that no values file sets yet is unsupported (v0.1). Multi-source `$values` is unsupported.
- [ ] Helm validation compares values only (no full before/after render), because the chart dir isn't in `SourceLocation` (that's a domain type, so **ask before adding fields**).
- [ ] Kustomize JSON6902 patches (`target:`) are ignored, so a new SMP is added instead. Check that this works on corpus repos.
- [x] `locator/flux`, `locator/helmlabels`, GitLab provider (`provider/gitlab`); locator chain in main: ArgoCD → Flux → Helm labels → search.

## Week 7: explain (§11)

- [x] `internal/explain`: optional LLM PR-body rewriter (off by default: `explain.enabled: false`)
  - Input = recommendation JSON + deterministic `prflow.Body`; output may only rephrase.
  - Post-check: every number in the LLM text must appear as a JSON *value* (keys ignored); else fall back.
  - `--redact` / `explain.redact` replace namespace + workload names before the API call and restore after.
  - API key from `ANTHROPIC_API_KEY` only (never logged); `explain.model` configurable (default `claude-sonnet-4-5`).
  - Anthropic Messages API via `net/http` (no SDK) — same pattern as `provider/github`.
  - `prflow.Explainer` interface; wired only in `cmd/gitsize/main.go`.

## Week 8: MCP server (§12)

- [x] `internal/mcpserver`: minimal MCP over stdio with `encoding/json` only. Newline-delimited JSON-RPC 2.0; `initialize`, `ping`, `tools/list`, `tools/call`; notifications ignored; batches rejected. Imports only `domain`; tools sit behind `Scanner` / `Recommender` / `PROpener` interfaces.
- [x] Tools: `scan_cluster`, `list_recommendations`, `explain_workload` (deterministic reasons, no LLM), `savings_summary`, `create_rightsizing_pr` (a tool error unless `AllowPR`).
- [x] `gitsize mcp [--context] [--kubeconfig] [-n] [--prometheus] [--window] [--allow-pr --repo ...]`. Adapter in `cli/mcp.go` reuses `gatherCtx` / `recommendAll` / `executePR` (extracted from `runPR`).
- [ ] Not tried with a real MCP client (Claude Code / Cursor). Only protocol-level tests with fake handlers, plus CLI tests with the stub cluster.
- [ ] `savings_summary` groups by namespace only. The by-team label from §12 needs the workload labels on `domain.Recommendation` (domain change, **ask first**).

## Week 9: report + GPU idle (§16, §17)

- [x] `internal/report`: `HTML` / `Markdown` / `JSON` from `report.Data` (recommendations, skipped, optional `IdleRow`s, totals per namespace). `html/template` + `go:embed`, inline CSS, no JS. Golden: `test/golden/report/sample.html`.
- [x] `gitsize report [-o html|md|json] [--confidence] [--min-saving] [--show-skipped]` (same pipeline as `recommend`, plus idle cost rows from `recommender.IdleMonthlyCost`).
- [x] GPU idle (report-only): `prom.GPUQueries` + `AttachGPU` (DCGM + kube-state-metrics); `report.GPURow` + HTML/MD section; `pricing.GPUIdleMonthly` (approx T4 $/hr). No PRs. Not live-tested against DCGM.
- [x] Idle rows include CPU vs memory breakdown (`IdleRow.CPUCost` / `MemCost`, report tables + namespace totals).

## Week 10: release scaffolding (§14, §16)

- [x] `.goreleaser.yaml` (multi-OS binaries, checksums, Homebrew tap stub — needs real org/token to publish).
- [x] `charts/gitsize` Helm chart: CronJob + read-only ClusterRole + ConfigMap (`make chart`).
- [x] `deploy/rbac/readonly-clusterrole.yaml`.
- [ ] Signed releases (cosign) + SBOM in CI — enable when registry/keys exist.
- [ ] Homebrew tap repo + container image publish — needs GitHub org.
- [ ] Demo video / install docs polish — HUMAN.

## Handoff (for the next agent)

**Status (2026-12):** Implementable Weeks 1–10 code is done. Unit tests green. No more product code
without either (a) a lab/live environment, (b) a domain-type change the user approved, or (c) a
product decision (e.g. propose unset requests).

**Read first:** `AGENTS.md` → `CLAUDE.md` → `docs/tasks.md` (unchecked boxes) → only the needed
`docs/architecture.md` § for your task.

**Do not** invent “next week” work that needs new deps or domain changes without asking.

## Hardening (2026-12-14)

- [x] A. Package-by-package bug review (recommender → … → cli). Each fix has a regression test, written before the fix.
- [x] B. Every package ≥ 80% coverage (lowest: patcher/manifest 83.3%). `cmd/gitsize` 21% → 86%, `locator` 0 → 100%, `patcher/yamledit` no tests → 92%.
- [x] C. Real-world corpus: `make corpus` (12 public repos, `test/corpus/`). 201 pass / 137 unsupported / **0 broken**. Results in `test/corpus/results.md` (gitignored, regenerated).
- [x] D. `FuzzSetResources` in `patcher/yamledit` (invariant: decoded YAML differs only in the target values). Found 5 editor bugs; ~6M execs clean after the fixes.
- [ ] Open: Helm validation compares values files only. The corpus harness does a full before/after render and found no problem, but the product can't until the chart dir is in `SourceLocation` (domain change, **ask first**).
- [ ] Open: Flux `HelmRelease` inline `spec.values` and ArgoCD remote charts are unsupported. 5 corpus repos (e.g. onedr0p/home-ops, 82 HelmReleases) set resources only that way. Biggest coverage gap for homelab-style users; needs a design decision.
- [ ] Open: 123 of 137 corpus "unsupported" are search ambiguity (same Deployment in several files, e.g. `*-all-in-one.yaml` + `kustomize/base`). In a real run ArgoCD/Flux usually scope the search to the app path; worth checking on the lab.
- [ ] Open: the drift check (validate) refuses a PR when the file declares a value the cluster isn't running. Verify how often that fires on the lab before deciding whether it should only warn.

## Later
Weeks 11–12 are launch (Show HN, etc.) — mostly HUMAN. Remaining eng polish: e2e/corpus against the lab, live Prom/Argo/GitHub checks, cosign.

## Decisions

- 2026-12-01: The module path is `github.com/gitsize/gitsize`, a placeholder until the GitHub org/repo exists.
- 2026-12-01: Config YAML is decoded with `sigs.k8s.io/kustomize/kyaml/yaml` (already required for the patcher, §9.2), so no extra YAML dep.
- 2026-12-01: Config uses `KnownFields(true)`, so typos in `.gitsize.yaml` fail loudly instead of silently using defaults.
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
- 2026-12-01: gitsize commits in its temp clone as `gitsize <gitsize@users.noreply.github.com>` and force-pushes its own `gitsize/*` branches (re-runs update the same PR via the marker).
- 2026-12-01: A git commit is ON HOLD at the user's request. Don't commit until the user sets their git identity and says to.
- 2026-12-01: Week 7 `explain` uses **net/http** against Anthropic Messages API (no anthropic-sdk-go), matching the Weeks 5–6 “no new deps” decision for GitHub. Number allowlist walks JSON values only so field names like `CPUP99Milli` cannot authorize inventing `99`.
- 2026-12-01: Week 8 `mcpserver` uses **no MCP SDK** (architecture §12 names the official one). stdlib JSON-RPC over newline-delimited stdio is enough for initialize/tools. The tools are behind interfaces, so the SDK can replace the transport later.
- 2026-12-01: MCP tool failures (backend errors, `create_rightsizing_pr` without `--allow-pr`) are in-band results with `isError: true`; malformed requests and bad arguments are JSON-RPC errors (-32602). Unknown argument keys are rejected.
- 2026-12-01: `create_rightsizing_pr` is always listed, so clients discover it, but it is refused without `--allow-pr`. The target repo comes only from the server's `--repo`, never from tool arguments. It defaults to medium+ confidence and supports `dry_run`.
- 2026-12-01: `report` and `mcpserver` only display or sum numbers produced by the recommender (`MonthlySavings`, `IdleMonthlyCost`); neither computes any. `report.Data` is input only; `report.Summarize` adds totals and sorts a copy.
- 2026-12-01: `gitsize report` defaults `--show-skipped` to true (an audit should say what was left out), unlike `recommend`.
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
- 2026-12-14: The `gitops` clone includes gitignored files in Diff/Commit/Reset (`--force`, `clean -x`). The clone is fresh, so only gitsize wrote them; without this, a new patch under an ignored path was left out of the commit while its kustomization entry went in.
- 2026-12-14: Corpus harness lives in `test/corpus` behind the `corpus` build tag (never part of `make test`). It models API-server defaulting (missing request = limit) and adds a full Helm render check the product doesn't have yet.

## Log

- 2026-12-14: Hardening A–D done. 37 fixes (recommender 4, prom 1, yamledit 11, kustomize patcher 7, validate 3, locators 4, prflow 2, providers 1 (GitHub + GitLab), gitops 3, explain 1), plus a test that read the real ~/.kube/config, coverage ≥ 80% everywhere, `make corpus` 0 broken, yamledit fuzzed. Toolchain: go 1.27.4 via `GOTOOLCHAIN=go1.27.4` (Homebrew go is 1.23.2), golangci-lint 2.15.0 in `~/go/bin`. `make check` is green.

- 2026-12-01: Pending code filled: idle CPU/mem breakdown, per-workload node pricing, `kube.allowedContexts`. `make test` and `make lint` are green.
- 2026-12-01: Wired flux+helmlabels into main; GPU idle report-only path; Week 10 scaffolding (GoReleaser, Helm CronJob chart, RBAC, release workflow). `make test` and `make lint` are green.
- 2026-12-01: Week 8 done (`internal/mcpserver`, `gitsize mcp`) and Week 9 partial (`internal/report`, `gitsize report`; GPU idle not started). `executePR` extracted from `runPR`, `gatherCtx` from `gather`. No new deps.
- 2026-12-01: Week 7 done: `internal/explain` + config `explain.model` + `prflow.Explainer` + `--redact` on `gitsize pr`. `make test` and `make lint` are green. No live Anthropic/GitHub calls.
- 2026-12-01: Week 1 skeleton done. Toolchain: go 1.27.4, golangci-lint 2.15.0. `make test` and `make lint` are green.
- 2026-12-01: Weeks 5–6 are done: locators, patchers, validate, gitops, the GitHub provider, prflow and `gitsize pr`. `make check` is green (20 packages).
- 2026-12-01: Weeks 3–4 are done: the recommender plus `gitsize recommend`. `make check` is green. Handing off to Cursor for Week 5.
- 2026-12-01: The Week 2 code is complete (pricing, idle cost, scan with usage). Lab/live testing is deferred: the user will test it themselves.
- 2026-12-01: Week 2 started. Added `collector/kube` + `gitsize scan` (inventory only) and the kind lab. Next up: lab Prometheus, then `collector/prom`.

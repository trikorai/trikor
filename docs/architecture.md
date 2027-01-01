# trikor — Architecture

> GitOps-native Kubernetes rightsizing: scan a cluster, compute safe resource values,
> and open Pull Requests against the exact Helm / Kustomize / manifest file that owns each workload.
> No runtime mutation, no ArgoCD drift.

---

## 1. Design principles

1. **Read-only cluster access.** The tool never writes to the cluster. Its only write path is a Git PR.
2. **Git is the source of truth.** Every change is a reviewable diff to the file that owns the workload.
3. **Deterministic engine, AI for words only.** All numbers (requests, limits, savings) come from a
   deterministic, tested algorithm. The LLM only writes PR descriptions and explanations — it never
   decides a value. This is what makes the tool trustworthy to senior SREs.
4. **Safe by default.** Dry-run unless `--create-pr`. Skip anything with insufficient data, recent OOMs,
   or unknown ownership. Cap reduction per PR.
5. **Minimal diffs.** Preserve comments, key order, and formatting. A PR that reformats a whole file
   will never be merged.
6. **Nothing leaves the machine** unless the user enables the LLM explainer with their own API key.
7. **Pluggable everything.** Metrics source, pricing, Git provider, and ownership strategies are
   interfaces, so Phase 2 (agent + SaaS) reuses the same core.

---

## 2. High-level flow

```
            ┌────────────┐   ┌──────────────┐   ┌──────────────┐
            │ Kubernetes │   │  Prometheus  │   │ Pricing      │
            │ API (RO)   │   │  / OpenCost  │   │ (table/API)  │
            └─────┬──────┘   └──────┬───────┘   └──────┬───────┘
                  │ inventory       │ usage stats      │ $/core-h, $/GB-h
                  ▼                 ▼                  ▼
            ┌─────────────────────────────────────────────────┐
            │                 collector                       │
            │  Workloads + containers + HPA + OOM history     │
            └──────────────────────┬──────────────────────────┘
                                   ▼
            ┌─────────────────────────────────────────────────┐
            │            recommender (deterministic)          │
            │  p95/p99 + headroom + guards → Recommendation   │
            └──────────────────────┬──────────────────────────┘
                                   ▼
            ┌─────────────────────────────────────────────────┐
            │       locator  (workload → file + YAML path)    │
            │  ArgoCD/Flux CRs → Helm labels → repo search    │
            └──────────────────────┬──────────────────────────┘
                                   ▼
            ┌─────────────────────────────────────────────────┐
            │  patcher (Helm values / Kustomize / raw YAML)   │
            │  + validator (render diff, schema check)        │
            └──────────────────────┬──────────────────────────┘
                                   ▼
        ┌──────────────┐   ┌───────────────┐   ┌──────────────────┐
        │ explainer    │──▶│ PR provider   │   │ reporter         │
        │ (LLM, opt.)  │   │ GitHub/GitLab │   │ table/MD/HTML/JSON│
        └──────────────┘   └───────────────┘   └──────────────────┘

      Interfaces on top:  CLI (cobra)   |   MCP server (stdio)   |   serve (/metrics, in-cluster)
```

---

## 3. Repository layout

```
trikor/
├── cmd/
│   └── trikor/
│       └── main.go                 # cobra root; wires dependencies
├── internal/
│   ├── cli/                        # cobra commands: scan, recommend, pr, report, check, verify, mcp, serve, config validate, version
│   ├── config/                     # .trikor.yaml loading, defaults, validation
│   ├── domain/                     # core types (Workload, Usage, Recommendation...) — no deps
│   ├── collector/
│   │   ├── kube/                   # client-go inventory: Deployments, StatefulSets, DaemonSets, HPA
│   │   └── prom/                   # PromQL queries → domain.UsageStats
│   ├── pricing/                    # node instance type → $/core-h, $/GB-h (embedded tables + API)
│   ├── recommender/                # deterministic algorithm + guards + confidence score
│   ├── guard/                      # `trikor check`: manifest diff + CI rules (no cluster)
│   ├── verify/                     # `trikor verify`: PR baseline vs live cluster (pure)
│   ├── schema/                     # versioned JSON (recommendations/v1, check/v1, baseline/v1, verification/v1)
│   ├── locator/
│   │   ├── argocd/                 # Application CR → repo/path/valueFiles
│   │   ├── flux/                   # Kustomization / HelmRelease → repo/path
│   │   ├── helmlabels/             # meta.helm.sh/release-name etc.
│   │   ├── helmprobe/              # find a container's values key by probe-rendering (`helm template`)
│   │   └── search/                 # fallback: scan repo YAML for kind/name/namespace
│   ├── patcher/
│   │   ├── yamledit/               # minimal text-level YAML edits (comments, order preserved)
│   │   ├── helm/                   # find values path via probe-render; edit values file
│   │   ├── kustomize/              # edit base or add patch in overlay
│   │   └── manifest/               # edit raw YAML in place
│   ├── validate/                   # `kubectl kustomize` render / values compare; diff must touch only resources
│   ├── gitops/                     # `git` CLI: temp clone, branch, commit, push; read-only ChangedSince
│   ├── provider/
│   │   ├── github/                 # net/http REST client: open/update PRs, dedupe by marker
│   │   └── gitlab/                 # net/http REST client: merge requests
│   ├── explain/                    # optional LLM explainer (Anthropic Messages API over net/http), redaction
│   ├── report/                     # table, markdown, HTML, JSON outputs
│   ├── quantity/                   # bounded Kubernetes quantity parsing for untrusted files
│   ├── repofs/                     # repo reads/writes through os.Root: nothing outside the clone (symlinks)
│   ├── repourl/                    # compare Git URLs (shared by the ArgoCD and Flux locators)
│   ├── consolidate/                # node-consolidation estimate (after − before), pure functions;
│   │                               # fails closed on what it does not model (Pod.Unmodeled: GPUs and other
│   │                               # extended resources, ephemeral storage, hugepages, host ports, pinned volumes)
│   ├── metrics/                    # Prometheus text exposition for `trikor serve` (stdlib only)
│   └── mcpserver/                  # stdlib JSON-RPC MCP server (stdio), 7 tools
├── charts/trikor/                  # Helm chart: serve Deployment, ServiceMonitor, PrometheusRule,
│                                   #   Grafana dashboard (dashboards/), opt-in PR CronJob; read-only RBAC
├── Dockerfile                      # multi-arch image: trikor + git + helm + kubectl, non-root
├── deploy/rbac/readonly-clusterrole.yaml   # standalone RBAC, same rules as the chart
├── test/
│   ├── fixtures/                   # recorded Prometheus responses, sample repos
│   ├── golden/                     # expected patched files and versioned JSON documents
│   ├── corpus/                     # locator/patcher run on public GitOps repos (`make corpus`)
│   └── e2e/                        # kind + kube-prometheus-stack + Online Boutique (`make e2e`)
├── docs/
├── .goreleaser.yaml
├── .golangci.yaml
├── CLAUDE.md                       # rules for AI-assisted development (see §15)
└── go.mod
```

Rule: `domain` imports nothing internal. Everything else depends on `domain` and on interfaces,
never on each other's concrete types. `cmd/trikor/main.go` is the only place that wires concretes.

---

## 4. Core domain types (`internal/domain`)

```go
package domain

import "time"

type WorkloadKind string

const (
    Deployment  WorkloadKind = "Deployment"
    StatefulSet WorkloadKind = "StatefulSet"
    DaemonSet   WorkloadKind = "DaemonSet"
    CronJob     WorkloadKind = "CronJob" // report-only
    Job         WorkloadKind = "Job"     // report-only; Jobs owned by a CronJob are not listed
)

type WorkloadRef struct {
    Cluster   string
    Namespace string
    Kind      WorkloadKind
    Name      string
}

type Resources struct {
    CPURequestMilli int64 // 0 = unset
    CPULimitMilli   int64
    MemRequestBytes int64
    MemLimitBytes   int64
}

type Container struct {
    Name      string
    Image     string
    Current   Resources
    IsJVM     bool  // detected from image/env (-Xmx, JAVA_TOOL_OPTIONS) → special handling
    GPUs      int64 // requested accelerators (any "<vendor>/gpu"); selects the gpu profile
}

type VPAInfo struct {   // VerticalPodAutoscaler targeting the workload
    Name       string
    UpdateMode string    // Off | Initial | Recreate | Auto | InPlaceOrRecreate (unset = Auto)
}

type KEDAInfo struct {  // KEDA ScaledObject targeting the workload
    Name        string
    Triggers    []string // e.g. ["cpu", "prometheus"]
    MinReplicas int32    // KEDA defaults 0 / 100
    MaxReplicas int32
}

type HPAInfo struct {
    Enabled       bool
    MinReplicas   int32
    MaxReplicas   int32
    CPUTargetPct  *int32 // nil if HPA is not CPU-based
    MemTargetPct  *int32
}

type Workload struct {
    Ref         WorkloadRef
    Replicas    int32
    Containers  []Container
    HPA         HPAInfo
    VPA         *VPAInfo  // nil if none
    KEDA        *KEDAInfo // nil if none
    DetectionGaps []string // autoscaler lookups that could not be done; unknown ≠ absent
    Labels      map[string]string
    Annotations map[string]string
}

type UsageStats struct {
    Window        time.Duration // e.g. 14 days
    DataCoverage  float64       // 0..1 fraction of window with samples
    CPUP50Milli   int64
    CPUP95Milli   int64
    CPUP99Milli   int64
    CPUMaxMilli   int64
    MemP50Bytes   int64
    MemP95Bytes   int64
    MemP99Bytes   int64
    MemMaxBytes   int64
    OOMKills      int        // in window
    Restarts      int
    CPUThrottlePct float64   // throttled periods / total periods
    GPU            *GPUStats // nil if container requests no GPU
}

// Filled from NVIDIA DCGM exporter metrics. Report-only; GPU rightsizing PRs are not built yet (§17).
type GPUStats struct {
    Requested      int64   // nvidia.com/gpu count
    UtilP95Pct     float64 // DCGM_FI_DEV_GPU_UTIL
    MemUsedP99MiB  int64   // DCGM_FI_DEV_FB_USED
    MemTotalMiB    int64
    IdleHoursPct   float64 // fraction of window with util < 5%
}

type Confidence string

const (
    High   Confidence = "high"
    Medium Confidence = "medium"
    Low    Confidence = "low"
)

type SkipReason string

type ContainerRec struct {
    Container   string
    Current     Resources
    Proposed    Resources
    Usage       UsageStats
    Reasons     []string   // human-readable "why" lines, deterministic
}

type Recommendation struct {
    Workload        WorkloadRef
    Containers      []ContainerRec
    MonthlySavings  float64    // USD, positive = saving (requested-resource estimate)
    Confidence      Confidence
    ConfidenceReasons []string // every caveat that lowered Confidence; empty when High
    Skipped         bool
    SkipReason      SkipReason // first of Rejections (compatibility)
    Rejections      []string   // every reason the workload was skipped
    // Total request change across replicas, same replica model as MonthlySavings
    // (proposed × expected replicas − current × current replicas); negative = less requested.
    CPURequestChangeMilli int64
    MemRequestChangeBytes int64
    ReportOnly      string     // non-empty: why no PR is opened (CronJob/Job, report-only profile)
}

// Where in Git a workload's resources are defined.
type SourceLocation struct {
    RepoURL   string
    Revision  string
    FilePath  string
    Format    SourceFormat // HelmValues | Kustomize | Manifest
    YAMLPaths map[string]string // container name → YAML path, e.g. "api.resources"
    Strategy  string            // "argocd", "flux", "helm-labels", "search"
}

type SourceFormat string

const (
    HelmValues SourceFormat = "helm-values"
    Kustomize  SourceFormat = "kustomize"
    Manifest   SourceFormat = "manifest"
)
```

---

## 5. Interfaces (the seams)

```go
// collector
type Inventory interface {
    ListWorkloads(ctx context.Context, f Filter) ([]domain.Workload, error)
}

type MetricsSource interface {
    Usage(ctx context.Context, w domain.WorkloadRef, container string, window time.Duration) (domain.UsageStats, error)
}

// pricing
type PriceModel interface {
    // Blended cost of one core-hour and one GiB-hour for the nodes this workload runs on.
    UnitCost(ctx context.Context, w domain.WorkloadRef) (cpuCoreHour, memGiBHour float64, err error)
}

// recommender
type Recommender interface {
    Recommend(w domain.Workload, usage map[string]domain.UsageStats, p Policy) domain.Recommendation
}

// locator
type Locator interface {
    Name() string
    Locate(ctx context.Context, w domain.Workload) (*domain.SourceLocation, error) // nil, nil = not found
}

// patcher
type Patcher interface {
    Supports(f domain.SourceFormat) bool
    Apply(repoDir string, loc domain.SourceLocation, rec domain.Recommendation) (changedFiles []string, err error)
}

// validation
type Validator interface {
    // Renders before/after and asserts only resources fields changed.
    Validate(ctx context.Context, repoDir string, loc domain.SourceLocation, rec domain.Recommendation) error
}

// explainer (optional)
type Explainer interface {
    PRBody(ctx context.Context, recs []domain.Recommendation) (string, error)
}

// PR provider
type PRProvider interface {
    FindOpen(ctx context.Context, repo, marker string) (*PR, error)
    OpenOrUpdate(ctx context.Context, req PRRequest) (*PR, error)
}
```

Locators run as a **chain** in priority order; the first non-nil result wins and records its
`Strategy`, so the PR body can say *how* the file was found.

---

## 6. Collector

### 6.1 Kubernetes inventory (`collector/kube`)
- `client-go` with the user's kubeconfig context; list Deployments, StatefulSets, DaemonSets,
  CronJobs, standalone Jobs (Jobs owned by a CronJob are its runs, not workloads), HPAs
  (`autoscaling/v2`), and Pods (for owner refs + JVM detection via env/args). GPU requests are
  counted from any `<vendor>/gpu` resource.
- Map HPA → target workload via `scaleTargetRef`.
- Autoscaler CRDs through the dynamic client (read-only): `verticalpodautoscalers.autoscaling.k8s.io`
  (`targetRef`, `updatePolicy.updateMode`, unset = `Auto`) and `scaledobjects.keda.sh`
  (`scaleTargetRef`, kind defaults to Deployment; trigger types; `min/maxReplicaCount`, defaults
  0/100). A CRD that is not installed means none. **No permission to list it (or no dynamic
  client) is a detection gap**: the workload is refused, never assumed unmanaged.
- Filter by namespace include/exclude, label selectors, and skip `kube-system`-style namespaces by default.

### 6.2 Prometheus (`collector/prom`)
Uses `net/http` + `encoding/json` (no `prometheus/client_golang` dependency). Default window 14d, step 5m.

| Signal | PromQL (per container) |
|---|---|
| CPU usage | `sum by (pod) (rate(container_cpu_usage_seconds_total{namespace=NS, container=C, pod=~POD_RE}[5m]))` |
| CPU p95 over window | `quantile_over_time(0.95, (<cpu usage query>)[14d:5m])` |
| Memory working set | `max by (pod) (container_memory_working_set_bytes{namespace=NS, container=C, pod=~POD_RE})` |
| Memory p99 | `quantile_over_time(0.99, (...)[14d:5m])` (instant samples, as the HPA model expects) |
| Memory max | `max(max by (pod) (max_over_time(container_memory_working_set_bytes{...}[14d])) unless on (pod) OTHER_14d)`: every raw sample, so a spike between 5m steps counts |
| OOM kills | `increase(kube_pod_container_status_restarts_total[14d])` joined with `kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}` |
| CPU throttling | `rate(container_cpu_cfs_throttled_periods_total[5m]) / rate(container_cpu_cfs_periods_total[5m])` |
| Data coverage | `count_over_time(...)` vs expected samples |

- **Pod ownership:** `POD_RE` is the controller's naming scheme (`<deploy>-<rs-hash>-<suffix>`, …), so
  pods of another owner can match it (a Job `api-db` for Deployment `api`, a DaemonSet
  `x-exporter` for Deployment `x`). Every per-pod expression is therefore `(… unless on (pod) OTHER)`,
  where `OTHER` is the pods matching `POD_RE` whose `kube_pod_owner` (kube-state-metrics) is not this
  workload (a Deployment's ReplicaSets `<name>-[a-z0-9]+`, a CronJob's Jobs `<name>-[0-9]+`, or the
  StatefulSet/DaemonSet/Job by name). Window-wide expressions use `OTHER_14d`, the same over
  `max_over_time(kube_pod_owner[14d])`. Without kube-state-metrics `OTHER` is empty: name matching
  alone, as before. GPU queries (report-only) still match by name.
- Aggregate across pods: take the **max of per-pod p95** (conservative) — not the average.
- **Batched per namespace** (`prom.Source.NamespaceUsage`): the same inner expressions, without
  the pod selector, grouped `by (pod, container)` for the whole namespace (13 queries per
  namespace: the 11 stats, `kube_pod_owner` over the window, and the GPU request). trikor then
  applies the pod pattern and the max or sum across pods in Go. Coverage stays one query per
  container: it needs the union of a workload's pods over time. The per-container queries drop
  another owner's pods step by step (`kube_pod_owner` at each step), which per-pod series over the
  window cannot rebuild, so a workload whose pod pattern matches a pod another controller owned
  in the window (`ownerMatch` mirrors `ownerSelector`; a test checks they agree) is read with the
  per-container queries; for every other workload the batch is exact. A namespace whose batch is
  too large (`prom.TooLarge`: an `execution` or `timeout` error, or a response over 32 MiB) falls
  back to per-container queries; any other error stops the run rather than multiplying it. A lab
  test compares both engines on every
  container (`go test -tags lab -run TestLiveBatchEqualsPerContainer ./internal/collector/prom/`).
- Queries run concurrently with a bounded worker pool (`errgroup` + semaphore); cache results per run.
- Optional `OpenCostSource` implementing `MetricsSource`/`PriceModel` for users already running OpenCost.

---

## 7. Pricing (`pricing`)
- Read node label `node.kubernetes.io/instance-type`, `topology.kubernetes.io/region`,
  and capacity type (spot/preemptible labels for GKE/EKS/Karpenter).
- v1: embedded JSON price tables for common GCP/AWS/Azure instance types (approximate static
  tables), split into $/core-h and $/GiB-h using a
  fixed CPU:memory cost ratio (same approach OpenCost uses).
- Workload unit cost = weighted average over the nodes its pods ran on.
- Savings = Σ containers (Δ CPU cores × core-h + Δ GiB × GiB-h) × replicas (avg, or HPA avg) × 730.
- Later: billing export (GCP BigQuery export / AWS CUR) for real negotiated prices.

---

## 8. Recommender (the core logic)

All parameters come from `Policy` (config) with these defaults:

```
window: 14d          minCoverage: 0.8         cpuPercentile: p95
cpuHeadroom: 15%     memHeadroom: 20%         maxReductionPerPR: 50%
minCPU: 10m          minMem: 32Mi             roundCPU: 5m   roundMem: 8Mi
```

**Per container:**

1. **Guards → skip** (with a reason):
   - `DataCoverage < minCoverage` → "not enough data".
   - Workload younger than window (`metadata.creationTimestamp`, `Policy.Now` set once per scan);
     skipped as "younger than the usage window". Unknown creation time disables the guard.
   - Explicit opt-out annotation `trikor.io/skip: "true"`.
2. **CPU request** = `max(minCPU, round(P95 × (1 + cpuHeadroom)))`.
   - No request set: left alone (skip `no requests set …`) unless `policy.missingRequests: propose`.
     Then the same formula proposes one, **requests only, no limit is added**. A limit-only container
     is never touched (Kubernetes uses the limit as the request). Cost and QoS use the pod's admitted
     values (`Container.PodRequests`, LimitRange defaults); a QoS change (`BestEffort → Burstable`)
     is set on `Recommendation.QoSChange` and shown first in the PR body; confidence ≤ medium.
   - If `CPUThrottlePct > 5%` → never reduce; propose raising the limit instead.
3. **Memory request** = `max(minMem, round(max(P99, MaxObserved) × (1 + memHeadroom)))`.
   - Memory is **never** set below max observed working set.
   - If `OOMKills > 0` in window → never reduce; propose `MaxObserved × 1.3` (an *increase* is a valid PR).
4. **Limits:**
   - Memory limit = memory request (guaranteed memory; avoids noisy-neighbour OOM), unless the user
     policy keeps a ratio.
   - CPU limit (`cpuLimits: keep-ratio`, default): raised with the request to keep the ratio, but
     **never lowered**. A CPU limit costs nothing (cost counts requests), and the observed peak is
     a 5-minute average that cannot show sub-second bursts fit under a lower limit.
     `match-request` sets limit = request only when the request covers the busiest 5 minutes × 1.25;
     otherwise the limit is kept (or not added). `remove` drops it, for teams that follow the
     "no CPU limits" practice. A throttled container's limit is raised above its peak.
5. **Step cap:** a single PR may reduce any value by at most `maxReductionPerPR`; larger cuts happen
   over successive PRs. This is the single most important trust feature.
6. **HPA interaction:** lowering requests raises utilization % and makes an HPA scale out
   sooner. For each utilization target (CPU with the policy percentile, memory with p95) the
   steady state is `ceil(total usage / (request × target))`; the HPA runs at the largest,
   clamped to `[min, max]`. Savings and unit totals use `current × oldReplicas` vs
   `proposed × newReplicas`; if savings net out to ≤ 0, skip with "HPA would scale out — no net
   saving". **Memory-target HPA** (or KEDA `memory` trigger): memory requests and limits are never
   reduced. HPAs on custom/external metrics only, and **KEDA ScaledObjects with external
   triggers** (anything but cpu/memory), are not modeled: replicas stay at the current count and
   the reason says so. KEDA is a confidence caveat naming the ScaledObject and its triggers.
6a. **VPA:** any `updateMode` other than `Off` (`Auto`, `Recreate`, `Initial`,
   `InPlaceOrRecreate`) rewrites requests, so the workload is skipped: trikor never fights a VPA.
   `Off` only recommends: no conflict, noted in the reasons. Detection gaps skip too (fail closed).
6b. **CronJobs and Jobs** are report-only: requests are computed (the cronjob profile
   accepts sparse data, coverage ≈ duty cycle) but no cost or unit totals are given (pods run
   only part of the window, so requests × replicas × 730 h would overstate it) and no PR is opened.
7. **JVM containers:** if `-Xmx`/`MaxRAMPercentage` is detected, memory changes are flagged
   Medium confidence and the PR notes that the heap flag may also need changing.
8. **Confidence:** High = coverage ≥ 0.95, no OOM/throttle, no HPA/JVM caveats; Medium = one
   caveat; Low = multiple caveats (Low is reported but never PR'd by default). Every caveat is
   named in `ConfidenceReasons` (e.g. `data coverage 90% (< 95%) for container "api"`).
   Skips keep **every** reason in `Rejections` (all containers lacking data, HPA and minimum
   together), not just the first.
9. **Noise filter:** skip changes saving < $5/month or < 10% change — not worth a reviewer's time.

### 8.1 Policy profiles

`policy` is the base; `policy.profiles.<name>` overlays it per workload. A workload gets its kind's
profile (`stateless`: Deployments, DaemonSets; `stateful`: StatefulSets; `cronjob`: CronJobs and
Jobs), then `jvm` if any container is a JVM, then `gpu` if any container requests a GPU; later
wins per field, and the applied names appear as a reason (`policy profile: stateful+jvm`).
`--min-saving` overrides every profile. A profile may set any policy field plus `reportOnly`
(compute and report, never open a PR; an overlay can add it, never lift it).

| profile | shipped defaults |
|---|---|
| stateless | the base policy |
| stateful | memHeadroom 0.30, maxReductionPerPR 0.25, minCoverage 0.90 |
| cronjob | reportOnly (always), minCoverage 0.02 |
| jvm | memHeadroom 0.30, maxReductionPerPR 0.25 |
| gpu | reportOnly (default; may be set false) |

Every rule appends a deterministic line to `Reasons`, e.g.
`"memory: p99 412Mi, max 455Mi, +20% headroom → 546Mi (was 2Gi)"`. These lines are the PR
body's source of truth; the LLM only rephrases and summarizes them.

### 8.2 CI guardrail: `trikor check` (`guard`)

`check` runs in CI on a change to plain manifests. It needs no cluster, no Prometheus and no
network, and is deterministic: the same files and config give the same result.

**Inputs.** Three modes:
- `--base <ref>`: the files under the given paths that changed since the **merge base** of
  `<ref>` and `HEAD`, including uncommitted and untracked ones (`gitops.ChangedSince`, read-only
  on the user's checkout). Commits that landed on the base branch later don't count. CI must
  fetch enough history to find the merge base.
- `--before <file|dir>`: compare two sets of files. For Helm/Kustomize, render the base and
  the head (`helm template`, `kustomize build`) and pass both.
- Neither: snapshot. Every workload gets the rules, and nothing counts as an increase.

Files are discovered with the search locator's rules (`search.Walk` / `IsManifest` /
`InManifestDir`): YAML only, no kustomization files, no hidden, `templates` or `charts`
directories. A file that isn't plain YAML, or a workload document with no container image
(a kustomize patch), is listed as **not checked** with the reason. It is never guessed at.

**Model.**
- **Kinds:** Deployment, StatefulSet, ReplicaSet and Pod are priced at `spec.replicas`
  (default 1).
- **HPA:** an HPA in the same files sets the count to its `minReplicas`, with a note giving the
  max.
- **DaemonSet:** priced on `check.daemonSetNodes` nodes (default 1).
- **CronJob / Job:** rules apply but there's no cost and no unit totals (§8 rule 6b).
- **Requests:** an unset request takes the limit's value, as Kubernetes defaulting does.
- **Matching across sides:** by kind/namespace/name. A name declared in several files on one
  side (one manifest per environment) is matched per file, so moving a workload to another
  file isn't a change.
- **Cost:** `recommender.MonthlyRequestCost` (the recommender's own formula: requests ×
  replicas × 730 h × unit price), rounded to cents.

**Prices** (static): `check.pricing` rates; else `check.pricing.instanceType` from the embedded
tables (an unknown type fails closed); else the embedded GCP default family. The source is in
every output.

**Rules** (severity `error|warn|off` in `check.rules`; findings carry file:line):

| rule | default | fires when |
|---|---|---|
| `cost-increase` | warn | a workload's requested-resource cost rises |
| `budget-exceeded` | error | the change's **net** cost change > `check.maxMonthlyIncrease` (unset = no budget) |
| `workload-budget-exceeded` | error | one workload's cost change > `check.maxWorkloadMonthlyIncrease` |
| `missing-requests` | error | a container has no CPU or no memory request |
| `missing-memory-limit` | warn | a container has no memory limit |
| `missing-cpu-limit` | off | a container has no CPU limit |
| `invalid-resources` | error | a quantity doesn't parse |

In diff mode the rules apply only to added or changed workloads: legacy debt elsewhere does not
block an unrelated PR, but touching a workload means fixing it. Removed workloads count toward
the net change and get no findings.

**Output.**
- `-o table` (default).
- `-o json`: `trikor.check/v1`, golden `test/golden/schema/check-v1.json`. Same compatibility
  rules as recommendations/v1.
- `-o md`: for `$GITHUB_STEP_SUMMARY` or a PR comment.
- `-o github`: GitHub Actions `::error file=…,line=…::` annotations, then the table.

**Exit codes.**
- 0: pass.
- 1: policy failure (an error finding; with `--fail-on warn`, any finding; `--fail-on none`
  never fails).
- 2: the check could not run (bad flag, config or ref, unreadable path).

```yaml
# .github/workflows/trikor.yaml
on: pull_request
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
        with: {fetch-depth: 0}            # the merge base must be reachable
      # install trikor first (release binary, or go install …/cmd/trikor@<version>)
      - run: trikor check --base origin/${{ github.base_ref }} deploy/ -o github
```

```yaml
# .gitlab-ci.yml
trikor-check:
  rules: [{if: $CI_PIPELINE_SOURCE == "merge_request_event"}]
  variables: {GIT_DEPTH: 0}
  script:                            # image with trikor and git installed
    - git fetch origin $CI_MERGE_REQUEST_TARGET_BRANCH_NAME
    - trikor check --base origin/$CI_MERGE_REQUEST_TARGET_BRANCH_NAME deploy/ -o json > trikor-check.json
  artifacts: {when: always, paths: [trikor-check.json]}
```

---

## 9. Locator (workload → Git file) — the moat

Chain, in order:

1. **ArgoCD** (`locator/argocd`): read `Application` CRs (`argoproj.io/v1alpha1`) using the
   dynamic client. Match the workload via the `argocd.argoproj.io/instance` label or the app's
   `status.resources`. Gives `spec.source.repoURL`, `path`, `targetRevision`, `helm.valueFiles`,
   or `kustomize` — an exact mapping. Support `spec.sources` (multi-source apps).
2. **Flux** (`locator/flux`): `Kustomization` / `HelmRelease` + `GitRepository` CRs, matched by
   `kustomize.toolkit.fluxcd.io/name` / `helm.toolkit.fluxcd.io/name` labels. A HelmRelease whose
   chart is in this repo is resolved by probe-render (as Helm labels). When the chart is remote
   (OCI, Helm repository, `chartRef`, `chart.spec.url`) or inline `spec.values` override the key,
   the resources live in the HelmRelease's own file, found under the path of the Flux
   Kustomization that applied it. Without a render, a `<container>.resources` block under
   `spec.values` is used only if its key is the container's name, its values equal what the
   cluster runs, and exactly one block qualifies; otherwise the workload is refused. Top-level
   `spec.values.resources` (keyed by no container) is refused. No chart is downloaded.
3. **Helm labels** (`locator/helmlabels`): `meta.helm.sh/release-name`,
   `app.kubernetes.io/instance`, `helm.sh/chart` → search the configured repo for a values file
   referencing that release.
4. **Search** (`locator/search`): walk repo YAML, match `kind` + `metadata.name` (+ namespace).
   Used for raw-manifest repos.

If no strategy matches → workload is reported but not PR'd ("owner not found in Git").

Priority: ArgoCD + Kustomize + raw manifests first, Helm values second. ApplicationSets
(resolve generated Applications via their CRs, not the generator), Helmfile, and umbrella charts
are reported as "unsupported" with a clear message until the corpus shows which to add next.

### 9.1 Finding the right Helm values key (probe-render)
Charts name resource keys differently (`resources`, `api.resources`, `deployment.resources`,
`containers[0].resources`). Do not guess — verify:

1. Collect candidate paths: common conventions + any `.Values.<path>.resources` references parsed
   from the chart's templates.
2. For each candidate, render the chart with a **sentinel value** (e.g. `cpu: 777m`) at that path.
   trikor shells out to the user's `helm template` binary (`exec.Command`) behind a `Renderer`
   interface — avoids Helm SDK pain with chart dependencies and custom functions. Swap to the
   in-process SDK later without touching callers.
3. The candidate whose render puts `777m` into the target container's resources is the correct key.
4. Cache the mapping per chart+version.

### 9.2 Patching
- Use `sigs.k8s.io/kustomize/kyaml` (`yaml.RNode`) for all edits — it preserves comments, key
  order, and formatting, producing minimal diffs.
- **Helm:** edit the most specific values file in `valueFiles` (env overlay before base) that
  sets the key. `{}` and null are placeholders, not settings. When no file sets it, add the key to
  the highest-precedence values file (the last `valueFiles` entry, else the chart's `values.yaml`)
  with `yamledit.InsertResources`. It only adds lines (and expands an empty `{}`), keeps the file's
  indentation and line endings, and refuses scalars, null, sequences, non-empty flow mappings,
  anchors, aliases and merge keys on the path. Only a deterministic render can validate it (§9.3).
- **Kustomize:** if the overlay already patches the container, edit that patch; otherwise add a
  strategic-merge patch file in the overlay and register it in `kustomization.yaml` — never
  edit a shared base used by other environments.
- **Manifest:** edit the container's `resources` in place.

### 9.3 Validation (`validate`) — mandatory before any PR
1. Snapshot before & after: Kustomize via `kubectl kustomize` (local only, no cluster), plain
   manifests as parsed YAML, Helm as the values file **plus a full `helm template` render**
   (`SourceLocation.Chart`), taken twice to detect charts whose output changes per render
   (random passwords, checksum annotations). It renders with `--skip-tests` (test hooks are never
   deployed and are often named with `randAlphaNum`) and `--namespace` = `ChartRef.Namespace`, the
   release namespace: ArgoCD's `spec.destination.namespace`, Helm's `meta.helm.sh/release-namespace`,
   else the workload's namespace. Without it, charts that template `{{ .Release.Namespace }}`
   render into `default` and the target is not found. A non-deterministic render falls back to the
   values-level check, and then a newly added key is refused.
2. Diff the snapshots; **fail if anything other than the target containers' `resources`
   changed** (in the values file and, with a render, in every rendered object, so a key shared
   by two workloads is caught), and refuse if the current values don't match the cluster (drift).
3. Golden-file tests in CI for each patcher. (No schema check of rendered output yet.)

---

## 10. PR flow (`gitops` + `provider`)

- Clone with the `git` CLI (shallow, temp dir; the user's checkout is never touched), branch
  `trikor/<namespace>-<app>-<short-hash>`.
- **Batching:** one PR per Git file / ArgoCD app (configurable: per workload, per namespace).
- **Dedupe:** PR body contains a hidden marker `<!-- trikor:id=<hash of workload+file> -->`.
  If an open PR with that marker exists → update it instead of opening a new one.
- PR title: `trikor: rightsize checkout (prod) — requested-resource cost change ~-$412/mo`
  (increases: `— reliability fix (requested-resource cost change ~+$3.00/mo)`). Never "save":
  lower requests change the bill only when nodes are removed.
- PR body (template, LLM optional). Three figures are kept apart:
  1. **Requested-resource change** in units (`-1.00 CPU cores, -1.59 GiB memory`: requests ×
     expected replicas, from `CPURequestChangeMilli`/`MemRequestChangeBytes`).
  2. **Estimated requested-resource cost change** (`-$24.82/month`, labelled an estimate).
  3. **Reclaimable / verified infrastructure savings: unavailable (no billing data).**
  - Proposed changes table: requests/limits before→after, confidence.
  - Observed usage table: CPU p50/p95/p99/peak, memory p50/p99/peak, throttled %, OOM restarts,
    coverage, headroom (policy margins).
  - "Why" section: confidence reasons, then the deterministic `Reasons`.
  - Pricing assumptions: price source, per-workload node blend or cluster blend (rates shown),
    unpriced instance types, and the cost basis (requests × replicas × 730 h × unit price).
  - Risk & rollback: "Revert this PR; ArgoCD will resync."
  - How the file was found (`Strategy`).
  - Last: the hidden **baseline** `<!-- trikor.baseline/v1 {json} -->`: per container the values
    before and the expected values, plus the usage evidence. It is appended after any LLM
    rewrite, so it is always there, and it is read back by `trikor verify` (§10.1). The JSON is
    HTML-escaped and can't close the comment early. `pr --body-dir DIR` saves each body,
    in a dry run too.
- Labels: `trikor`, `cost-optimization`, confidence label (rollback PRs: `trikor`, `rollback`).
- Token: GitHub fine-grained PAT or GitHub App (later) with `contents:write`, `pull_requests:write`
  on selected repos only.

### 10.1 After the merge: `trikor verify` (`verify`)

`verify` checks a PR's claim against the live cluster. It reads the cluster and Prometheus only,
and it is stateless: the claim is the PR body's baseline (`--baseline pr.md`, `-`, or bare JSON;
e.g. `gh pr view 42 --json body -q .body`).

- **Refusals (exit 2).**
  - A body without the marker, or with several markers.
  - A baseline from another cluster than `--context`. The context allowlist still applies.
  - A baseline recorded less than a minute ago.
- **Window.** `--window` (default **24h**, not the config's pre-change window), cut to the time
  since the baseline was recorded. trikor can't see when the change synced, so the report says
  to keep the window inside the time since the rollout.
- **Statuses**, one per workload:

| status | when |
|---|---|
| `verified` | live requests/limits = the PR's expected values, coverage ≥ the profile's `minCoverage`, no regression |
| `regressed` | live = expected and an error rule fired (counts even with low coverage: an OOM kill is a fact) |
| `not-deployed` | live = the values before (not merged or not synced) |
| `drifted` | live matches neither (edited since, or partly rolled out); nothing is judged |
| `missing` | the workload is not in the cluster |
| `insufficient-data` | deployed, no regression, but coverage below `minCoverage` (fail closed: not a pass) |

- **Rules** (errors are regressions, warnings are risks):

| rule | severity | fires when |
|---|---|---|
| `oom-kill` | error | any restart in the window ended OOMKilled |
| `cpu-throttling` | error | throttled fraction > the profile's `throttleThreshold` and higher than before |
| `restarts` | warn | non-OOM restarts per day > 2× the rate before |
| `memory-above-request` | warn | memory peak > the new memory request |
| `memory-near-limit` | warn | memory peak ≥ 90% of the new memory limit |
| `cpu-above-request` | warn | CPU p95 > the new CPU request |

- **Honest math.** `requested_resources` holds the expected and the live request change, both
  at the **live** replica count (HPA replica changes aren't the PR's doing). It also holds the
  estimated monthly saving of the live change (`recommender.MonthlyRequestCost` at today's node
  prices, `kind: estimate`) next to the PR's recorded estimate. `reclaimable_infrastructure` and
  `verified_billing` stay `available: false` (no billing data).
- **Rollback.**
  - A regressed workload gets a suggested rollback: revert the PR, or restore the listed before
    values.
  - `--rollback --repo R` prepares a rollback PR through the normal locate → patch → validate
    flow, as a dry run unless `--create-pr`.
  - The rollback group has its own id and a `trikor/rollback-…` branch, so it never touches the
    merged PR's branch. Its title is "roll back rightsizing of …".
  - The values come from the baseline. trikor never changes the cluster.
- **Output.** `-o table|md|json`; the JSON is `trikor.verification/v1`, golden
  `test/golden/schema/verification-v1.json`.
- **Exit codes.** 0 verified, 1 regressed, 2 could not run, 3 inconclusive (not deployed,
  drifted, missing, insufficient data).

---

## 11. Explainer (`explain`) — optional, off by default
- Input: JSON of `[]Recommendation` (numbers + reasons). Output: PR summary paragraph and a
  plain-English risk note.
- Calls the Anthropic Messages API with `net/http` (no SDK), model configurable,
  user brings their own API key (`ANTHROPIC_API_KEY`).
- Prompt rule: "Do not introduce any number not present in the input." Post-check: every number
  in the output must exist in the input JSON, otherwise fall back to the deterministic template.
- `--redact` option replaces namespaces/workload names before sending.

---

## 12. MCP server (`mcpserver`)
A stdlib JSON-RPC 2.0 server (no MCP SDK; newline-delimited messages on stdio), started with
`trikor mcp`. The tools sit behind interfaces, so the official SDK can replace the transport later.

| Tool | Description | Writes? |
|---|---|---|
| `scan_cluster` | Inventory + waste summary per namespace | No |
| `list_recommendations` | Recommendations with filters (namespace, min saving, confidence) | No |
| `explain_workload` | Usage stats + reasons for one workload | No |
| `savings_summary` | Totals by namespace / team label | No |
| `check_manifests` | `trikor check` on manifests in `--check-dir` (no cluster) → `trikor.check/v1` | No |
| `verify_pr` | `trikor verify` of a PR body against the `--context` cluster → `trikor.verification/v1` (rollback values suggested, never applied) | No |
| `create_rightsizing_pr` | Opens PRs for selected recommendations | Yes — only if started with `--allow-pr` |

`check_manifests` and `verify_pr` run the CLI's own code (`checkDoc`, `verifyDoc`), so a tool
call and the command give the same document and the same numbers. The model reads structured
output and never computes a figure.
- **`check_manifests` file access.** Every file is read through an `os.Root` opened on
  `--check-dir` (default: the server's working directory). Absolute paths, `..`, and symlinks
  that leave it are refused. A `base_ref` that starts with `-` is refused, so it can't become a
  git option. A failing check is data (`result: fail`), not a tool error.
- **`verify_pr` scope.** It takes the PR body as text (≤ 1 MiB) and reads only the server's
  `--context`; the model can't pass a context. It has no rollback option and never reaches the
  PR opener, even with `--allow-pr`.

Usage: `claude mcp add trikor -- trikor mcp --context dev` →
"find my top 5 wasteful deployments and open PRs for the high-confidence ones."

---

## 13. CLI

```
trikor scan        [--context] [--namespace] [--window 14d]       # waste table
trikor recommend   [--min-saving 5] [--confidence high] [-o table|json|json-v1|md]
trikor pr          --repo github.com/org/gitops [--create-pr]     # dry-run by default: prints diffs
trikor report      -o html > report.html                          # shareable waste audit
trikor check       [--base origin/main | --before base/] [path...] [-o table|json|md|github] [--fail-on error|warn|none]
                                                                  # CI guardrail, no cluster (§8.2); exit 0/1/2
trikor verify      --baseline pr.md --context X [--window 24h] [-o table|json|md] [--rollback --repo R [--create-pr]]
                                                                  # after the merge (§10.1); exit 0/1/2/3
trikor mcp         [--allow-pr]
trikor version
```

### Machine-readable output (`internal/schema`)

`-o json` is the legacy list of raw recommendations (kept for compatibility; `[]` when empty).
`-o json-v1` is the versioned document `trikor.recommendations/v1` (golden:
`test/golden/schema/recommendations-v1.json`). Each container has a `receipt` (additive in v0.4):
window and coverage, then for each request `basis`, `observed`, `headroom`, `target` (the formula),
`proposed` and `guards` (`max_reduction_per_pr`, `min_change`, `min_value`, `throttled_no_reduction`,
`oom_never_reduced`, `hpa_memory_no_reduction`), and for each limit `rule`, `outcome`
(none|kept|raised|lowered|added|removed), `proposed` and `guards`. Every value comes from
`internal/recommender`. Also: `assumptions` (pricing source, cluster rates,
per-workload blend, unpriced types; policy percentile/headroom/step cap/coverage), `savings`
(`requested_resource_cost` with `kind: estimate` and its basis, total request change in
millicores/bytes, `reclaimable_infrastructure` and `verified_billing` with `available: false`
and the reason), `counts`, and per workload `rejections`, `confidence_reasons`, current/proposed
in millicores/bytes, and observed usage (p50/p95/p99/max, coverage, OOM restarts, restarts,
throttled fraction). Within v1 fields are only added; lists are never `null`. The schema only
reshapes recommender numbers (totals are sums).

### Config `.trikor.yaml`

```yaml
prometheus:
  url: http://localhost:9090
  selector: ""               # label matchers added to every query (prom.WithSelector), e.g. cluster="prod-1"
  tenant: ""                 # X-Scope-OrgID; credentials only from TRIKOR_PROMETHEUS_TOKEN / _USERNAME + _PASSWORD
window: 14d
namespaces:
  exclude: [kube-system, monitoring]
policy:
  cpuPercentile: 95
  cpuHeadroom: 0.15
  memHeadroom: 0.20
  maxReductionPerPR: 0.5
  cpuLimits: keep-ratio      # keep-ratio | remove | match-request
  minMonthlySaving: 5
  minChangePct: 0.10         # smaller reductions are noise
  throttleThreshold: 0.05    # above this CPU is never reduced
  minCPU: 10m
  roundCPU: 5m
  minMemory: 32Mi
  roundMemory: 8Mi
  profiles:                  # §8.1; only the fields set here change
    stateful: {memHeadroom: 0.30, maxReductionPerPR: 0.25, minCoverage: 0.90}
    jvm: {memHeadroom: 0.30}
    gpu: {reportOnly: true}  # cronjob is always report-only
git:
  provider: github
  repo: github.com/me/gitops-demo
  batch: per-file
explain:
  enabled: false
  redact: true
costAllocation:               # group waste and savings by team (report/scan --group-by,
  labels: [team]              #   MCP savings_summary group_by, trikor_workload_allocation)
  namespaceFallback: true     # workload label first, else the namespace's; max 10 keys
helm:
  pullRemoteCharts: false     # opt-in: `helm pull` ArgoCD/Flux remote charts (exact versions, https/oci)
consolidation:                # node-consolidation estimate in recommend/pr (internal/consolidate)
  enabled: true               # lists every node and scheduled pod (read-only); unavailable if denied
  utilizationThreshold: 0.5   # candidate when requests < this share of allocatable (1 = Karpenter)
  skipNodesWithSystemPods: true    # kube-system pods without a PDB keep their node (CA default)
  skipNodesWithLocalStorage: true  # emptyDir/hostPath pods keep their node (CA default)
check:                       # trikor check (§8.2); no cluster needed
  failOn: error              # error | warn | none
  maxMonthlyIncrease: 50     # USD/month, net for the whole change; unset = no budget
  maxWorkloadMonthlyIncrease: 20
  daemonSetNodes: 1          # nodes a DaemonSet is priced on
  pricing:                   # both rates, or instanceType, or neither (GCP default family)
    cpuCoreHour: 0.0316
    memGiBHour: 0.0042
  rules:                     # error | warn | off
    costIncrease: warn
    missingRequests: error
    missingMemoryLimit: warn
    missingCPULimit: off
```

---

## 14. Security posture (a selling point — document it)
- `charts/trikor/templates/rbac.yaml` and `deploy/rbac/readonly-clusterrole.yaml` (same rules): `get/list/watch` on workloads (incl. CronJobs/Jobs), pods,
  HPAs, VPAs (`autoscaling.k8s.io`), KEDA ScaledObjects (`keda.sh`), nodes, PodDisruptionBudgets (`policy`),
  PersistentVolumes and PersistentVolumeClaims (the node estimate keeps a node whose pod's volume is pinned to it), ArgoCD/Flux CRs.
  **No secrets, no write verbs.** Missing VPA/KEDA permission refuses workloads (fail closed).
- No telemetry by default; no data leaves the machine except PRs to the user's Git host and
  (opt-in) LLM calls. `helm.pullRemoteCharts` (opt-in) adds `helm pull` of the remote charts that
  ArgoCD Applications and Flux HelmReleases (OCIRepository, HelmRepository) name: exact versions from https/oci repositories, inputs validated, no
  credentials, a temp cache removed on exit. `trikor serve` exposes results only on its own `/metrics` listener.
- In a pod, trikor uses its service account only through the reserved context `in-cluster`, which
  must be listed in `kube.allowedContexts` and passed explicitly; `--kubeconfig` with it is refused.
  The chart always generates `allowedContexts: [in-cluster]` and runs non-root with a read-only
  root filesystem and no capabilities.
- `govulncheck` in CI (`make vuln`). Releases are signed keylessly with cosign (GitHub OIDC,
  Sigstore): `checksums.txt` (covering every archive), the image and the chart, each by digest.
  The image also carries BuildKit provenance and an SBOM attestation. Homebrew cask in
  `trikorai/homebrew-tap`, written by GoReleaser with a tap-only token.

---

## 15. Engineering setup

- **Go version:** latest stable; modules; `golangci-lint` (errcheck, govet, staticcheck, revive).
- **Tests:**
  - Unit: recommender is pure functions → table-driven tests for every rule.
  - Fixtures: recorded Prometheus JSON responses; sample GitOps repos (Helm, Kustomize, raw).
  - Golden files for every patcher (input file + rec → expected output byte-for-byte).
  - E2E (`make e2e`, `test/e2e/run.sh`): kind + Online Boutique + kube-prometheus-stack;
    read-only cluster, `pr` runs as a dry run against the local lab repo.
  - **Real-world corpus (from week 5):** 15–20 messy public GitOps repos (umbrella charts, ArgoCD
    ApplicationSets, Helmfile, Kustomize JSON6902 patches, homelab ArgoCD repos). A `make corpus`
    job runs locator + patcher + validate against each with synthetic recommendations and reports
    pass / unsupported / broken. Target before launch: zero "broken", clear message for "unsupported".
  - GPU report is tested with recorded DCGM metric fixtures — no paid GPU nodes until v0.2.
- **CI:** GitHub Actions — lint, test, `govulncheck`, build; on tags, GoReleaser publishes
  binaries, checksums and Homebrew tap, while the release workflow builds and signs the
  multi-arch container image and OCI Helm chart (keyless `cosign`).
- **CLAUDE.md rules for AI-assisted development:**
  - Build one package at a time; write tests first; never touch `domain` types without asking.
  - No new dependencies without justification.
  - Every exported function has a test; recommender changes require a new table-test case.
  - Explain any non-obvious Go idiom in the PR description (learning loop).

---

## 16. Build order (maps to the 12-week plan)

| Week | Packages | Demo |
|---|---|---|
| 1 | lab setup, `domain`, `config`, `cli` skeleton | `trikor version` |
| 2 | `collector/kube`, `collector/prom`, `pricing` (GCP table) | `trikor scan` waste table |
| 3–4 | `recommender` + full table tests | `trikor recommend -o md` |
| 5 | `locator/argocd`, `locator/search`, `patcher/manifest` | dry-run diffs for raw manifests |
| 6 | `patcher/helm` (probe-render), `patcher/kustomize`, `validate`, `gitops`, `provider/github` | real PR on Online Boutique repo |
| 7 | `explain` | AI-written PR bodies |
| 8 | `mcpserver` | Claude Code opens PRs via MCP |
| 9 | `report` (HTML), GPU idle detection (DCGM, report-only), `locator/flux`, `locator/helmlabels` | shareable audit report incl. idle-GPU cost |
| 10 | GoReleaser, brew, Helm chart (CronJob mode), docs, demo video | 5-minute install |
| 11–12 | Launch | Show HN, r/kubernetes, blog post |

---

## 17. GPU track (designed in from day 1, shipped in steps)

- **Shipped (report-only):** if DCGM exporter is present, detect **idle and underused GPUs**
  (`IdleHoursPct`, low `UtilP95Pct`, low memory use) and show their monthly cost in `scan`/`report`.
  No PRs. Cheap to build, strong launch headline.
- **Next:** GPU recommendations as PRs:
  - Workloads with low util + low memory → propose time-slicing / MIG profile or a smaller GPU type
    (node selector / node pool change in Helm values or Terraform).
  - Idle inference deployments → propose scale-to-zero (KEDA) or off-hours schedules.
  - Batch/training jobs → propose spot/preemptible node pools with checkpointing note.
- **v0.3:** LLM inference cost: tokens/sec per GPU, model-size vs GPU-memory fit, and
  API-token spend (OpenAI/Anthropic usage exports) for routing recommendations.
- Lab: one GCP T4 spot node in a GKE node pool, scaled to zero when not testing; vLLM or
  Ollama serving a small model + DCGM exporter.

---

## 18. Phase 2 preview (don't build yet)

- **In-cluster agent:** `controller-runtime` operator; CRD `RightsizePolicy` (namespaces,
  schedule, thresholds, target repo); continuous collection into a local store so it no longer
  depends on Prometheus retention; scheduled PRs.
- **SaaS (paid tier):** agent pushes aggregated recommendations (not raw metrics) to a Go API;
  Postgres for orgs/policies, ClickHouse for usage history; Next.js dashboard; multi-cluster
  savings tracking ("PR merged → savings realized" — the metric that sells renewals);
  Slack/Jira integration; SSO; approvals.
- **Expansion:** GPU/inference rightsizing, cross-AZ traffic cost, node-pool/instance-type
  recommendations via Terraform PRs, p99-latency-aware guardrails.

// Package domain holds trikor's core types. It must not import any other internal package.
package domain

import (
	"fmt"
	"time"
)

// WorkloadKind is the Kubernetes kind of a rightsizable workload.
type WorkloadKind string

// Supported workload kinds.
const (
	Deployment  WorkloadKind = "Deployment"
	StatefulSet WorkloadKind = "StatefulSet"
	DaemonSet   WorkloadKind = "DaemonSet"
	CronJob     WorkloadKind = "CronJob" // report-only in v0.1
	Job         WorkloadKind = "Job"     // report-only in v0.1 (Jobs owned by a CronJob are not listed)
)

// WorkloadRef uniquely identifies a workload across clusters.
type WorkloadRef struct {
	Cluster   string
	Namespace string
	Kind      WorkloadKind
	Name      string
}

// String renders the ref as "cluster/namespace/Kind/name" for logs and error messages.
func (r WorkloadRef) String() string {
	return fmt.Sprintf("%s/%s/%s/%s", r.Cluster, r.Namespace, r.Kind, r.Name)
}

// Resources holds container requests and limits. A zero value means "unset".
type Resources struct {
	CPURequestMilli int64
	CPULimitMilli   int64
	MemRequestBytes int64
	MemLimitBytes   int64
}

// Container is one container of a workload with its current resources.
type Container struct {
	Name    string
	Image   string
	Current Resources
	IsJVM   bool  // detected from image/env (-Xmx, JAVA_TOOL_OPTIONS) → special handling
	GPUs    int64 // requested accelerators (nvidia.com/gpu, amd.com/gpu, …); selects the gpu profile
	// PodRequests are the resources as admitted on a running pod (LimitRange defaults applied);
	// zero if unknown. Read only when policy.missingRequests is propose.
	PodRequests Resources
}

// VPAInfo is a VerticalPodAutoscaler targeting a workload. Any updateMode other than "Off"
// lets the VPA rewrite requests, so trikor never proposes changes for such a workload.
type VPAInfo struct {
	Name       string
	UpdateMode string // Off | Initial | Recreate | Auto | InPlaceOrRecreate (unset = Auto)
}

// KEDAInfo is a KEDA ScaledObject targeting a workload. KEDA drives an HPA; triggers other
// than cpu/memory scale on external metrics, which trikor does not model.
type KEDAInfo struct {
	Name        string
	Triggers    []string // trigger types, e.g. ["cpu", "prometheus"]
	MinReplicas int32
	MaxReplicas int32
}

// HPAInfo describes the HorizontalPodAutoscaler targeting a workload, if any.
type HPAInfo struct {
	Enabled      bool
	MinReplicas  int32
	MaxReplicas  int32
	CPUTargetPct *int32 // nil if HPA is not CPU-based
	MemTargetPct *int32
}

// Workload is a cluster workload as seen by the collector.
type Workload struct {
	Ref        WorkloadRef
	Replicas   int32
	Containers []Container
	HPA        HPAInfo
	VPA        *VPAInfo  // nil if none
	KEDA       *KEDAInfo // nil if none
	// DetectionGaps lists autoscaler lookups that could not be done (e.g. no permission to list
	// VPAs). Unknown is not "absent": the recommender fails closed on any gap.
	DetectionGaps []string
	Labels        map[string]string
	Annotations   map[string]string
	// CreatedAt is the workload object's metadata.creationTimestamp. Zero means unknown
	// (only in hand-built workloads; the API server always sets it).
	CreatedAt time.Time
}

// UsageStats summarises one container's usage over a window.
type UsageStats struct {
	Window         time.Duration
	DataCoverage   float64 // 0..1 fraction of window with samples
	CPUP50Milli    int64
	CPUP95Milli    int64
	CPUP99Milli    int64
	CPUMaxMilli    int64
	MemP50Bytes    int64
	MemP95Bytes    int64
	MemP99Bytes    int64
	MemMaxBytes    int64
	OOMKills       int
	Restarts       int
	CPUThrottlePct float64   // throttled periods / total periods
	GPU            *GPUStats // nil if container requests no GPU
}

// GPUStats is filled from NVIDIA DCGM exporter metrics. Report-only in v0.1.
type GPUStats struct {
	Requested     int64   // nvidia.com/gpu count
	UtilP95Pct    float64 // DCGM_FI_DEV_GPU_UTIL
	MemUsedP99MiB int64   // DCGM_FI_DEV_FB_USED
	MemTotalMiB   int64
	IdleHoursPct  float64 // fraction of window with util < 5%
}

// Confidence is how much the recommender trusts a recommendation.
type Confidence string

// Confidence levels.
const (
	High   Confidence = "high"
	Medium Confidence = "medium"
	Low    Confidence = "low"
)

// SkipReason explains why a workload got no recommendation.
type SkipReason string

// ContainerRec is the proposed change for one container.
type ContainerRec struct {
	Container string
	Current   Resources
	Proposed  Resources
	Usage     UsageStats
	Reasons   []string // human-readable, deterministic "why" lines
	Receipt   *Receipt // how each value was reached; nil when not computed
}

// Receipt records how the recommender reached each proposed value: its input, the formula's
// target, and every guard that changed it. All values come from the recommender's own math.
type Receipt struct {
	CPURequest ValueReceipt // millicores
	MemRequest ValueReceipt // bytes
	CPULimit   LimitReceipt
	MemLimit   LimitReceipt
}

// ValueReceipt is one request's derivation: Observed (per Basis) × (1+Headroom), rounded, is
// Target; Guards (e.g. max_reduction_per_pr, oom_never_reduced) explain any gap to Proposed.
type ValueReceipt struct {
	Basis    string // "p95", "max(p99, peak)", "oom: peak × 1.3", "no current request", …
	Observed int64
	Headroom float64
	Target   int64
	Proposed int64
	Guards   []string
}

// LimitReceipt is one limit's rule (policy) and outcome: none, kept, raised, lowered, added, removed.
type LimitReceipt struct {
	Rule     string
	Outcome  string
	Proposed int64
	Guards   []string // e.g. max_reduction_per_pr when the cap stopped it short of the rule
}

// Recommendation is the recommender's output for one workload.
type Recommendation struct {
	Workload       WorkloadRef
	Containers     []ContainerRec
	MonthlySavings float64 // USD, positive = saving
	Confidence     Confidence
	// ConfidenceReasons names every caveat that lowered Confidence; empty when High.
	ConfidenceReasons []string
	Skipped           bool
	SkipReason        SkipReason // the first of Rejections (kept for compatibility)
	Rejections        []string   // every reason the workload was skipped
	// Total requested-resource change across replicas (proposed × expected replicas −
	// current × current replicas, the same model as MonthlySavings); negative = less requested.
	CPURequestChangeMilli int64
	MemRequestChangeBytes int64
	// ReportOnly, when set, says why no PR is opened for this recommendation (CronJob/Job in
	// v0.1, or a report-only policy profile such as gpu). It is still shown in reports.
	ReportOnly string
	// QoSChange names a change of the pod's QoS class, e.g. "BestEffort → Burstable" when
	// requests are proposed for containers that had none; "" when the class does not change.
	QoSChange string
	// Allocation holds the cost-allocation labels (config costAllocation.labels) for this
	// workload: the workload's own label, else its namespace's label, else absent. Only the
	// configured keys are copied, so outputs stay small and label cardinality stays bounded.
	Allocation map[string]string
}

// Consolidation estimates whether proposed requests let whole nodes go: a node counts as
// freeable when all its movable pods fit on the other nodes of its pool. It never says a
// node WILL be removed: that is the autoscaler's decision.
type Consolidation struct {
	Available   bool
	Reason      string // why unavailable ("" when available)
	Pools       []PoolConsolidation
	Assumptions []string // constraints not modeled: affinity, topology spread, PDBs, local storage
}

// PoolConsolidation is one node pool's estimate. Only FreeableAfter − FreeableBefore is credited
// to a change: nodes already freeable today are kept by something the model cannot see.
type PoolConsolidation struct {
	Pool           string // karpenter.sh/nodepool, gke-nodepool, eks nodegroup, agentpool, else instance type
	Nodes          int
	FreeableBefore int      // with today's requests
	FreeableAfter  int      // with the proposed requests
	FreedNodes     []string // names: freeable after the change but not before
	MonthlyNodeUSD float64  // list price of the freed nodes; 0 when Priced is false
	Priced         bool
}

// SourceFormat is the kind of file that owns a workload's resources.
type SourceFormat string

// Supported source formats.
const (
	HelmValues SourceFormat = "helm-values"
	Kustomize  SourceFormat = "kustomize"
	Manifest   SourceFormat = "manifest"
	// HelmValuesInline: Helm values in a YAML block string inside a manifest (ArgoCD
	// `helm.values: |`); YAMLPaths are relative to that string, Chart.Inline says where it is.
	HelmValuesInline SourceFormat = "helm-values-inline"
)

// SourceLocation is where in Git a workload's resources are defined.
type SourceLocation struct {
	RepoURL   string
	Revision  string
	FilePath  string
	Format    SourceFormat
	YAMLPaths map[string]string // container name → YAML path, e.g. "api.resources"
	Strategy  string            // "argocd", "flux", "helm-labels", "search"
	// Chart says how to render the Helm chart behind a HelmValues location, so validation can
	// compare full renders before and after. nil for plain manifests and Kustomize.
	Chart *ChartRef
}

// ChartRef is a Helm chart plus the inputs to render it.
type ChartRef struct {
	Dir        string   // chart directory relative to the repo; "" for a remote chart
	RepoURL    string   // remote chart: https:// or oci:// repository
	Name       string   // remote chart name
	Version    string   // remote chart: exact version
	Release    string   // release name used for rendering
	Namespace  string   // release namespace (helm template --namespace); "" = Helm's default
	ValueFiles []string // values files in Helm order (later wins), relative to the repo
	// Inline locates values written in the manifest itself (ArgoCD helm.valuesObject /
	// helm.values) instead of in values files; nil for values files.
	Inline *InlineValues
}

// InlineValues is where a manifest holds Helm values inline. They take precedence over ValueFiles.
type InlineValues struct {
	Document int    // index of the Application document in SourceLocation.FilePath
	Path     string // dotted path of the values, e.g. "spec.source.helm.valuesObject"
}

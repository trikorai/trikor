// Package schema holds trikor's versioned machine-readable output (`-o json-v1`, MCP) and the
// assumptions behind its estimates. It only reshapes the recommender's numbers: totals are sums
// of recommender fields, nothing is computed. It imports only internal/domain.
//
// Compatibility: fields are only ever added within a version; renaming or removing one, or
// changing its meaning, needs a new version (v2). Lists are always [] when empty, never null.
package schema

import (
	"encoding/json"
	"io"
	"maps"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

// RecommendationsV1 identifies this document shape.
const RecommendationsV1 = "trikor.recommendations/v1"

// Assumptions are the inputs behind every estimate, so a reader can check them.
type Assumptions struct {
	Pricing Pricing `json:"pricing"`
	Policy  Policy  `json:"policy"`
	// MetricGaps says which metric families Prometheus lacks and what trikor did about it (e.g.
	// CPU not reduced without throttling metrics). Empty when all are there.
	MetricGaps []string `json:"metric_gaps"`
}

// Pricing describes where unit prices came from.
type Pricing struct {
	Source                string  `json:"source"`
	ClusterCPUCoreHourUSD float64 `json:"cluster_cpu_core_hour_usd"`
	ClusterMemGiBHourUSD  float64 `json:"cluster_memory_gib_hour_usd"`
	// PerWorkloadNodeBlend: each workload is priced at the capacity-weighted blend of the nodes
	// its pods run on; false = the cluster blend for all.
	PerWorkloadNodeBlend  bool     `json:"per_workload_node_blend"`
	UnpricedInstanceTypes []string `json:"unpriced_instance_types"` // priced at the default family
	// Regions says which region's list prices priced the nodes, per provider, and when that is a
	// fallback (each embedded table holds one region) or the nodes' region is unknown.
	Regions []string `json:"price_regions"`
}

// Policy is the recommender tuning that shaped the numbers (safety margins included).
type Policy struct {
	CPUPercentile        int     `json:"cpu_percentile"`
	CPUHeadroomPct       float64 `json:"cpu_headroom_pct"`
	MemHeadroomPct       float64 `json:"memory_headroom_pct"`
	MaxReductionPerPRPct float64 `json:"max_reduction_per_pr_pct"`
	MinCoveragePct       float64 `json:"min_coverage_pct"`
	MinMonthlySavingUSD  float64 `json:"min_monthly_saving_usd"`
	CPULimits            string  `json:"cpu_limits"`
}

// Recommendations is the top-level `-o json-v1` document.
type Recommendations struct {
	Schema          string           `json:"schema"`
	Window          string           `json:"window"`
	WindowSeconds   int64            `json:"window_seconds"`
	Assumptions     Assumptions      `json:"assumptions"`
	Savings         Savings          `json:"savings"`
	Counts          Counts           `json:"counts"`
	Recommendations []Recommendation `json:"recommendations"`
}

// Savings separates what is estimated from what is not known.
type Savings struct {
	RequestedResourceCost RequestedCost `json:"requested_resource_cost"`
	// Totals across replicas, summed over shown recommendations; negative = less requested.
	CPURequestChangeMillicores int64        `json:"cpu_request_change_millicores"`
	MemoryRequestChangeBytes   int64        `json:"memory_request_change_bytes"`
	ReclaimableInfrastructure  Reclaimable  `json:"reclaimable_infrastructure"`
	VerifiedBilling            Availability `json:"verified_billing"`
}

// RequestedCost is the estimated monthly cost change of requested resources.
type RequestedCost struct {
	EstimatedMonthlySavingUSD float64 `json:"estimated_monthly_saving_usd"` // positive = saving
	Kind                      string  `json:"kind"`                         // always "estimate"
	Basis                     string  `json:"basis"`
}

// Reclaimable is Availability plus, when available, the node-consolidation estimate (additive
// to v1: unavailable keeps the {available, reason} shape).
type Reclaimable struct {
	Availability
	*NodeEstimate
}

// NodeEstimate is the nodes that could be freed, credited only as after − before per pool.
type NodeEstimate struct {
	Kind                string     `json:"kind"` // always "estimate"
	NodesFreeableBefore int        `json:"nodes_freeable_before"`
	NodesFreeableAfter  int        `json:"nodes_freeable_after"`
	NodesFreed          int        `json:"nodes_freed"` // Σ max(0, after − before) per pool
	MonthlyNodeCostUSD  float64    `json:"estimated_monthly_node_cost_usd"`
	Pools               []NodePool `json:"pools"`
	Assumptions         []string   `json:"assumptions"`
}

// NodePool is one pool's estimate.
type NodePool struct {
	Pool               string   `json:"pool"`
	Nodes              int      `json:"nodes"`
	FreeableBefore     int      `json:"freeable_before"`
	FreeableAfter      int      `json:"freeable_after"`
	FreedNodes         []string `json:"freed_nodes"`
	MonthlyNodeCostUSD float64  `json:"monthly_node_cost_usd"` // 0 unless priced
	Priced             bool     `json:"priced"`
}

// SetConsolidation fills reclaimable_infrastructure from the node-consolidation estimate.
func (d *Recommendations) SetConsolidation(c domain.Consolidation) {
	if !c.Available {
		d.Savings.ReclaimableInfrastructure = Reclaimable{Availability: Availability{Reason: "node-consolidation estimate unavailable: " + c.Reason}}
		return
	}
	e := &NodeEstimate{Kind: "estimate", Pools: []NodePool{}, Assumptions: list(c.Assumptions)}
	for _, p := range c.Pools {
		e.NodesFreeableBefore += p.FreeableBefore
		e.NodesFreeableAfter += p.FreeableAfter
		e.NodesFreed += len(p.FreedNodes)
		e.MonthlyNodeCostUSD += p.MonthlyNodeUSD
		e.Pools = append(e.Pools, NodePool{
			Pool: p.Pool, Nodes: p.Nodes, FreeableBefore: p.FreeableBefore, FreeableAfter: p.FreeableAfter,
			FreedNodes: list(p.FreedNodes), MonthlyNodeCostUSD: p.MonthlyNodeUSD, Priced: p.Priced,
		})
	}
	d.Savings.ReclaimableInfrastructure = Reclaimable{Availability: Availability{Available: true}, NodeEstimate: e}
}

// Availability says whether a figure is known, and why not.
type Availability struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason"`
}

// Counts of the recommendations in the document.
type Counts struct {
	Recommendations int `json:"recommendations"`
	Skipped         int `json:"skipped"`
}

// Recommendation is one workload's result.
type Recommendation struct {
	Workload                   Workload    `json:"workload"`
	Skipped                    bool        `json:"skipped"`
	Rejections                 []string    `json:"rejections"`
	Confidence                 string      `json:"confidence"` // "" when skipped
	ConfidenceReasons          []string    `json:"confidence_reasons"`
	ReportOnly                 bool        `json:"report_only"`        // no PR is opened (still reported)
	ReportOnlyReason           string      `json:"report_only_reason"` // "" unless report_only
	EstimatedMonthlySavingUSD  float64     `json:"estimated_monthly_saving_usd"`
	CPURequestChangeMillicores int64       `json:"cpu_request_change_millicores"`
	MemoryRequestChangeBytes   int64       `json:"memory_request_change_bytes"`
	Containers                 []Container `json:"containers"`
	// Allocation: cost-allocation labels (costAllocation.labels), e.g. {"team": "payments"};
	// {} when none are configured or found. Additive to v1.
	Allocation map[string]string `json:"allocation"`
	// QoSChange: e.g. "BestEffort → Burstable" when proposed requests (policy.missingRequests:
	// propose) change the pod's QoS class; "" otherwise. Additive to v1.
	QoSChange string `json:"qos_change"`
}

// Workload identifies the workload.
type Workload struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
}

// Container is one container's change and the evidence for it.
type Container struct {
	Name     string    `json:"name"`
	Current  Resources `json:"current"`
	Proposed Resources `json:"proposed"`
	Usage    Usage     `json:"usage"`
	Reasons  []string  `json:"reasons"`
	Receipt  *Receipt  `json:"receipt,omitempty"` // how each value was reached; omitted when not computed
}

// Receipt is the derivation of a container's proposal (CPU in millicores, memory in bytes):
// observed (per basis) × (1 + headroom), rounded, is target; guards explain any gap to proposed.
type Receipt struct {
	WindowSeconds int64        `json:"window_seconds"`
	DataCoverage  float64      `json:"data_coverage"`
	CPURequest    ValueReceipt `json:"cpu_request"`
	MemoryRequest ValueReceipt `json:"memory_request"`
	CPULimit      LimitReceipt `json:"cpu_limit"`
	MemoryLimit   LimitReceipt `json:"memory_limit"`
}

// ValueReceipt is one request's derivation.
type ValueReceipt struct {
	Basis    string   `json:"basis"`
	Observed int64    `json:"observed"`
	Headroom float64  `json:"headroom"`
	Target   int64    `json:"target"`
	Proposed int64    `json:"proposed"`
	Guards   []string `json:"guards"`
}

// LimitReceipt is one limit's rule and outcome (none|kept|raised|lowered|added|removed).
type LimitReceipt struct {
	Rule     string   `json:"rule"`
	Outcome  string   `json:"outcome"`
	Proposed int64    `json:"proposed"`
	Guards   []string `json:"guards"`
}

// Resources are requests and limits; 0 = unset.
type Resources struct {
	CPURequestMillicores int64 `json:"cpu_request_millicores"`
	CPULimitMillicores   int64 `json:"cpu_limit_millicores"`
	MemoryRequestBytes   int64 `json:"memory_request_bytes"`
	MemoryLimitBytes     int64 `json:"memory_limit_bytes"`
}

// Usage is what was observed over the window.
type Usage struct {
	WindowSeconds        int64   `json:"window_seconds"`
	DataCoverage         float64 `json:"data_coverage"` // 0..1
	CPUP50Millicores     int64   `json:"cpu_p50_millicores"`
	CPUP95Millicores     int64   `json:"cpu_p95_millicores"`
	CPUP99Millicores     int64   `json:"cpu_p99_millicores"`
	CPUMaxMillicores     int64   `json:"cpu_max_millicores"`
	MemoryP50Bytes       int64   `json:"memory_p50_bytes"`
	MemoryP95Bytes       int64   `json:"memory_p95_bytes"`
	MemoryP99Bytes       int64   `json:"memory_p99_bytes"`
	MemoryMaxBytes       int64   `json:"memory_max_bytes"`
	OOMRestarts          int     `json:"oom_restarts"` // restarts of containers last terminated OOMKilled
	Restarts             int     `json:"restarts"`
	CPUThrottledFraction float64 `json:"cpu_throttled_fraction"` // throttled / total CFS periods
	GPU                  *GPU    `json:"gpu,omitempty"`          // report-only
}

// GPU is report-only GPU evidence.
type GPU struct {
	Requested     int64   `json:"requested"`
	UtilP95Pct    float64 `json:"util_p95_pct"`
	MemUsedP99MiB int64   `json:"memory_used_p99_mib"`
	MemTotalMiB   int64   `json:"memory_total_mib"`
	IdleHoursPct  float64 `json:"idle_hours_pct"`
}

const (
	costBasis   = "requests × replicas × 730 h/month × unit price; not usage and not your bill"
	noBilling   = "no billing data"
	noReclaimed = "no billing or node-consolidation data: lower requests free capacity, and the bill changes only when nodes are removed"
)

// NewRecommendations reshapes recs (shown and skipped) into the v1 document.
func NewRecommendations(recs []domain.Recommendation, window time.Duration, a Assumptions) Recommendations {
	a.Pricing.UnpricedInstanceTypes = list(a.Pricing.UnpricedInstanceTypes)
	a.Pricing.Regions = list(a.Pricing.Regions)
	a.MetricGaps = list(a.MetricGaps)
	doc := Recommendations{
		Schema: RecommendationsV1, Window: window.String(), WindowSeconds: int64(window / time.Second),
		Assumptions:     a,
		Recommendations: make([]Recommendation, 0, len(recs)),
	}
	for _, r := range recs {
		doc.Recommendations = append(doc.Recommendations, recommendation(r))
		if r.Skipped {
			doc.Counts.Skipped++
			continue
		}
		doc.Counts.Recommendations++
		doc.Savings.RequestedResourceCost.EstimatedMonthlySavingUSD += r.MonthlySavings
		doc.Savings.CPURequestChangeMillicores += r.CPURequestChangeMilli
		doc.Savings.MemoryRequestChangeBytes += r.MemRequestChangeBytes
	}
	doc.Savings.RequestedResourceCost.Kind = "estimate"
	doc.Savings.RequestedResourceCost.Basis = costBasis
	doc.Savings.ReclaimableInfrastructure = Reclaimable{Availability: Availability{Reason: noReclaimed}}
	doc.Savings.VerifiedBilling = Availability{Reason: noBilling}
	return doc
}

func recommendation(r domain.Recommendation) Recommendation {
	out := Recommendation{
		Workload:                   Workload{r.Workload.Cluster, r.Workload.Namespace, string(r.Workload.Kind), r.Workload.Name},
		Skipped:                    r.Skipped,
		Rejections:                 list(r.Rejections),
		Confidence:                 string(r.Confidence),
		ConfidenceReasons:          list(r.ConfidenceReasons),
		ReportOnly:                 r.ReportOnly != "",
		ReportOnlyReason:           r.ReportOnly,
		EstimatedMonthlySavingUSD:  r.MonthlySavings,
		CPURequestChangeMillicores: r.CPURequestChangeMilli,
		MemoryRequestChangeBytes:   r.MemRequestChangeBytes,
		Containers:                 make([]Container, 0, len(r.Containers)),
		Allocation:                 map[string]string{},
		QoSChange:                  r.QoSChange,
	}
	maps.Copy(out.Allocation, r.Allocation)
	if r.Skipped && len(out.Rejections) == 0 && r.SkipReason != "" {
		out.Rejections = []string{string(r.SkipReason)}
	}
	for _, c := range r.Containers {
		out.Containers = append(out.Containers, Container{
			Name: c.Container, Current: resources(c.Current), Proposed: resources(c.Proposed),
			Usage: usage(c.Usage), Reasons: list(c.Reasons), Receipt: receipt(c),
		})
	}
	return out
}

// ResourcesOf reshapes domain resources (millicores, bytes; 0 = unset).
func ResourcesOf(r domain.Resources) Resources { return resources(r) }

// UsageOf reshapes observed usage.
func UsageOf(u domain.UsageStats) Usage { return usage(u) }

func resources(r domain.Resources) Resources {
	return Resources{r.CPURequestMilli, r.CPULimitMilli, r.MemRequestBytes, r.MemLimitBytes}
}

func usage(u domain.UsageStats) Usage {
	out := Usage{
		WindowSeconds: int64(u.Window / time.Second), DataCoverage: u.DataCoverage,
		CPUP50Millicores: u.CPUP50Milli, CPUP95Millicores: u.CPUP95Milli, CPUP99Millicores: u.CPUP99Milli, CPUMaxMillicores: u.CPUMaxMilli,
		MemoryP50Bytes: u.MemP50Bytes, MemoryP95Bytes: u.MemP95Bytes, MemoryP99Bytes: u.MemP99Bytes, MemoryMaxBytes: u.MemMaxBytes,
		OOMRestarts: u.OOMKills, Restarts: u.Restarts, CPUThrottledFraction: u.CPUThrottlePct,
	}
	if g := u.GPU; g != nil {
		out.GPU = &GPU{g.Requested, g.UtilP95Pct, g.MemUsedP99MiB, g.MemTotalMiB, g.IdleHoursPct}
	}
	return out
}

// list returns s, or an empty (non-nil) slice so it encodes as [].
func list(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Encode writes v as indented JSON without HTML escaping ("<" stays "<": this is not for HTML).
func Encode(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func receipt(c domain.ContainerRec) *Receipt {
	r := c.Receipt
	if r == nil {
		return nil
	}
	val := func(v domain.ValueReceipt) ValueReceipt {
		return ValueReceipt{Basis: v.Basis, Observed: v.Observed, Headroom: v.Headroom, Target: v.Target, Proposed: v.Proposed, Guards: list(v.Guards)}
	}
	lim := func(l domain.LimitReceipt) LimitReceipt {
		return LimitReceipt{Rule: l.Rule, Outcome: l.Outcome, Proposed: l.Proposed, Guards: list(l.Guards)}
	}
	return &Receipt{
		WindowSeconds: int64(c.Usage.Window / time.Second), DataCoverage: c.Usage.DataCoverage,
		CPURequest: val(r.CPURequest), MemoryRequest: val(r.MemRequest), CPULimit: lim(r.CPULimit), MemoryLimit: lim(r.MemLimit),
	}
}

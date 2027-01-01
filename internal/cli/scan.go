package cli

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/trikorai/trikor/internal/collector/prom"

	"github.com/spf13/cobra"

	"github.com/trikorai/trikor/internal/collector/kube"
	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/recommender"
	"github.com/trikorai/trikor/internal/report"
)

// ContextEnv names the environment variable that sets --context's default.
const ContextEnv = "TRIKOR_CONTEXT"

// usageConcurrency bounds parallel Prometheus calls (one worker per slot).
const usageConcurrency = 8

// Inventory lists cluster workloads and nodes. Implemented by kube.Inventory.
type Inventory interface {
	ListWorkloads(ctx context.Context, f kube.Filter) ([]domain.Workload, error)
	ListNodes(ctx context.Context) ([]kube.Node, error)
	// NodesForWorkloads maps workloads to the nodes their pods run on; nodes = already listed (nil: list them).
	NodesForWorkloads(ctx context.Context, ws []domain.Workload, nodes []kube.Node) (map[domain.WorkloadRef][]kube.Node, error)
	// AttachPodRequests fills Container.PodRequests from running pods (policy.missingRequests).
	AttachPodRequests(ctx context.Context, ws []domain.Workload) error
	// NamespaceLabels returns labels per namespace (cost-allocation fallback).
	NamespaceLabels(ctx context.Context) (map[string]map[string]string, error)
	// SchedulingSnapshot lists every node and scheduled pod (node-consolidation estimate).
	SchedulingSnapshot(ctx context.Context) ([]kube.SchedNode, []kube.SchedPod, error)
	// DisruptionBudgets lists every PodDisruptionBudget; kube.ErrForbidden = no permission.
	DisruptionBudgets(ctx context.Context) ([]kube.Budget, error)
	// VolumePlacement maps each bound claim ("namespace/name") to kube.VolumeZonal or
	// kube.VolumePinned; kube.ErrForbidden = no permission.
	VolumePlacement(ctx context.Context) (map[string]string, error)
}

// InventoryFactory builds an Inventory for an explicit kubeconfig + context + allowlist. Wired in main.go.
type InventoryFactory func(kubeconfigPath, kubeContext string, allowed []string) (Inventory, error)

// MetricsSource returns usage for one container. Implemented by prom.Source.
type MetricsSource interface {
	Usage(ctx context.Context, w domain.WorkloadRef, container string, window time.Duration) (domain.UsageStats, error)
}

// MetricsFactory builds a MetricsSource from a resolved MetricsConfig. Wired in main.go.
type MetricsFactory func(MetricsConfig) MetricsSource

// MetricsConfig is how to reach Prometheus: prometheus.* from the config, the URL (flag or
// config), and credentials from the environment (metricsConfig).
type MetricsConfig struct {
	URL              string
	QueryConcurrency int
	Selector         string // normalized label matchers added to every query ("" = none)
	Tenant           string // X-Scope-OrgID
	BearerToken      string
	Username         string
	Password         string
}

// MetricsPreflight is a MetricsSource that can say which metric families it lacks
// (prom.Source): a missing family reads as zero, so it is checked before usage is trusted.
type MetricsPreflight interface {
	MissingMetrics(ctx context.Context) ([]string, error)
}

// RatesFunc blends node prices into $/core-hour and $/GiB-hour; unknown lists unpriced instance types.
type RatesFunc func(nodes []kube.Node) (cpuCoreHour, memGiBHour float64, unknown []string, err error)

type scanFlags struct {
	kubeconfig, kubeContext, selector, promURL, window string
	namespaces                                         []string
	missingRequests                                    string // --missing-requests ("" = config)
	// only, when set, keeps just these workloads ("ns/Kind/name") before any usage is read:
	// verify needs the PR's workloads, not every workload in their namespaces.
	only map[string]bool
	// nodes reads the scheduling snapshot for the node-consolidation estimate (recommend, pr),
	// unless consolidation.enabled is false.
	nodes bool
}

func newScanCommand(deps Deps) *cobra.Command {
	fl := &scanFlags{}
	var groupBy string
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Show workloads, usage, and idle cost (usage needs --prometheus)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runScan(cmd, deps, fl, groupBy)
		},
	}
	addClusterFlags(cmd, fl)
	cmd.Flags().StringVar(&groupBy, "group-by", "", "also total idle cost by this costAllocation label, e.g. team")
	return cmd
}

// addClusterFlags registers the flags shared by scan and recommend.
func addClusterFlags(cmd *cobra.Command, fl *scanFlags) {
	f := cmd.Flags()
	// TRIKOR_CONTEXT is an explicit default (still allowlisted); current-context is never used.
	f.StringVar(&fl.kubeContext, "context", os.Getenv(ContextEnv), "kube context to use (required, or set $TRIKOR_CONTEXT; current-context is never used; \"in-cluster\" = the pod's service account, if allowlisted)")
	f.StringVar(&fl.kubeconfig, "kubeconfig", "", "path to kubeconfig (default: $KUBECONFIG or ~/.kube/config)")
	f.StringSliceVarP(&fl.namespaces, "namespace", "n", nil, "namespaces to scan (default: all, minus config excludes)")
	f.StringVarP(&fl.selector, "selector", "l", "", "label selector, e.g. team=payments")
	f.StringVar(&fl.promURL, "prometheus", "", "Prometheus URL (default: prometheus.url from config); enables usage + cost")
	f.StringVar(&fl.window, "window", "", "usage window, e.g. 14d (default: window from config)")
}

// clusterData is everything scan and recommend read from the cluster and Prometheus.
type clusterData struct {
	cfg              config.Config
	window           time.Duration
	workloads        []domain.Workload
	rows             []usageRow // nil when Prometheus is not configured
	cpuRate, memRate float64
	unknownTypes     []string
	priceRegions     []string // which region's prices priced the nodes (pricing.Catalog.RegionNotes)
	// missingMetrics are the metric families Prometheus lacks (MetricsPreflight); metricGaps
	// says in words what that costs. Both empty when all are there or the source cannot tell.
	missingMetrics, metricGaps []string
	// ratesByRef is per-workload blend from the nodes its pods run on (§7); missing → cluster blend.
	ratesByRef map[domain.WorkloadRef]recommender.Rates
	// nsLabels is read only when costAllocation uses the namespace fallback.
	nsLabels map[string]map[string]string
	// scannedAt is when the workloads were listed: the age guard's "now".
	scannedAt time.Time
	// sched is the node/pod snapshot for the consolidation estimate; nil = not read.
	sched *schedSnapshot
}

// ratesFor returns per-workload rates when known, otherwise the cluster-wide blend.
func (d *clusterData) ratesFor(ref domain.WorkloadRef) (cpuCoreHour, memGiBHour float64) {
	if d.ratesByRef != nil {
		if r, ok := d.ratesByRef[ref]; ok {
			return r.CPUCoreHour, r.MemGiBHour
		}
	}
	return d.cpuRate, d.memRate
}

// gather loads config, lists workloads, and (when a Prometheus URL is known) usage and prices.
func gather(cmd *cobra.Command, deps Deps, fl *scanFlags) (*clusterData, error) {
	path, err := cmd.Flags().GetString("config")
	if err != nil {
		return nil, fmt.Errorf("read --config flag: %w", err)
	}
	return gatherCtx(cmd.Context(), deps, fl, path, cmd.Flags().Changed("config"))
}

// gatherCtx is gather without cobra, so the MCP server can call it once per tool call.
func gatherCtx(ctx context.Context, deps Deps, fl *scanFlags, configPath string, configMustExist bool) (*clusterData, error) {
	d, err := newClusterData(fl, configPath, configMustExist)
	if err != nil {
		return nil, err
	}
	inv, err := deps.NewInventory(fl.kubeconfig, fl.kubeContext, d.cfg.Kube.AllowedContexts)
	if err != nil {
		return nil, err
	}
	if err := d.readWorkloads(ctx, inv, fl); err != nil {
		return nil, err
	}
	promURL := cmp.Or(fl.promURL, d.cfg.Prometheus.URL)
	if promURL == "" {
		return d, nil
	}
	if fl.nodes && d.cfg.Consolidation.Enabled {
		d.sched = readSnapshot(ctx, inv, deps.Rates) // errors make the estimate unavailable, not the command
	}
	if err := d.readPrices(ctx, deps, inv, fl.kubeContext); err != nil {
		return nil, err
	}
	mc, err := metricsConfig(d.cfg.Prometheus, promURL, os.Getenv)
	if err != nil {
		return nil, err
	}
	src := deps.NewMetrics(mc)
	if err := d.checkMetrics(ctx, src); err != nil {
		return nil, err
	}
	if d.rows, err = collectUsage(ctx, src, d.workloads, d.window); err != nil {
		return nil, err
	}
	return d, nil
}

// newClusterData loads the config and resolves the flags that do not need the cluster.
func newClusterData(fl *scanFlags, configPath string, configMustExist bool) (*clusterData, error) {
	cfg, err := config.LoadFile(configPath, configMustExist)
	if err != nil {
		return nil, err
	}
	if v := fl.missingRequests; v != "" && v != "leave" && v != "propose" {
		return nil, fmt.Errorf("--missing-requests must be leave|propose, got %q", v)
	}
	d := &clusterData{cfg: cfg, window: time.Duration(cfg.Window)}
	if fl.window != "" {
		if d.window, err = config.ParseDuration(fl.window); err != nil {
			return nil, fmt.Errorf("--window: %w", err)
		}
	}
	return d, nil
}

// scanFilter: an explicit -n wins over config excludes (you asked for that namespace).
func scanFilter(fl *scanFlags, cfg config.Config) kube.Filter {
	filter := kube.Filter{Namespaces: fl.namespaces, LabelSelector: fl.selector}
	if len(fl.namespaces) == 0 {
		filter.Namespaces = cfg.Namespaces.Include
		filter.ExcludeNamespaces = cfg.Namespaces.Exclude
	}
	return filter
}

// readWorkloads lists the workloads (narrowed to fl.only), and what policy and cost allocation
// need from the pods and namespaces.
func (d *clusterData) readWorkloads(ctx context.Context, inv Inventory, fl *scanFlags) error {
	var err error
	if d.workloads, err = inv.ListWorkloads(ctx, scanFilter(fl, d.cfg)); err != nil {
		return fmt.Errorf("list workloads in %s: %w", fl.kubeContext, err)
	}
	if fl.only != nil {
		d.workloads = slices.DeleteFunc(d.workloads, func(w domain.Workload) bool {
			return !fl.only[w.Ref.Namespace+"/"+string(w.Ref.Kind)+"/"+w.Ref.Name]
		})
	}
	d.scannedAt = time.Now()
	if proposesMissing(d.cfg.Policy, fl.missingRequests) {
		// Only then: what the pods were admitted with (LimitRange defaults), for cost and QoS.
		if err := inv.AttachPodRequests(ctx, d.workloads); err != nil {
			return fmt.Errorf("pod requests in %s: %w", fl.kubeContext, err)
		}
	}
	if a := d.cfg.CostAllocation; len(a.Labels) > 0 && a.NamespaceFallback {
		if d.nsLabels, err = inv.NamespaceLabels(ctx); err != nil {
			return fmt.Errorf("namespace labels in %s: %w", fl.kubeContext, err)
		}
	}
	return nil
}

// readPrices sets the cluster-wide price blend and, per workload, the blend of the nodes its
// pods run on.
func (d *clusterData) readPrices(ctx context.Context, deps Deps, inv Inventory, kubeContext string) error {
	// The node estimate's snapshot already listed every node: reuse it rather than list again.
	var nodes []kube.Node
	if d.sched != nil && d.sched.err == "" && len(d.sched.raw) > 0 {
		nodes = d.sched.raw
	} else {
		var err error
		if nodes, err = inv.ListNodes(ctx); err != nil {
			return fmt.Errorf("list nodes in %s: %w", kubeContext, err)
		}
	}
	var err error
	if d.cpuRate, d.memRate, d.unknownTypes, err = deps.Rates(nodes); err != nil {
		return fmt.Errorf("pricing: %w", err)
	}
	if deps.PricingRegions != nil {
		d.priceRegions = deps.PricingRegions(nodes)
	}
	byRef, err := inv.NodesForWorkloads(ctx, d.workloads, nodes)
	if err != nil {
		return fmt.Errorf("nodes for workloads: %w", err)
	}
	if len(byRef) == 0 {
		return nil
	}
	d.ratesByRef = map[domain.WorkloadRef]recommender.Rates{}
	for ref, wn := range byRef {
		cpu, mem, unk, err := deps.Rates(wn)
		if err != nil {
			return fmt.Errorf("pricing %s: %w", ref, err)
		}
		d.ratesByRef[ref] = recommender.Rates{CPUCoreHour: cpu, MemGiBHour: mem}
		d.unknownTypes = append(d.unknownTypes, unk...)
	}
	return nil
}

func runScan(cmd *cobra.Command, deps Deps, fl *scanFlags, groupBy string) error {
	d, err := gather(cmd, deps, fl)
	if err != nil {
		return err
	}
	if groupBy != "" {
		if groupBy, err = groupByKey(d.cfg.CostAllocation, groupBy); err != nil {
			return err
		}
	}
	out := cmd.OutOrStdout()
	if d.rows == nil {
		return printWorkloads(out, d.workloads)
	}
	rows := d.rows
	for i := range rows {
		rows[i].idle = d.idleCost(rows[i])
	}
	slices.SortStableFunc(rows, func(a, b usageRow) int { return cmp.Compare(b.idle, a.idle) })
	if err := printUsage(out, rows, d.window, d.cpuRate, d.memRate, d.unknownTypes, d.priceRegions, d.metricGaps); err != nil {
		return err
	}
	if groupBy == "" {
		return nil
	}
	return printIdleGroups(out, d, rows, groupBy)
}

// printIdleGroups totals the rows' idle cost per allocation group (unlabelled → Unallocated, last).
func printIdleGroups(out io.Writer, d *clusterData, rows []usageRow, key string) error {
	type group struct {
		name       string
		idle       float64
		containers int
	}
	by := map[string]*group{}
	for _, r := range rows {
		name := cmp.Or(d.allocation(r.workload)[key], report.Unallocated)
		if by[name] == nil {
			by[name] = &group{name: name}
		}
		by[name].idle += r.idle
		by[name].containers++
	}
	groups := make([]group, 0, len(by))
	for _, g := range by {
		groups = append(groups, *g)
	}
	slices.SortFunc(groups, func(a, b group) int {
		return cmp.Or(cmp.Compare(btoi(a.name == report.Unallocated), btoi(b.name == report.Unallocated)),
			cmp.Compare(b.idle, a.idle), cmp.Compare(a.name, b.name))
	})
	var buf bytes.Buffer
	_, _ = fmt.Fprintf(&buf, "\nIdle by %s:\n", key)
	tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
	for _, g := range groups {
		_, _ = fmt.Fprintf(tw, "%s\t$%.2f/month (%d containers)\n", g.name, g.idle, g.containers)
	}
	_ = tw.Flush()
	if _, err := out.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("write groups: %w", err)
	}
	return nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// idleCost is a row's idle cost at its workload's own node prices (§7). `scan` and the MCP
// scan_cluster tool both use it, so they always agree.
func (d *clusterData) idleCost(r usageRow) float64 {
	cpu, mem := d.ratesFor(r.workload.Ref)
	return recommender.IdleMonthlyCost(r.container.Current, r.usage, r.workload.Replicas, cpu, mem)
}

type usageRow struct {
	workload  domain.Workload
	container domain.Container
	usage     domain.UsageStats
	idle      float64
}

// NamespaceMetrics is a MetricsSource that can read a whole namespace in a fixed number of
// queries (prom.Source): far fewer round trips than a query set per container.
type NamespaceMetrics interface {
	NamespaceUsage(ctx context.Context, ns string, ws []domain.Workload, window time.Duration) (map[prom.Key]domain.UsageStats, error)
}

// collectUsage fetches usage for every container with a fixed pool of workers: one namespace per
// worker when src batches (NamespaceMetrics), else one container per worker. The first error
// cancels the rest.
func collectUsage(ctx context.Context, src MetricsSource, ws []domain.Workload, window time.Duration) ([]usageRow, error) {
	rows := []usageRow{} // non-nil even when empty: nil means "no Prometheus" to callers
	for _, w := range ws {
		for _, c := range w.Containers {
			rows = append(rows, usageRow{workload: w, container: c})
		}
	}
	todo := make([]int, len(rows)) // rows still needing a per-container read
	for i := range rows {
		todo[i] = i
	}
	if b, ok := src.(NamespaceMetrics); ok {
		var err error
		if todo, err = collectByNamespace(ctx, b, ws, rows, window); err != nil {
			return nil, fmt.Errorf("collect usage: %w", err)
		}
	}
	err := forEachLimit(ctx, len(todo), usageConcurrency, func(ctx context.Context, i int) error {
		r := &rows[todo[i]]
		u, err := src.Usage(ctx, r.workload.Ref, r.container.Name, window)
		r.usage = u // each worker writes only its own row: no data race
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("collect usage: %w", err)
	}
	return rows, nil
}

// collectByNamespace fills rows one namespace at a time. A namespace whose batch is too large for
// Prometheus (prom.TooLarge: its sample limit, its query timeout, the response cap) is returned in
// fallback, to be read per container as before. Any other error (Prometheus down, auth, a
// canceled run) stops: smaller queries would fail the same way, only many more times.
func collectByNamespace(ctx context.Context, b NamespaceMetrics, ws []domain.Workload, rows []usageRow, window time.Duration) (fallback []int, err error) {
	byNS := map[string][]domain.Workload{}
	rowsOf := map[string][]int{}
	for _, w := range ws {
		byNS[w.Ref.Namespace] = append(byNS[w.Ref.Namespace], w)
	}
	for i, r := range rows {
		rowsOf[r.workload.Ref.Namespace] = append(rowsOf[r.workload.Ref.Namespace], i)
	}
	nss := slices.Sorted(maps.Keys(byNS))
	var mu sync.Mutex
	err = forEachLimit(ctx, len(nss), usageConcurrency, func(ctx context.Context, i int) error {
		ns := nss[i]
		got, err := b.NamespaceUsage(ctx, ns, byNS[ns], window)
		if err != nil {
			if ctx.Err() != nil || !prom.TooLarge(err) {
				return err
			}
			mu.Lock()
			fallback = append(fallback, rowsOf[ns]...)
			mu.Unlock()
			return nil
		}
		for _, ri := range rowsOf[ns] { // each namespace writes only its own rows
			rows[ri].usage = got[prom.Key{Workload: rows[ri].workload.Ref, Container: rows[ri].container.Name}]
		}
		return nil
	})
	slices.Sort(fallback)
	return fallback, err
}

func printUsage(out io.Writer, rows []usageRow, window time.Duration, cpuRate, memRate float64, unknown, regions, gaps []string) error {
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAMESPACE\tKIND\tNAME\tREPLICAS\tCONTAINER\tCPU REQ\tCPU P95\tMEM REQ\tMEM MAX\tCOVERAGE\tIDLE $/MO")
	var total float64
	for _, r := range rows {
		total += r.idle
		cur := r.container.Current
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%.0f%%\t%.2f\n",
			r.workload.Ref.Namespace, r.workload.Ref.Kind, r.workload.Ref.Name, r.workload.Replicas, r.container.Name,
			milli(cur.CPURequestMilli), milli(r.usage.CPUP95Milli), mib(cur.MemRequestBytes), mib(r.usage.MemMaxBytes),
			r.usage.DataCoverage*100, r.idle)
	}
	_ = tw.Flush()
	_, _ = fmt.Fprintf(&buf, "\nTotal idle: $%.2f/month over %d containers (window %s; $%.6f/core-h, $%.6f/GiB-h)\n",
		total, len(rows), config.Duration(window), cpuRate, memRate)
	if len(unknown) > 0 {
		_, _ = fmt.Fprintf(&buf, "Note: unpriced instance types %q were priced at the default family.\n", uniqueTypes(unknown))
	}
	for _, r := range regions {
		_, _ = fmt.Fprintf(&buf, "Note: prices are estimates. %s.\n", r)
	}
	writeWarnings(&buf, gaps)
	if _, err := out.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("write table: %w", err)
	}
	return nil
}

// printWorkloads renders into a buffer (writes to a bytes.Buffer cannot fail),
// then writes once so there is a single error to check.
func printWorkloads(out io.Writer, ws []domain.Workload) error {
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAMESPACE\tKIND\tNAME\tREPLICAS\tCONTAINER\tCPU REQ\tCPU LIM\tMEM REQ\tMEM LIM\tHPA")
	for _, w := range ws {
		hpa := "-"
		if w.HPA.Enabled {
			hpa = fmt.Sprintf("%d-%d", w.HPA.MinReplicas, w.HPA.MaxReplicas)
		}
		for _, c := range w.Containers {
			r := c.Current
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
				w.Ref.Namespace, w.Ref.Kind, w.Ref.Name, w.Replicas, c.Name,
				milli(r.CPURequestMilli), milli(r.CPULimitMilli), mib(r.MemRequestBytes), mib(r.MemLimitBytes), hpa)
		}
	}
	_ = tw.Flush()
	if _, err := out.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("write table: %w", err)
	}
	return nil
}

func milli(v int64) string {
	if v == 0 {
		return "-"
	}
	return fmt.Sprintf("%dm", v)
}

func mib(v int64) string {
	if v == 0 {
		return "-"
	}
	return fmt.Sprintf("%dMi", v/(1<<20))
}

// uniqueTypes de-duplicates and sorts instance types for display (the cluster blend and every
// per-workload blend report the same unknown types). Nodes without the label (e.g. kind) are named.
func uniqueTypes(types []string) []string {
	out := make([]string, 0, len(types))
	for _, t := range types {
		if t == "" {
			t = "(no instance-type label)"
		}
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}

// proposesMissing reports whether any workload may get requests proposed this run: the flag
// decides when set, else the policy or any profile.
func proposesMissing(p config.Policy, flag string) bool {
	if flag != "" {
		return flag == "propose"
	}
	if p.MissingRequests == "propose" {
		return true
	}
	ps := p.Profiles
	for _, v := range []*string{ps.Stateless.MissingRequests, ps.Stateful.MissingRequests, ps.CronJob.MissingRequests, ps.JVM.MissingRequests, ps.GPU.MissingRequests} {
		if v != nil && *v == "propose" {
			return true
		}
	}
	return false
}

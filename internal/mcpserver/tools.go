package mcpserver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/schema"
)

// DefaultMaxPRs is how many workloads (so PRs) one real create_rightsizing_pr call may name.
const DefaultMaxPRs = 3

// ErrPRDisabled is returned (as a tool error) by create_rightsizing_pr without AllowPR.
var ErrPRDisabled = errors.New("create_rightsizing_pr is disabled: restart the server with --allow-pr to let it open pull requests")

// Filter selects recommendations. The zero value means "everything the config allows".
type Filter struct {
	Namespaces []string
	MinSaving  *float64          // nil = policy default
	Confidence domain.Confidence // "" = low (show all)
}

// ScanRow is one container with its current requests and idle cost (from the recommender).
type ScanRow struct {
	Workload        domain.WorkloadRef
	Replicas        int32
	Container       string
	CPURequestMilli int64
	MemRequestBytes int64
	IdleMonthlyCost float64
}

// Scanner reads the cluster (read-only). Implemented in internal/cli.
type Scanner interface {
	Scan(ctx context.Context, namespaces []string) ([]ScanRow, error)
}

// Recommender returns deterministic recommendations: shown (biggest saving first) and skipped.
type Recommender interface {
	Recommend(ctx context.Context, f Filter) (shown, skipped []domain.Recommendation, err error)
}

// PRRequest asks for PRs for the recommendations matching Filter (and Workloads, if set).
type PRRequest struct {
	Filter
	Workloads []string // "namespace/name"; empty = every recommendation matching the filter
	DryRun    bool     // print diffs only
}

// PRGroupResult is the outcome for one patched file.
type PRGroupResult struct {
	Title  string `json:"title"`
	File   string `json:"file"`
	Branch string `json:"branch"`
	PRURL  string `json:"pr_url,omitempty"`
	Diff   string `json:"diff,omitempty"`
	Error  string `json:"error,omitempty"`
	// Skipped: nothing was pushed because a person changed the branch (not an error).
	Skipped string `json:"skipped,omitempty"`
}

// PRResult summarises a create_rightsizing_pr call.
type PRResult struct {
	DryRun  bool            `json:"dry_run"`
	Groups  []PRGroupResult `json:"groups"`
	Skipped []string        `json:"skipped,omitempty"`
}

// PROpener patches the GitOps repo and opens PRs. Implemented in internal/cli.
type PROpener interface {
	CreatePRs(ctx context.Context, req PRRequest) (PRResult, error)
}

// CheckRequest is a check_manifests call. Paths are relative to the server's check directory.
type CheckRequest struct {
	Paths   []string
	BaseRef string // git ref; its merge base with HEAD is the baseline
	Before  string // or: a path with baseline manifests (e.g. a rendered base)
	FailOn  string // error | warn | none; "" = check.failOn
}

// Checker runs `trikor check` (no cluster, no network). Implemented in internal/cli.
type Checker interface {
	Check(ctx context.Context, req CheckRequest) (schema.Check, error)
}

// VerifyRequest is a verify_pr call.
type VerifyRequest struct {
	Baseline string // the PR body (or bare trikor.baseline/v1 JSON)
	Window   string // "" = 24h
}

// Verifier runs `trikor verify` against the server's cluster (read-only). Implemented in internal/cli.
type Verifier interface {
	Verify(ctx context.Context, req VerifyRequest) (schema.Verification, error)
}

// MaxBaselineBytes bounds verify_pr's baseline argument (a PR body is far smaller).
const MaxBaselineBytes = 1 << 20

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func obj(required []string, props map[string]any) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

var (
	nsProp   = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Namespaces to include (default: all, minus config excludes)"}
	confProp = map[string]any{"type": "string", "enum": []string{"low", "medium", "high"}, "description": "Minimum confidence"}
	savProp  = map[string]any{"type": "number", "minimum": 0, "description": "Minimum monthly saving in USD (default: policy.minMonthlySaving)"}
)

func (s *Server) tools() []tool {
	prDesc := "Open pull requests that apply the recommended requests/limits to the owning Git files. Requires the server to be started with --allow-pr. A dry run (diffs only) by default; real PRs need dry_run: false and an explicit workloads list of at most the operator's --max-prs entries."
	if !s.AllowPR {
		prDesc += " Currently DISABLED: calls return an error."
	}
	return []tool{
		{"scan_cluster", "Read-only inventory with idle cost per container and a per-namespace waste summary.",
			obj(nil, map[string]any{"namespaces": nsProp})},
		{"list_recommendations", "Deterministic rightsizing recommendations, biggest monthly saving first.",
			obj(nil, map[string]any{
				"namespaces": nsProp, "min_confidence": confProp, "min_saving": savProp,
				"limit":           map[string]any{"type": "integer", "minimum": 1, "description": "Return only the top N"},
				"include_skipped": map[string]any{"type": "boolean", "description": "Also list skipped workloads with the reason"},
			})},
		{"explain_workload", "Usage stats, current vs proposed resources and the deterministic reasons for one workload.",
			obj([]string{"namespace", "name"}, map[string]any{
				"namespace": map[string]any{"type": "string"},
				"name":      map[string]any{"type": "string"},
			})},
		{"savings_summary", s.summaryDesc(), obj(nil, s.summaryProps())},
		{"check_manifests", "Read-only CI guardrail (trikor check) on plain Kubernetes manifests in the server's check directory; no cluster. Returns the trikor.check/v1 document: requested-resource cost change at static prices (an estimate, not billing), findings (missing requests/limits, cost increase, budgets) with file:line, and result pass|fail. Report its numbers as given; do not compute new ones.",
			obj(nil, map[string]any{
				"paths":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Files or directories relative to the check directory (default: all of it)"},
				"base_ref": map[string]any{"type": "string", "description": "Git ref to compare against (its merge base with HEAD), e.g. origin/main; default: no baseline (rules only)"},
				"before":   map[string]any{"type": "string", "description": "Instead of base_ref: a path (relative to the check directory) with the baseline manifests"},
				"fail_on":  map[string]any{"type": "string", "enum": []string{"error", "warn", "none"}, "description": "What makes result fail (default: check.failOn)"},
			})},
		{"verify_pr", "Read-only post-merge check (trikor verify) of a trikor PR against the server's cluster: pass the PR body, which embeds the trikor.baseline/v1 marker. Returns the trikor.verification/v1 document: per workload verified|regressed|not-deployed|drifted|missing|insufficient-data, regressions (OOM kills, throttling), the live vs expected requested-resource change (estimate; billing unavailable), and suggested rollback values. It never changes the cluster or opens a PR. Report its numbers as given.",
			obj([]string{"baseline"}, map[string]any{
				"baseline": map[string]any{"type": "string", "description": "The PR body (e.g. from the Git host) or bare trikor.baseline/v1 JSON"},
				"window":   map[string]any{"type": "string", "description": "Post-change usage window, e.g. 24h (default 24h; cut to the time since the baseline was recorded)"},
			})},
		{"create_rightsizing_pr", prDesc,
			obj(nil, map[string]any{
				"namespaces": nsProp, "min_confidence": confProp, "min_saving": savProp,
				"workloads": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": `Only these workloads, as "namespace/name" (default in a dry run: all matching; required, at most --max-prs, when dry_run is false)`},
				"dry_run":   map[string]any{"type": "boolean", "description": "Print diffs without pushing or opening PRs (default true). Real PRs need dry_run: false and an explicit workloads list"},
			})},
	}
}

type toolResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func textResult(text string, isErr bool) toolResult {
	return toolResult{Content: []textContent{{Type: "text", Text: text}}, IsError: isErr}
}

// callTool runs one tool. Bad requests are JSON-RPC errors; failures while running a tool
// are reported in-band with isError=true so the model can read and react to them.
func (s *Server) callTool(ctx context.Context, params json.RawMessage) (any, *rpcError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Name == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "tools/call needs params {name, arguments}"}
	}
	run, ok := s.handlers()[p.Name]
	if !ok {
		return nil, &rpcError{Code: codeInvalidParams, Message: "unknown tool: " + p.Name}
	}
	args := p.Arguments
	if len(args) == 0 || bytes.Equal(args, []byte("null")) {
		args = json.RawMessage("{}")
	}
	out, err := run(ctx, args)
	var bad badArgsError
	switch {
	case errors.As(err, &bad):
		return nil, &rpcError{Code: codeInvalidParams, Message: bad.Error()}
	case err != nil:
		return textResult(err.Error(), true), nil
	}
	b, merr := json.MarshalIndent(out, "", "  ")
	if merr != nil {
		return nil, &rpcError{Code: codeInternal, Message: "encode tool result: " + merr.Error()}
	}
	return textResult(string(b), false), nil
}

type badArgsError struct{ msg string }

func (e badArgsError) Error() string { return e.msg }

type handler func(ctx context.Context, args json.RawMessage) (any, error)

func (s *Server) handlers() map[string]handler {
	return map[string]handler{
		"scan_cluster":          s.scanCluster,
		"list_recommendations":  s.listRecommendations,
		"explain_workload":      s.explainWorkload,
		"savings_summary":       s.savingsSummary,
		"create_rightsizing_pr": s.createPR,
		"check_manifests":       s.checkManifests,
		"verify_pr":             s.verifyPR,
	}
}

// decode strictly parses tool arguments: unknown keys are rejected so typos are not ignored.
func decode(args json.RawMessage, into any) error {
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return badArgsError{"invalid arguments: " + err.Error()}
	}
	return nil
}

type filterArgs struct {
	Namespaces    []string `json:"namespaces"`
	MinConfidence string   `json:"min_confidence"`
	MinSaving     *float64 `json:"min_saving"`
}

func (a filterArgs) filter(defaultConf domain.Confidence) (Filter, error) {
	conf := cmp.Or(domain.Confidence(a.MinConfidence), defaultConf)
	switch conf {
	case "", domain.Low, domain.Medium, domain.High:
	default:
		return Filter{}, badArgsError{fmt.Sprintf("min_confidence must be low|medium|high, got %q", a.MinConfidence)}
	}
	if a.MinSaving != nil && *a.MinSaving < 0 {
		return Filter{}, badArgsError{"min_saving must be >= 0"}
	}
	return Filter{Namespaces: a.Namespaces, MinSaving: a.MinSaving, Confidence: conf}, nil
}

func (s *Server) scanCluster(ctx context.Context, raw json.RawMessage) (any, error) {
	var a struct {
		Namespaces []string `json:"namespaces"`
	}
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	rows, err := s.Scanner.Scan(ctx, a.Namespaces)
	if err != nil {
		return nil, fmt.Errorf("scan: %w", err)
	}
	type nsWaste struct {
		Namespace       string  `json:"namespace"`
		Containers      int     `json:"containers"`
		IdleMonthlyCost float64 `json:"idle_monthly_cost"`
	}
	byNS := map[string]*nsWaste{}
	var total float64
	for _, r := range rows {
		n := byNS[r.Workload.Namespace]
		if n == nil {
			n = &nsWaste{Namespace: r.Workload.Namespace}
			byNS[r.Workload.Namespace] = n
		}
		n.Containers++
		n.IdleMonthlyCost += r.IdleMonthlyCost
		total += r.IdleMonthlyCost
	}
	summary := make([]nsWaste, 0, len(byNS))
	for _, n := range byNS {
		summary = append(summary, *n)
	}
	slices.SortFunc(summary, func(a, b nsWaste) int {
		return cmp.Or(cmp.Compare(b.IdleMonthlyCost, a.IdleMonthlyCost), cmp.Compare(a.Namespace, b.Namespace))
	})
	type row struct {
		Workload        string  `json:"workload"`
		Kind            string  `json:"kind"`
		Container       string  `json:"container"`
		Replicas        int32   `json:"replicas"`
		CPURequestMilli int64   `json:"cpu_request_milli"`
		MemRequestBytes int64   `json:"mem_request_bytes"`
		IdleMonthlyCost float64 `json:"idle_monthly_cost"`
	}
	out := make([]row, 0, len(rows))
	for _, r := range slices.SortedStableFunc(slices.Values(rows), func(a, b ScanRow) int {
		return cmp.Compare(b.IdleMonthlyCost, a.IdleMonthlyCost)
	}) {
		out = append(out, row{r.Workload.Namespace + "/" + r.Workload.Name, string(r.Workload.Kind), r.Container, r.Replicas, r.CPURequestMilli, r.MemRequestBytes, r.IdleMonthlyCost})
	}
	return map[string]any{
		"total_idle_monthly_cost": total,
		"by_namespace":            summary,
		"containers":              out,
	}, nil
}

func (s *Server) listRecommendations(ctx context.Context, raw json.RawMessage) (any, error) {
	var a struct {
		filterArgs
		Limit          int  `json:"limit"`
		IncludeSkipped bool `json:"include_skipped"`
	}
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	if a.Limit < 0 {
		return nil, badArgsError{"limit must be >= 1"}
	}
	f, err := a.filter("")
	if err != nil {
		return nil, err
	}
	shown, skipped, err := s.Recommender.Recommend(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("recommend: %w", err)
	}
	total := sumSavings(shown)
	count := len(shown)
	if a.Limit > 0 && len(shown) > a.Limit {
		shown = shown[:a.Limit]
	}
	out := map[string]any{
		"count":                 count,
		"total_monthly_savings": total,
		"recommendations":       nonNil(shown),
	}
	if a.IncludeSkipped {
		out["skipped"] = nonNil(skipped)
	}
	return out, nil
}

func (s *Server) explainWorkload(ctx context.Context, raw json.RawMessage) (any, error) {
	var a struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	}
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	if a.Namespace == "" || a.Name == "" {
		return nil, badArgsError{"namespace and name are required"}
	}
	shown, skipped, err := s.Recommender.Recommend(ctx, Filter{Namespaces: []string{a.Namespace}})
	if err != nil {
		return nil, fmt.Errorf("recommend: %w", err)
	}
	for _, r := range slices.Concat(shown, skipped) {
		if r.Workload.Namespace == a.Namespace && r.Workload.Name == a.Name {
			return explain(r), nil
		}
	}
	return nil, fmt.Errorf("workload %s/%s not found (check the namespace, name and exclude config)", a.Namespace, a.Name)
}

// explain turns a recommendation into plain facts: no numbers beyond those it already holds.
func explain(r domain.Recommendation) map[string]any {
	type container struct {
		Container string            `json:"container"`
		Current   domain.Resources  `json:"current"`
		Proposed  domain.Resources  `json:"proposed"`
		Usage     domain.UsageStats `json:"usage"`
		Reasons   []string          `json:"reasons"`
	}
	cs := make([]container, 0, len(r.Containers))
	for _, c := range r.Containers {
		cs = append(cs, container{c.Container, c.Current, c.Proposed, c.Usage, nonNil(c.Reasons)})
	}
	out := map[string]any{
		"workload":        r.Workload.String(),
		"skipped":         r.Skipped,
		"monthly_savings": r.MonthlySavings,
		"confidence":      r.Confidence,
		"containers":      cs,
	}
	if r.Skipped {
		out["skip_reason"] = string(r.SkipReason)
	}
	if r.ReportOnly != "" {
		out["report_only"] = r.ReportOnly // shown, but no PR is opened
	}
	return out
}

// summaryDesc and summaryProps offer group_by only when cost-allocation labels are configured.
func (s *Server) summaryDesc() string {
	d := "Total monthly savings and workload counts, overall and per namespace."
	if len(s.AllocationLabels) > 0 {
		d += " With group_by, also per cost-allocation label value (e.g. per team); workloads without the label are grouped as (unallocated)."
	}
	return d
}

func (s *Server) summaryProps() map[string]any {
	props := map[string]any{"namespaces": nsProp, "min_confidence": confProp, "min_saving": savProp}
	if len(s.AllocationLabels) > 0 {
		props["group_by"] = map[string]any{"type": "string", "enum": s.AllocationLabels,
			"description": "Also total by this cost-allocation label (configured costAllocation.labels only)"}
	}
	return props
}

type summaryArgs struct {
	filterArgs
	GroupBy string `json:"group_by"`
}

// Unallocated is the group of workloads without a value for the group_by label.
const Unallocated = "(unallocated)"

type groupTotal struct {
	Group     string  `json:"group"`
	Workloads int     `json:"workloads"`
	Savings   float64 `json:"monthly_savings"`
}

// groupSavings totals recs per value of key (missing → Unallocated, sorted last).
func groupSavings(recs []domain.Recommendation, key string) []groupTotal {
	by := map[string]*groupTotal{}
	for _, r := range recs {
		g := cmp.Or(r.Allocation[key], Unallocated)
		if by[g] == nil {
			by[g] = &groupTotal{Group: g}
		}
		by[g].Workloads++
		by[g].Savings += r.MonthlySavings
	}
	out := make([]groupTotal, 0, len(by))
	for _, g := range by {
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b groupTotal) int {
		au, bu := a.Group == Unallocated, b.Group == Unallocated
		if au != bu {
			if au {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(b.Savings, a.Savings), cmp.Compare(a.Group, b.Group))
	})
	return out
}

func (s *Server) savingsSummary(ctx context.Context, raw json.RawMessage) (any, error) {
	var a summaryArgs
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	if a.GroupBy != "" && !slices.Contains(s.AllocationLabels, a.GroupBy) {
		return nil, badArgsError{fmt.Sprintf("group_by must be one of the configured costAllocation.labels %v, got %q", s.AllocationLabels, a.GroupBy)}
	}
	f, err := a.filter("")
	if err != nil {
		return nil, err
	}
	shown, skipped, err := s.Recommender.Recommend(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("recommend: %w", err)
	}
	type nsTotal struct {
		Namespace string  `json:"namespace"`
		Workloads int     `json:"workloads"`
		Savings   float64 `json:"monthly_savings"`
	}
	byNS := map[string]*nsTotal{}
	for _, r := range shown {
		n := byNS[r.Workload.Namespace]
		if n == nil {
			n = &nsTotal{Namespace: r.Workload.Namespace}
			byNS[r.Workload.Namespace] = n
		}
		n.Workloads++
		n.Savings += r.MonthlySavings
	}
	list := make([]nsTotal, 0, len(byNS))
	for _, n := range byNS {
		list = append(list, *n)
	}
	slices.SortFunc(list, func(a, b nsTotal) int {
		return cmp.Or(cmp.Compare(b.Savings, a.Savings), cmp.Compare(a.Namespace, b.Namespace))
	})
	out := map[string]any{
		"total_monthly_savings": sumSavings(shown),
		"workloads":             len(shown),
		"skipped":               len(skipped),
		"by_namespace":          list,
	}
	if a.GroupBy != "" {
		out["group_by"] = a.GroupBy
		out["by_group"] = groupSavings(shown, a.GroupBy)
	}
	return out, nil
}

func (s *Server) createPR(ctx context.Context, raw json.RawMessage) (any, error) {
	if !s.AllowPR {
		return nil, ErrPRDisabled
	}
	if s.PR == nil {
		return nil, errors.New("create_rightsizing_pr is not configured: start the server with --repo")
	}
	var a struct {
		filterArgs
		Workloads []string `json:"workloads"`
		DryRun    *bool    `json:"dry_run"` // omitted = true: real PRs are asked for explicitly
	}
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	dryRun := a.DryRun == nil || *a.DryRun
	if !dryRun {
		limit := cmp.Or(s.MaxPRs, DefaultMaxPRs)
		switch {
		case len(a.Workloads) == 0:
			return nil, badArgsError{`real pull requests (dry_run: false) must name the workloads, as "namespace/name"`}
		case len(a.Workloads) > limit:
			return nil, badArgsError{fmt.Sprintf("real pull requests are limited to at most %d workloads per call (got %d; the operator sets --max-prs)", limit, len(a.Workloads))}
		}
	}
	for _, w := range a.Workloads {
		if ns, name, ok := strings.Cut(w, "/"); !ok || ns == "" || name == "" || strings.Contains(name, "/") {
			return nil, badArgsError{fmt.Sprintf(`workloads entries must look like "namespace/name", got %q`, w)}
		}
	}
	f, err := a.filter(domain.Medium) // PRs default to medium+ confidence, like `trikor pr`
	if err != nil {
		return nil, err
	}
	res, err := s.PR.CreatePRs(ctx, PRRequest{Filter: f, Workloads: a.Workloads, DryRun: dryRun})
	if err != nil {
		return nil, fmt.Errorf("create PRs: %w", err)
	}
	if res.Groups == nil {
		res.Groups = []PRGroupResult{}
	}
	return res, nil
}

func (s *Server) checkManifests(ctx context.Context, raw json.RawMessage) (any, error) {
	var a struct {
		Paths   []string `json:"paths"`
		BaseRef string   `json:"base_ref"`
		Before  string   `json:"before"`
		FailOn  string   `json:"fail_on"`
	}
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	switch a.FailOn {
	case "", "error", "warn", "none":
	default:
		return nil, badArgsError{fmt.Sprintf("fail_on must be error|warn|none, got %q", a.FailOn)}
	}
	if a.BaseRef != "" && a.Before != "" {
		return nil, badArgsError{"pass base_ref or before, not both"}
	}
	if strings.HasPrefix(a.BaseRef, "-") {
		return nil, badArgsError{fmt.Sprintf("base_ref %q is not a git ref", a.BaseRef)}
	}
	for _, p := range append(slices.Clone(a.Paths), a.Before) {
		if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "-") || slices.Contains(strings.Split(p, "/"), "..") {
			return nil, badArgsError{fmt.Sprintf("path %q must be relative and inside the check directory", p)}
		}
	}
	if s.Checker == nil {
		return nil, errors.New("check_manifests is not configured on this server")
	}
	doc, err := s.Checker.Check(ctx, CheckRequest{Paths: a.Paths, BaseRef: a.BaseRef, Before: a.Before, FailOn: a.FailOn})
	if err != nil {
		return nil, fmt.Errorf("check: %w", err)
	}
	return doc, nil
}

func (s *Server) verifyPR(ctx context.Context, raw json.RawMessage) (any, error) {
	var a struct {
		Baseline string `json:"baseline"`
		Window   string `json:"window"`
	}
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Baseline) == "" {
		return nil, badArgsError{"baseline is required: the body of the trikor PR"}
	}
	if len(a.Baseline) > MaxBaselineBytes {
		return nil, badArgsError{fmt.Sprintf("baseline is larger than %d bytes", MaxBaselineBytes)}
	}
	if s.Verifier == nil {
		return nil, errors.New("verify_pr is not configured on this server")
	}
	doc, err := s.Verifier.Verify(ctx, VerifyRequest{Baseline: a.Baseline, Window: a.Window})
	if err != nil {
		return nil, fmt.Errorf("verify: %w", err)
	}
	return doc, nil
}

func sumSavings(recs []domain.Recommendation) float64 {
	var t float64
	for _, r := range recs {
		t += r.MonthlySavings
	}
	return t
}

// nonNil makes empty slices marshal as [] rather than null.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// Package config loads, defaults, and validates .trikor.yaml.
package config

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/metrics"
	"github.com/trikorai/trikor/internal/quantity"
)

// DefaultFile is the config file name looked up in the working directory.
const DefaultFile = ".trikor.yaml"

// Config is the full .trikor.yaml schema (docs/architecture.md §13).
type Config struct {
	Prometheus Prometheus `yaml:"prometheus"`
	Window     Duration   `yaml:"window"`
	Namespaces Namespaces `yaml:"namespaces"`
	Kube       Kube       `yaml:"kube"`
	Policy     Policy     `yaml:"policy"`
	Git        Git        `yaml:"git"`
	Explain    Explain    `yaml:"explain"`
	Check      Check      `yaml:"check"`
	// CostAllocation groups waste and savings by team (or any label) instead of only namespace.
	CostAllocation CostAllocation `yaml:"costAllocation"`
	Helm           Helm           `yaml:"helm"`
	// Consolidation estimates whether recommendations free whole nodes (recommend, pr).
	Consolidation Consolidation `yaml:"consolidation"`
}

// Consolidation configures the node-consolidation estimate. It lists every node and every
// scheduled pod (read-only); without that permission the estimate says it is unavailable.
type Consolidation struct {
	Enabled bool `yaml:"enabled"` // default true
	// UtilizationThreshold: a node is a candidate when its requested CPU and memory are both
	// under this share of allocatable. 0.5 is Cluster Autoscaler's default; 1 = Karpenter-style.
	UtilizationThreshold float64 `yaml:"utilizationThreshold"`
	// Cluster Autoscaler's --skip-nodes-with-system-pods and --skip-nodes-with-local-storage
	// (both true by default there and here): such nodes are never counted as freeable.
	SkipNodesWithSystemPods   bool `yaml:"skipNodesWithSystemPods"`
	SkipNodesWithLocalStorage bool `yaml:"skipNodesWithLocalStorage"`
}

// Helm holds settings for Helm charts that are not in the GitOps repo.
type Helm struct {
	// PullRemoteCharts lets trikor download remote charts (ArgoCD spec.source.chart, Flux
	// OCIRepository/HelmRepository, from an https:// or oci:// repository) to find and validate
	// the values key. Off by default: trikor
	// then makes no outbound network calls besides Kubernetes, Prometheus and the Git host.
	PullRemoteCharts bool `yaml:"pullRemoteCharts"`
}

// maxAllocationLabels bounds how many label keys are copied onto every recommendation and
// exported as metric labels.
const maxAllocationLabels = 10

// CostAllocation names the label keys used to group costs, e.g. [team, app.kubernetes.io/part-of].
// The first key is the default group for reports.
type CostAllocation struct {
	Labels []string `yaml:"labels"`
	// NamespaceFallback uses the namespace's label when the workload has none (default true).
	NamespaceFallback bool `yaml:"namespaceFallback"`
}

// Kube holds cluster-access safety settings.
type Kube struct {
	// AllowedContexts is the kube-context allowlist. Empty context is always refused.
	// Default: ["kind-gitsize"]. Widen deliberately for non-lab use. The reserved name
	// "in-cluster" means the pod's own service account (Helm chart / `trikor serve` in a pod).
	AllowedContexts []string `yaml:"allowedContexts"`
}

// Prometheus configures the metrics source.
type Prometheus struct {
	URL string `yaml:"url"`
	// QueryConcurrency: queries in flight per container (12 per container; containers already
	// run 8 at a time, so at most 8 × this reach Prometheus at once). Default 4; 1..12.
	QueryConcurrency int `yaml:"queryConcurrency"`
	// Selector: label matchers added to every query, e.g. cluster="prod-1", for a Prometheus
	// (Mimir, Thanos, Grafana Cloud) that holds several clusters. "" = none.
	Selector string `yaml:"selector"`
	// Tenant: the X-Scope-OrgID header for a multi-tenant Mimir or Cortex. Not a secret.
	// Credentials are never read from this file: TRIKOR_PROMETHEUS_TOKEN, or
	// TRIKOR_PROMETHEUS_USERNAME and TRIKOR_PROMETHEUS_PASSWORD.
	Tenant string `yaml:"tenant"`
}

// Namespaces filters which namespaces are scanned.
type Namespaces struct {
	Include []string `yaml:"include"`
	Exclude []string `yaml:"exclude"`
}

// Policy holds the recommender's tunables (docs/architecture.md §8).
type Policy struct {
	CPUPercentile     int      `yaml:"cpuPercentile"`
	CPUHeadroom       float64  `yaml:"cpuHeadroom"`
	MemHeadroom       float64  `yaml:"memHeadroom"`
	MaxReductionPerPR float64  `yaml:"maxReductionPerPR"`
	MinCoverage       float64  `yaml:"minCoverage"`
	CPULimits         string   `yaml:"cpuLimits"`
	MinMonthlySaving  float64  `yaml:"minMonthlySaving"`
	MinChangePct      float64  `yaml:"minChangePct"`      // reductions smaller than this are noise
	ThrottleThreshold float64  `yaml:"throttleThreshold"` // above this throttle fraction CPU is not reduced
	MinCPU            Quantity `yaml:"minCPU"`            // floor for CPU requests, e.g. 10m
	RoundCPU          Quantity `yaml:"roundCPU"`          // CPU rounding step, e.g. 5m
	MinMemory         Quantity `yaml:"minMemory"`         // floor for memory requests, e.g. 32Mi
	RoundMemory       Quantity `yaml:"roundMemory"`       // memory rounding step, e.g. 8Mi
	// MissingRequests: leave (default) keeps containers without requests as they are; propose
	// suggests requests for them (it changes a BestEffort pod's QoS class to Burstable).
	MissingRequests string `yaml:"missingRequests"`
	// Profiles overlay the policy per workload kind (docs/architecture.md §8.1).
	Profiles Profiles `yaml:"profiles"`
}

// Profiles are per-kind overlays; only the fields a profile sets change.
type Profiles struct {
	Stateless Profile `yaml:"stateless"` // Deployments, DaemonSets
	Stateful  Profile `yaml:"stateful"`  // StatefulSets
	CronJob   Profile `yaml:"cronjob"`   // CronJobs and Jobs (always report-only in v0.1)
	JVM       Profile `yaml:"jvm"`       // any container with JVM heap flags
	GPU       Profile `yaml:"gpu"`       // any container requesting a GPU
}

// Profile is a partial Policy; nil fields are not set.
type Profile struct {
	CPUPercentile     *int      `yaml:"cpuPercentile"`
	CPUHeadroom       *float64  `yaml:"cpuHeadroom"`
	MemHeadroom       *float64  `yaml:"memHeadroom"`
	MaxReductionPerPR *float64  `yaml:"maxReductionPerPR"`
	MinCoverage       *float64  `yaml:"minCoverage"`
	CPULimits         *string   `yaml:"cpuLimits"`
	MinMonthlySaving  *float64  `yaml:"minMonthlySaving"`
	MinChangePct      *float64  `yaml:"minChangePct"`
	ThrottleThreshold *float64  `yaml:"throttleThreshold"`
	MinCPU            *Quantity `yaml:"minCPU"`
	RoundCPU          *Quantity `yaml:"roundCPU"`
	MinMemory         *Quantity `yaml:"minMemory"`
	RoundMemory       *Quantity `yaml:"roundMemory"`
	ReportOnly        *bool     `yaml:"reportOnly"` // compute and report, never open a PR
	MissingRequests   *string   `yaml:"missingRequests"`
}

// Quantity is a Kubernetes quantity string ("10m", "32Mi"), checked by Validate.
type Quantity string

// Milli returns the quantity in thousandths (CPU millicores); 0 if invalid.
func (q Quantity) Milli() int64 {
	v, err := quantity.Parse(string(q))
	if err != nil {
		return 0
	}
	return v.MilliValue()
}

// Bytes returns the quantity as a whole number (memory bytes); 0 if invalid.
func (q Quantity) Bytes() int64 {
	v, err := quantity.Parse(string(q))
	if err != nil {
		return 0
	}
	return v.Value()
}

// Check configures `trikor check`, the CI cost guardrail (docs/architecture.md §8.2). It needs
// no cluster: prices are static.
type Check struct {
	// FailOn: error (default) fails on error findings; warn also on warnings; none never fails.
	FailOn string `yaml:"failOn"`
	// MaxMonthlyIncrease is the budget for the whole change's net requested-resource cost
	// increase, in USD/month; nil = no budget. Exceeding it is an error.
	MaxMonthlyIncrease *float64 `yaml:"maxMonthlyIncrease"`
	// MaxWorkloadMonthlyIncrease is the same budget per workload; nil = none.
	MaxWorkloadMonthlyIncrease *float64 `yaml:"maxWorkloadMonthlyIncrease"`
	// DaemonSetNodes is how many nodes a DaemonSet is priced on (manifests do not say). Default 1.
	DaemonSetNodes int          `yaml:"daemonSetNodes"`
	Pricing        CheckPricing `yaml:"pricing"`
	Rules          CheckRules   `yaml:"rules"`
}

// CheckPricing sets the static unit prices: both rates, or an instance type priced from the
// embedded tables, or neither (the embedded GCP default family).
type CheckPricing struct {
	CPUCoreHour  float64 `yaml:"cpuCoreHour"` // USD per core-hour
	MemGiBHour   float64 `yaml:"memGiBHour"`  // USD per GiB-hour
	InstanceType string  `yaml:"instanceType"`
}

// CheckRules sets each rule's severity: error, warn or off.
type CheckRules struct {
	CostIncrease       string `yaml:"costIncrease"`       // a workload's requested-resource cost rises
	MissingRequests    string `yaml:"missingRequests"`    // a container has no CPU or memory request
	MissingMemoryLimit string `yaml:"missingMemoryLimit"` // a container has no memory limit
	MissingCPULimit    string `yaml:"missingCPULimit"`    // a container has no CPU limit
}

// Git configures where PRs are opened.
type Git struct {
	Provider string `yaml:"provider"`
	Repo     string `yaml:"repo"`
	Batch    string `yaml:"batch"`
}

// Explain configures the optional LLM explainer.
type Explain struct {
	Enabled bool   `yaml:"enabled"`
	Redact  bool   `yaml:"redact"`
	Model   string `yaml:"model"` // empty → explain.DefaultModel when enabled
}

// Default returns the built-in defaults; a config file only overrides what it sets.
func Default() Config {
	return Config{
		Window:     Duration(14 * 24 * time.Hour),
		Namespaces: Namespaces{Exclude: []string{"kube-system", "kube-public", "kube-node-lease"}},
		Policy: Policy{
			CPUPercentile:     95,
			CPUHeadroom:       0.15,
			MemHeadroom:       0.20,
			MaxReductionPerPR: 0.5,
			MinCoverage:       0.8,
			CPULimits:         "keep-ratio",
			MinMonthlySaving:  5,
			MinChangePct:      0.10,
			ThrottleThreshold: 0.05,
			MinCPU:            "10m",
			RoundCPU:          "5m",
			MinMemory:         "32Mi",
			RoundMemory:       "8Mi",
			MissingRequests:   "leave",
		},
		Kube:           Kube{AllowedContexts: []string{"kind-gitsize"}},
		Prometheus:     Prometheus{QueryConcurrency: 4},
		CostAllocation: CostAllocation{NamespaceFallback: true},
		Consolidation:  Consolidation{Enabled: true, UtilizationThreshold: 0.5, SkipNodesWithSystemPods: true, SkipNodesWithLocalStorage: true},
		Git:            Git{Provider: "github", Batch: "per-file"},
		Explain:        Explain{Enabled: false, Redact: true},
		Check: Check{
			FailOn:         "error",
			DaemonSetNodes: 1,
			Rules:          CheckRules{CostIncrease: "warn", MissingRequests: "error", MissingMemoryLimit: "warn", MissingCPULimit: "off"},
		},
	}
}

// Load decodes YAML from r on top of the defaults and validates the result.
// Unknown keys are rejected so typos don't silently fall back to defaults.
func Load(r io.Reader) (Config, error) {
	cfg := Default()
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid config: %w", err)
	}
	return cfg, nil
}

// LoadFile loads path. If the file is missing and mustExist is false, defaults are returned.
func LoadFile(path string, mustExist bool) (Config, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) && !mustExist {
		return Default(), nil
	}
	if err != nil {
		return Config{}, fmt.Errorf("open config %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	cfg, err := Load(f)
	if err != nil {
		return Config{}, fmt.Errorf("load %s: %w", path, err)
	}
	return cfg, nil
}

// Validate reports every invalid field at once.
func (c Config) Validate() error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}
	check(c.Window > 0, "window must be > 0")
	check(c.Prometheus.QueryConcurrency >= 1 && c.Prometheus.QueryConcurrency <= 12,
		"prometheus.queryConcurrency must be 1..12 (queries in flight per container), got %d", c.Prometheus.QueryConcurrency)
	validatePolicy("policy", c.Policy.asProfile(), check)
	ps := c.Policy.Profiles
	for _, pr := range []struct {
		name string
		p    Profile
	}{{"stateless", ps.Stateless}, {"stateful", ps.Stateful}, {"cronjob", ps.CronJob}, {"jvm", ps.JVM}, {"gpu", ps.GPU}} {
		validatePolicy("policy.profiles."+pr.name, pr.p, check)
	}
	check(ps.CronJob.ReportOnly == nil || *ps.CronJob.ReportOnly, "policy.profiles.cronjob.reportOnly: CronJobs and Jobs are always report-only in v0.1")
	validateCheck(c.Check, check)
	validateAllocation(c.CostAllocation, check)
	check(c.Consolidation.UtilizationThreshold > 0 && c.Consolidation.UtilizationThreshold <= 1,
		"consolidation.utilizationThreshold must be > 0 and <= 1 (0.5 = Cluster Autoscaler's default), got %v", c.Consolidation.UtilizationThreshold)
	check(oneOf(c.Git.Provider, "github", "gitlab"), "git.provider must be github|gitlab, got %q", c.Git.Provider)
	check(oneOf(c.Git.Batch, "per-file", "per-workload", "per-namespace"), "git.batch must be per-file|per-workload|per-namespace, got %q", c.Git.Batch)
	check(len(c.Kube.AllowedContexts) > 0, "kube.allowedContexts must list at least one context")
	for _, ctx := range c.Kube.AllowedContexts {
		check(ctx != "", "kube.allowedContexts must not contain an empty string")
	}
	if c.Prometheus.URL != "" {
		u, err := url.Parse(c.Prometheus.URL)
		check(err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "", "prometheus.url must be an http(s) URL, got %q", c.Prometheus.URL)
		check(err != nil || u.User == nil, "prometheus.url must not contain credentials: set TRIKOR_PROMETHEUS_USERNAME and TRIKOR_PROMETHEUS_PASSWORD (or TRIKOR_PROMETHEUS_TOKEN) instead")
	}
	return errors.Join(errs...)
}

// asProfile views the base policy as a fully set Profile, so one validator covers both.
func (p Policy) asProfile() Profile {
	return Profile{
		CPUPercentile: &p.CPUPercentile, CPUHeadroom: &p.CPUHeadroom, MemHeadroom: &p.MemHeadroom,
		MaxReductionPerPR: &p.MaxReductionPerPR, MinCoverage: &p.MinCoverage, CPULimits: &p.CPULimits,
		MinMonthlySaving: &p.MinMonthlySaving, MinChangePct: &p.MinChangePct, ThrottleThreshold: &p.ThrottleThreshold,
		MinCPU: &p.MinCPU, RoundCPU: &p.RoundCPU, MinMemory: &p.MinMemory, RoundMemory: &p.RoundMemory,
		MissingRequests: &p.MissingRequests,
	}
}

// validatePolicy checks every field p sets; prefix names it in errors ("policy.profiles.jvm").
func validatePolicy(prefix string, p Profile, check func(bool, string, ...any)) {
	frac := func(name string, v *float64) {
		if v != nil {
			check(*v >= 0 && *v <= 1, "%s.%s must be 0..1, got %v", prefix, name, *v)
		}
	}
	if v := p.CPUPercentile; v != nil {
		check(*v == 50 || *v == 95 || *v == 99, "%s.cpuPercentile must be 50, 95, or 99, got %d", prefix, *v)
	}
	frac("cpuHeadroom", p.CPUHeadroom)
	frac("memHeadroom", p.MemHeadroom)
	if v := p.MaxReductionPerPR; v != nil {
		check(*v > 0 && *v <= 1, "%s.maxReductionPerPR must be in (0,1], got %v", prefix, *v)
	}
	frac("minCoverage", p.MinCoverage)
	if v := p.MinMonthlySaving; v != nil {
		check(*v >= 0, "%s.minMonthlySaving must be >= 0, got %v", prefix, *v)
	}
	if v := p.MissingRequests; v != nil {
		check(oneOf(*v, "leave", "propose"), "%s.missingRequests must be leave|propose, got %q", prefix, *v)
	}
	if v := p.CPULimits; v != nil {
		check(oneOf(*v, "keep-ratio", "remove", "match-request"), "%s.cpuLimits must be keep-ratio|remove|match-request, got %q", prefix, *v)
	}
	frac("minChangePct", p.MinChangePct)
	frac("throttleThreshold", p.ThrottleThreshold)
	qty := func(name string, v *Quantity, positive bool) {
		if v == nil {
			return
		}
		q, err := quantity.Parse(string(*v))
		switch {
		case err != nil:
			check(false, "%s.%s: %v", prefix, name, err)
		case positive:
			check(q.Sign() > 0, "%s.%s must be > 0, got %q", prefix, name, *v)
		default:
			check(q.Sign() >= 0, "%s.%s must be >= 0, got %q", prefix, name, *v)
		}
	}
	qty("minCPU", p.MinCPU, false)
	qty("roundCPU", p.RoundCPU, true)
	qty("minMemory", p.MinMemory, false)
	qty("roundMemory", p.RoundMemory, true)
}

func validateCheck(c Check, check func(bool, string, ...any)) {
	check(oneOf(c.FailOn, "error", "warn", "none"), "check.failOn must be error|warn|none, got %q", c.FailOn)
	for _, b := range []struct {
		name string
		v    *float64
	}{{"maxMonthlyIncrease", c.MaxMonthlyIncrease}, {"maxWorkloadMonthlyIncrease", c.MaxWorkloadMonthlyIncrease}} {
		check(b.v == nil || *b.v >= 0, "check.%s must be >= 0, got %v", b.name, deref(b.v))
	}
	check(c.DaemonSetNodes >= 1, "check.daemonSetNodes must be >= 1, got %d", c.DaemonSetNodes)
	check(c.DaemonSetNodes <= math.MaxInt32, "check.daemonSetNodes must be <= %d, got %d", math.MaxInt32, c.DaemonSetNodes)
	p := c.Pricing
	check(p.CPUCoreHour >= 0 && p.MemGiBHour >= 0, "check.pricing rates must be >= 0")
	check((p.CPUCoreHour == 0) == (p.MemGiBHour == 0), "check.pricing: set both cpuCoreHour and memGiBHour, or neither")
	check(p.InstanceType == "" || p.CPUCoreHour == 0, "check.pricing: set rates or instanceType, not both")
	r := c.Rules
	for _, rule := range []struct{ name, v string }{
		{"costIncrease", r.CostIncrease}, {"missingRequests", r.MissingRequests},
		{"missingMemoryLimit", r.MissingMemoryLimit}, {"missingCPULimit", r.MissingCPULimit},
	} {
		check(oneOf(rule.v, "error", "warn", "off"), "check.rules.%s must be error|warn|off, got %q", rule.name, rule.v)
	}
}

func deref(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func oneOf(v string, allowed ...string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

// Duration is a time.Duration that also accepts a "d" (days) suffix, e.g. "14d".
type Duration time.Duration

// ParseDuration parses Go durations ("36h") plus whole days ("14d").
func ParseDuration(s string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", s, err)
	}
	return d, nil
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseDuration(n.Value)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// String renders whole days as "Nd", otherwise Go duration syntax.
func (d Duration) String() string {
	td := time.Duration(d)
	if td > 0 && td%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", td/(24*time.Hour))
	}
	return td.String()
}

// validateAllocation: real label keys, no duplicates, and no two keys that would become the same
// Prometheus label name in trikor serve's trikor_workload_allocation series.
func validateAllocation(a CostAllocation, check func(bool, string, ...any)) {
	check(len(a.Labels) <= maxAllocationLabels, "costAllocation.labels: at most %d keys, got %d", maxAllocationLabels, len(a.Labels))
	seen := map[string]string{} // metric label name → key
	for _, k := range a.Labels {
		if k == "" {
			check(false, "costAllocation.labels must not contain an empty key")
			continue
		}
		errs := validation.IsQualifiedName(k)
		check(len(errs) == 0, "costAllocation.labels: %q is not a valid label key: %s", k, strings.Join(errs, "; "))
		name := metrics.LabelName(k)
		if prev, ok := seen[name]; ok {
			if prev == k {
				check(false, "costAllocation.labels: duplicate key %q", k)
			} else {
				check(false, "costAllocation.labels: %q and %q become the same metric label %s", prev, k, name)
			}
			continue
		}
		seen[name] = k
	}
}

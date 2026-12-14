// Package config loads, defaults, and validates .gitsize.yaml.
package config

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// DefaultFile is the config file name looked up in the working directory.
const DefaultFile = ".gitsize.yaml"

// Config is the full .gitsize.yaml schema (docs/architecture.md §13).
type Config struct {
	Prometheus Prometheus `yaml:"prometheus"`
	Window     Duration   `yaml:"window"`
	Namespaces Namespaces `yaml:"namespaces"`
	Kube       Kube       `yaml:"kube"`
	Policy     Policy     `yaml:"policy"`
	Git        Git        `yaml:"git"`
	Explain    Explain    `yaml:"explain"`
}

// Kube holds cluster-access safety settings.
type Kube struct {
	// AllowedContexts is the kube-context allowlist. Empty context is always refused.
	// Default: ["kind-gitsize"]. Widen deliberately for CronJob / non-lab use.
	AllowedContexts []string `yaml:"allowedContexts"`
}

// Prometheus configures the metrics source.
type Prometheus struct {
	URL string `yaml:"url"`
}

// Namespaces filters which namespaces are scanned.
type Namespaces struct {
	Include []string `yaml:"include"`
	Exclude []string `yaml:"exclude"`
}

// Policy holds the recommender's tunables (docs/architecture.md §8).
type Policy struct {
	CPUPercentile     int     `yaml:"cpuPercentile"`
	CPUHeadroom       float64 `yaml:"cpuHeadroom"`
	MemHeadroom       float64 `yaml:"memHeadroom"`
	MaxReductionPerPR float64 `yaml:"maxReductionPerPR"`
	MinCoverage       float64 `yaml:"minCoverage"`
	CPULimits         string  `yaml:"cpuLimits"`
	MinMonthlySaving  float64 `yaml:"minMonthlySaving"`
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
		},
		Kube:    Kube{AllowedContexts: []string{"kind-gitsize"}},
		Git:     Git{Provider: "github", Batch: "per-file"},
		Explain: Explain{Enabled: false, Redact: true},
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
	p := c.Policy
	check(c.Window > 0, "window must be > 0")
	check(p.CPUPercentile == 50 || p.CPUPercentile == 95 || p.CPUPercentile == 99, "policy.cpuPercentile must be 50, 95, or 99, got %d", p.CPUPercentile)
	check(p.CPUHeadroom >= 0 && p.CPUHeadroom <= 1, "policy.cpuHeadroom must be 0..1, got %v", p.CPUHeadroom)
	check(p.MemHeadroom >= 0 && p.MemHeadroom <= 1, "policy.memHeadroom must be 0..1, got %v", p.MemHeadroom)
	check(p.MaxReductionPerPR > 0 && p.MaxReductionPerPR <= 1, "policy.maxReductionPerPR must be in (0,1], got %v", p.MaxReductionPerPR)
	check(p.MinCoverage >= 0 && p.MinCoverage <= 1, "policy.minCoverage must be 0..1, got %v", p.MinCoverage)
	check(p.MinMonthlySaving >= 0, "policy.minMonthlySaving must be >= 0, got %v", p.MinMonthlySaving)
	check(oneOf(p.CPULimits, "keep-ratio", "remove", "match-request"), "policy.cpuLimits must be keep-ratio|remove|match-request, got %q", p.CPULimits)
	check(oneOf(c.Git.Provider, "github", "gitlab"), "git.provider must be github|gitlab, got %q", c.Git.Provider)
	check(oneOf(c.Git.Batch, "per-file", "per-workload", "per-namespace"), "git.batch must be per-file|per-workload|per-namespace, got %q", c.Git.Batch)
	check(len(c.Kube.AllowedContexts) > 0, "kube.allowedContexts must list at least one context")
	for _, ctx := range c.Kube.AllowedContexts {
		check(ctx != "", "kube.allowedContexts must not contain an empty string")
	}
	if c.Prometheus.URL != "" {
		u, err := url.Parse(c.Prometheus.URL)
		check(err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "", "prometheus.url must be an http(s) URL, got %q", c.Prometheus.URL)
	}
	return errors.Join(errs...)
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

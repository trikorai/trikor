package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultIsValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatalf("Default().Validate() = %v", err)
	}
}

func TestLoad(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string // substring; "" = no error
		check   func(t *testing.T, c Config)
	}{
		{
			name: "empty file gives defaults",
			yaml: "",
			check: func(t *testing.T, c Config) {
				if c.Policy.CPUHeadroom != 0.15 || time.Duration(c.Window) != 14*24*time.Hour {
					t.Errorf("defaults not applied: %+v", c)
				}
			},
		},
		{
			name: "overrides keep other defaults",
			yaml: "window: 7d\npolicy:\n  memHeadroom: 0.3\nprometheus:\n  url: http://localhost:9090\n",
			check: func(t *testing.T, c Config) {
				if time.Duration(c.Window) != 7*24*time.Hour {
					t.Errorf("window = %v", c.Window)
				}
				if c.Policy.MemHeadroom != 0.3 || c.Policy.CPUHeadroom != 0.15 {
					t.Errorf("policy = %+v", c.Policy)
				}
				if c.Explain.Enabled || !c.Explain.Redact {
					t.Errorf("explain defaults = %+v", c.Explain)
				}
			},
		},
		{
			name: "explain model and enable",
			yaml: "explain:\n  enabled: true\n  redact: false\n  model: claude-test\n",
			check: func(t *testing.T, c Config) {
				if !c.Explain.Enabled || c.Explain.Redact || c.Explain.Model != "claude-test" {
					t.Errorf("explain = %+v", c.Explain)
				}
			},
		},
		{
			name: "kube allowedContexts",
			yaml: "kube:\n  allowedContexts: [kind-gitsize, staging]\n",
			check: func(t *testing.T, c Config) {
				if len(c.Kube.AllowedContexts) != 2 || c.Kube.AllowedContexts[1] != "staging" {
					t.Errorf("kube = %+v", c.Kube)
				}
			},
		},
		{
			name: "costAllocation defaults: no labels, namespace fallback on",
			yaml: "",
			check: func(t *testing.T, c Config) {
				if len(c.CostAllocation.Labels) != 0 || !c.CostAllocation.NamespaceFallback {
					t.Errorf("costAllocation = %+v", c.CostAllocation)
				}
			},
		},
		{
			name: "costAllocation labels",
			yaml: "costAllocation:\n  labels: [team, app.kubernetes.io/part-of]\n  namespaceFallback: false\n",
			check: func(t *testing.T, c Config) {
				if len(c.CostAllocation.Labels) != 2 || c.CostAllocation.Labels[1] != "app.kubernetes.io/part-of" || c.CostAllocation.NamespaceFallback {
					t.Errorf("costAllocation = %+v", c.CostAllocation)
				}
			},
		},
		{name: "costAllocation empty key", yaml: "costAllocation:\n  labels: [\"\"]\n", wantErr: "costAllocation.labels"},
		{name: "costAllocation invalid key", yaml: "costAllocation:\n  labels: [\"team name\"]\n", wantErr: "not a valid label key"},
		{name: "costAllocation duplicate key", yaml: "costAllocation:\n  labels: [team, team]\n", wantErr: "duplicate"},
		{name: "costAllocation keys colliding as metric labels", yaml: "costAllocation:\n  labels: [app.tier, app_tier]\n", wantErr: "same metric label"},
		{name: "costAllocation too many keys", yaml: "costAllocation:\n  labels: [a, b, c, d, e, f, g, h, i, j, k]\n", wantErr: "at most 10"},
		{
			name: "consolidation defaults: on, Cluster Autoscaler's 50% threshold",
			yaml: "",
			check: func(t *testing.T, c Config) {
				if !c.Consolidation.Enabled || c.Consolidation.UtilizationThreshold != 0.5 ||
					!c.Consolidation.SkipNodesWithSystemPods || !c.Consolidation.SkipNodesWithLocalStorage {
					t.Errorf("consolidation = %+v", c.Consolidation)
				}
			},
		},
		{
			name: "consolidation for Karpenter, or off",
			yaml: "consolidation:\n  enabled: false\n  utilizationThreshold: 1\n",
			check: func(t *testing.T, c Config) {
				if c.Consolidation.Enabled || c.Consolidation.UtilizationThreshold != 1 {
					t.Errorf("consolidation = %+v", c.Consolidation)
				}
			},
		},
		{
			name: "consolidation mirrors an autoscaler that evicts system pods and local storage",
			yaml: "consolidation:\n  skipNodesWithSystemPods: false\n  skipNodesWithLocalStorage: false\n",
			check: func(t *testing.T, c Config) {
				if c.Consolidation.SkipNodesWithSystemPods || c.Consolidation.SkipNodesWithLocalStorage || !c.Consolidation.Enabled {
					t.Errorf("consolidation = %+v", c.Consolidation)
				}
			},
		},
		{
			name: "prometheus.queryConcurrency: default 4, settable",
			yaml: "prometheus:\n  queryConcurrency: 2\n",
			check: func(t *testing.T, c Config) {
				if c.Prometheus.QueryConcurrency != 2 {
					t.Errorf("queryConcurrency = %d", c.Prometheus.QueryConcurrency)
				}
				if d := Default(); d.Prometheus.QueryConcurrency != 4 {
					t.Errorf("default = %d", d.Prometheus.QueryConcurrency)
				}
			},
		},
		{name: "prometheus.queryConcurrency 0", yaml: "prometheus:\n  queryConcurrency: 0\n", wantErr: "prometheus.queryConcurrency"},
		{name: "prometheus.queryConcurrency over 12", yaml: "prometheus:\n  queryConcurrency: 50\n", wantErr: "prometheus.queryConcurrency"},
		{name: "check.daemonSetNodes beyond int32", yaml: "check:\n  daemonSetNodes: 3000000000\n", wantErr: "check.daemonSetNodes"},
		{name: "consolidation threshold 0", yaml: "consolidation:\n  utilizationThreshold: 0\n", wantErr: "consolidation.utilizationThreshold"},
		{name: "consolidation threshold over 1", yaml: "consolidation:\n  utilizationThreshold: 50\n", wantErr: "consolidation.utilizationThreshold"},
		{
			name: "helm.pullRemoteCharts is off by default (no outbound network)",
			yaml: "",
			check: func(t *testing.T, c Config) {
				if c.Helm.PullRemoteCharts {
					t.Error("pullRemoteCharts must default to false")
				}
			},
		},
		{
			name: "helm.pullRemoteCharts opt-in",
			yaml: "helm:\n  pullRemoteCharts: true\n",
			check: func(t *testing.T, c Config) {
				if !c.Helm.PullRemoteCharts {
					t.Error("pullRemoteCharts not set")
				}
			},
		},
		{
			name: "missingRequests defaults to leave",
			yaml: "",
			check: func(t *testing.T, c Config) {
				if c.Policy.MissingRequests != "leave" {
					t.Errorf("missingRequests = %q", c.Policy.MissingRequests)
				}
			},
		},
		{
			name: "missingRequests propose, per profile too",
			yaml: "policy:\n  missingRequests: propose\n  profiles:\n    stateful:\n      missingRequests: leave\n",
			check: func(t *testing.T, c Config) {
				if c.Policy.MissingRequests != "propose" || c.Policy.Profiles.Stateful.MissingRequests == nil || *c.Policy.Profiles.Stateful.MissingRequests != "leave" {
					t.Errorf("policy = %+v", c.Policy)
				}
			},
		},
		{name: "missingRequests typo", yaml: "policy:\n  missingRequests: yes\n", wantErr: "missingRequests must be leave|propose"},
		{name: "missingRequests typo in a profile", yaml: "policy:\n  profiles:\n    jvm:\n      missingRequests: add\n", wantErr: "policy.profiles.jvm.missingRequests"},
		{name: "empty allowedContexts rejected", yaml: "kube:\n  allowedContexts: []\n", wantErr: "allowedContexts"},
		{name: "unknown key rejected", yaml: "policy:\n  cpuHedroom: 0.1\n", wantErr: "cpuHedroom"},
		{name: "bad window", yaml: "window: two weeks\n", wantErr: "invalid duration"},
		{name: "headroom out of range", yaml: "policy:\n  cpuHeadroom: 2\n", wantErr: "cpuHeadroom"},
		{name: "zero max reduction", yaml: "policy:\n  maxReductionPerPR: 0\n", wantErr: "maxReductionPerPR"},
		{name: "unsupported percentile", yaml: "policy:\n  cpuPercentile: 90\n", wantErr: "cpuPercentile"},
		{name: "bad cpuLimits", yaml: "policy:\n  cpuLimits: yolo\n", wantErr: "cpuLimits"},
		{name: "bad provider", yaml: "git:\n  provider: svn\n", wantErr: "git.provider"},
		{name: "bad prometheus url", yaml: "prometheus:\n  url: localhost:9090\n", wantErr: "prometheus.url"},
		{
			name:    "all errors reported together",
			yaml:    "policy:\n  cpuHeadroom: -1\n  memHeadroom: 5\n",
			wantErr: "memHeadroom",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Load(strings.NewReader(tt.yaml))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			tt.check(t, c)
		})
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.yaml")

	if _, err := LoadFile(missing, false); err != nil {
		t.Errorf("missing optional file: %v", err)
	}
	if _, err := LoadFile(missing, true); err == nil {
		t.Error("missing required file: want error")
	}

	p := filepath.Join(dir, "g.yaml")
	if err := os.WriteFile(p, []byte("window: 3d\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadFile(p, true)
	if err != nil || time.Duration(c.Window) != 72*time.Hour {
		t.Errorf("LoadFile = %v, %v", c.Window, err)
	}
}

func TestParseDuration(t *testing.T) {
	tests := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"14d", 14 * 24 * time.Hour, false},
		{"0d", 0, false},
		{"36h", 36 * time.Hour, false},
		{"90m", 90 * time.Minute, false},
		{"-1d", 0, true},
		{"1.5d", 0, true},
		{"d", 0, true},
		{"", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseDuration(tt.in)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("ParseDuration(%q) = %v, %v; want %v, err=%v", tt.in, got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestDurationString(t *testing.T) {
	if got := Duration(14 * 24 * time.Hour).String(); got != "14d" {
		t.Errorf("got %q, want 14d", got)
	}
	if got := Duration(36 * time.Hour).String(); got != "36h0m0s" {
		t.Errorf("got %q, want 36h0m0s", got)
	}
}

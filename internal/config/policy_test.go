package config

import (
	"strings"
	"testing"
)

// Every recommender tunable is in .trikor.yaml, with the recommender's defaults.
func TestAllTunablesHaveDefaults(t *testing.T) {
	p := Default().Policy
	if p.MinChangePct != 0.10 || p.ThrottleThreshold != 0.05 || p.MinCPU != "10m" || p.RoundCPU != "5m" ||
		p.MinMemory != "32Mi" || p.RoundMemory != "8Mi" {
		t.Errorf("defaults = %+v", p)
	}
	if p.MinCPU.Milli() != 10 || p.RoundMemory.Bytes() != 8<<20 {
		t.Errorf("quantities: %d %d", p.MinCPU.Milli(), p.RoundMemory.Bytes())
	}
}

func TestLoadProfiles(t *testing.T) {
	tests := []struct {
		name, yaml, wantErr string
		check               func(t *testing.T, c Config)
	}{
		{
			name: "profiles and tunables",
			yaml: `policy:
  minChangePct: 0.2
  roundMemory: 16Mi
  minCPU: 25m
  profiles:
    stateful:
      memHeadroom: 0.4
      maxReductionPerPR: 0.1
    jvm:
      minMemory: 256Mi
    gpu:
      reportOnly: false
`,
			check: func(t *testing.T, c Config) {
				p := c.Policy
				if p.MinChangePct != 0.2 || p.RoundMemory.Bytes() != 16<<20 || p.MinCPU.Milli() != 25 {
					t.Errorf("tunables = %+v", p)
				}
				s := p.Profiles.Stateful
				if *s.MemHeadroom != 0.4 || *s.MaxReductionPerPR != 0.1 || s.CPUHeadroom != nil {
					t.Errorf("stateful = %+v", s)
				}
				if p.Profiles.JVM.MinMemory.Bytes() != 256<<20 || *p.Profiles.GPU.ReportOnly {
					t.Errorf("jvm/gpu = %+v / %+v", p.Profiles.JVM, p.Profiles.GPU)
				}
			},
		},
		{name: "cronjob cannot leave report-only in v0.1", yaml: "policy:\n  profiles:\n    cronjob:\n      reportOnly: false\n", wantErr: "always report-only in v0.1"},
		{name: "unknown profile", yaml: "policy:\n  profiles:\n    batch: {}\n", wantErr: "batch"},
		{name: "profile values are validated", yaml: "policy:\n  profiles:\n    stateful:\n      memHeadroom: 2\n      cpuPercentile: 90\n", wantErr: "policy.profiles.stateful.memHeadroom must be 0..1"},
		{name: "profile percentile", yaml: "policy:\n  profiles:\n    jvm:\n      cpuPercentile: 90\n", wantErr: "policy.profiles.jvm.cpuPercentile must be 50, 95, or 99"},
		{name: "bad quantity", yaml: "policy:\n  minMemory: lots\n", wantErr: "policy.minMemory"},
		{name: "rounding must be positive", yaml: "policy:\n  roundCPU: 0m\n", wantErr: "policy.roundCPU must be > 0"},
		{name: "threshold range", yaml: "policy:\n  throttleThreshold: 1.5\n", wantErr: "policy.throttleThreshold must be 0..1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Load(strings.NewReader(tt.yaml))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tt.check(t, c)
		})
	}
}

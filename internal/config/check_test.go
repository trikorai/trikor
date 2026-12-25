package config

import (
	"strings"
	"testing"
)

func TestCheckDefaults(t *testing.T) {
	c := Default().Check
	r := c.Rules
	if c.FailOn != "error" || c.DaemonSetNodes != 1 || c.MaxMonthlyIncrease != nil || c.MaxWorkloadMonthlyIncrease != nil {
		t.Errorf("check = %+v", c)
	}
	if r.CostIncrease != "warn" || r.MissingRequests != "error" || r.MissingMemoryLimit != "warn" || r.MissingCPULimit != "off" {
		t.Errorf("rules = %+v", r)
	}
	if c.Pricing != (CheckPricing{}) {
		t.Errorf("pricing = %+v", c.Pricing)
	}
}

func TestLoadCheck(t *testing.T) {
	tests := []struct {
		name, yaml, wantErr string
		check               func(t *testing.T, c Check)
	}{
		{
			name: "all fields",
			yaml: `check:
  failOn: warn
  maxMonthlyIncrease: 50
  maxWorkloadMonthlyIncrease: 0
  daemonSetNodes: 12
  pricing:
    cpuCoreHour: 0.031
    memGiBHour: 0.0042
  rules:
    missingRequests: warn
    missingCPULimit: error
`,
			check: func(t *testing.T, c Check) {
				if c.FailOn != "warn" || *c.MaxMonthlyIncrease != 50 || *c.MaxWorkloadMonthlyIncrease != 0 || c.DaemonSetNodes != 12 {
					t.Errorf("check = %+v", c)
				}
				if c.Pricing.CPUCoreHour != 0.031 || c.Pricing.MemGiBHour != 0.0042 {
					t.Errorf("pricing = %+v", c.Pricing)
				}
				if c.Rules.MissingRequests != "warn" || c.Rules.MissingCPULimit != "error" || c.Rules.MissingMemoryLimit != "warn" {
					t.Errorf("rules = %+v (unset ones keep defaults)", c.Rules)
				}
			},
		},
		{name: "instance type", yaml: "check:\n  pricing:\n    instanceType: m5.large\n", check: func(t *testing.T, c Check) {
			if c.Pricing.InstanceType != "m5.large" {
				t.Errorf("pricing = %+v", c.Pricing)
			}
		}},
		{name: "rates need both", yaml: "check:\n  pricing:\n    cpuCoreHour: 0.03\n", wantErr: "check.pricing: set both cpuCoreHour and memGiBHour"},
		{name: "rates or instance type", yaml: "check:\n  pricing:\n    cpuCoreHour: 0.03\n    memGiBHour: 0.004\n    instanceType: e2-standard-4\n", wantErr: "not both"},
		{name: "negative rate", yaml: "check:\n  pricing:\n    cpuCoreHour: -1\n    memGiBHour: 0.004\n", wantErr: "must be >= 0"},
		{name: "negative budget", yaml: "check:\n  maxMonthlyIncrease: -5\n", wantErr: "check.maxMonthlyIncrease must be >= 0"},
		{name: "bad severity", yaml: "check:\n  rules:\n    missingRequests: fatal\n", wantErr: "check.rules.missingRequests must be error|warn|off"},
		{name: "bad failOn", yaml: "check:\n  failOn: off\n", wantErr: "check.failOn must be error|warn|none"},
		{name: "daemonset nodes", yaml: "check:\n  daemonSetNodes: 0\n", wantErr: "check.daemonSetNodes must be >= 1"},
		{name: "unknown key", yaml: "check:\n  budget: 5\n", wantErr: "budget"},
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
			tt.check(t, c.Check)
		})
	}
}

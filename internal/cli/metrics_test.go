package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/domain"
)

// Credentials come from the environment only; the selector is validated; credentials never go
// to a remote host over plain http.
func TestMetricsConfig(t *testing.T) {
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	tests := []struct {
		name    string
		cfg     config.Prometheus
		url     string
		env     map[string]string
		want    MetricsConfig
		wantErr string
	}{
		{name: "plain", url: "http://prom:9090", cfg: config.Prometheus{QueryConcurrency: 4},
			want: MetricsConfig{URL: "http://prom:9090", QueryConcurrency: 4}},
		{name: "selector and tenant", url: "https://mimir.example/prometheus", cfg: config.Prometheus{Selector: ` cluster = "prod-1" `, Tenant: "team-a"},
			want: MetricsConfig{URL: "https://mimir.example/prometheus", Selector: `cluster="prod-1"`, Tenant: "team-a"}},
		{name: "bearer token over https", url: "https://prom.example", env: map[string]string{"TRIKOR_PROMETHEUS_TOKEN": "t0k"},
			want: MetricsConfig{URL: "https://prom.example", BearerToken: "t0k"}},
		{name: "basic auth (Grafana Cloud)", url: "https://prometheus-prod-01.grafana.net/api/prom",
			env:  map[string]string{"TRIKOR_PROMETHEUS_USERNAME": "12345", "TRIKOR_PROMETHEUS_PASSWORD": "glc_x"},
			want: MetricsConfig{URL: "https://prometheus-prod-01.grafana.net/api/prom", Username: "12345", Password: "glc_x"}},
		{name: "credentials over http to a port-forward", url: "http://localhost:9090", env: map[string]string{"TRIKOR_PROMETHEUS_TOKEN": "t0k"},
			want: MetricsConfig{URL: "http://localhost:9090", BearerToken: "t0k"}},
		{name: "credentials over http to 127.0.0.1", url: "http://127.0.0.1:9090", env: map[string]string{"TRIKOR_PROMETHEUS_TOKEN": "t0k"},
			want: MetricsConfig{URL: "http://127.0.0.1:9090", BearerToken: "t0k"}},
		{name: "credentials over http to a remote host", url: "http://prom.internal:9090", env: map[string]string{"TRIKOR_PROMETHEUS_TOKEN": "t0k"},
			wantErr: "over plain http"},
		{name: "token and basic auth together", url: "https://p", env: map[string]string{"TRIKOR_PROMETHEUS_TOKEN": "t", "TRIKOR_PROMETHEUS_USERNAME": "u", "TRIKOR_PROMETHEUS_PASSWORD": "p"},
			wantErr: "not both"},
		{name: "username without password", url: "https://p", env: map[string]string{"TRIKOR_PROMETHEUS_USERNAME": "u"},
			wantErr: "TRIKOR_PROMETHEUS_PASSWORD"},
		{name: "credentials in the URL", url: "https://user:secret@prom.example", wantErr: "must not contain credentials"},
		{name: "a selector that is not label matchers", url: "https://p", cfg: config.Prometheus{Selector: `up or vector(1)`}, wantErr: "prometheus.selector"},
		{name: "a tenant with a newline", url: "https://p", cfg: config.Prometheus{Tenant: "a\nb"}, wantErr: "prometheus.tenant"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := metricsConfig(tt.cfg, tt.url, env(tt.env))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "t0k") {
					t.Errorf("error leaks a credential: %v", err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("got %+v, %v\nwant %+v", got, err, tt.want)
			}
		})
	}
}

// gapMetrics is stubMetrics on a Prometheus missing some metric families.
type gapMetrics struct {
	stubMetrics
	missing []string
}

func (g gapMetrics) MissingMetrics(context.Context) ([]string, error) { return g.missing, nil }

func withGaps(missing ...string) Deps {
	return Deps{NewMetrics: func(MetricsConfig) MetricsSource { return gapMetrics{missing: missing} }}
}

// Missing metric families are checked before they are trusted: without usage the run stops;
// without throttling metrics CPU is not reduced; without OOM metrics memory is not; and every
// output says so.
func TestRecommendMissingMetrics(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	base := []string{"recommend", "--context", "kind-gitsize", "--prometheus", "http://p", "--confidence", "low", "--min-saving", "0"}

	_, err := runWith(t, withGaps("container_memory_working_set_bytes"), base...)
	if err == nil || !strings.Contains(err.Error(), "container_memory_working_set_bytes") || !strings.Contains(err.Error(), "cannot measure usage") {
		t.Errorf("missing usage metric: err = %v", err)
	}

	// kept reports whether checkout's CPU and memory requests are unchanged, and the gaps said.
	kept := func(deps Deps) (cpu, mem bool, gaps []string) {
		out, err := runWith(t, deps, append(base, "-o", "json-v1")...)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Assumptions struct {
				MetricGaps []string `json:"metric_gaps"`
			} `json:"assumptions"`
			Recommendations []struct {
				Workload struct {
					Name string `json:"name"`
				} `json:"workload"`
				Containers []struct {
					Proposed struct {
						CPURequest int64 `json:"cpu_request_millicores"`
						MemRequest int64 `json:"memory_request_bytes"`
					} `json:"proposed"`
					Current struct {
						CPURequest int64 `json:"cpu_request_millicores"`
						MemRequest int64 `json:"memory_request_bytes"`
					} `json:"current"`
				} `json:"containers"`
			} `json:"recommendations"`
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		for _, r := range doc.Recommendations {
			if r.Workload.Name == "checkout" {
				c := r.Containers[0]
				return c.Proposed.CPURequest == c.Current.CPURequest, c.Proposed.MemRequest == c.Current.MemRequest, doc.Assumptions.MetricGaps
			}
		}
		t.Fatalf("no checkout recommendation:\n%s", out)
		return false, false, nil
	}
	if cpu, mem, gaps := kept(withGaps()); cpu || mem || len(gaps) != 0 {
		t.Fatalf("baseline must reduce both with no gaps: cpu kept %v, mem kept %v, %q", cpu, mem, gaps)
	}
	cpu, mem, gaps := kept(withGaps("container_cpu_cfs_throttled_periods_total"))
	if !cpu || mem || len(gaps) != 1 || !strings.Contains(gaps[0], "CPU requests are not reduced") {
		t.Errorf("throttling metrics missing: want CPU kept, memory reduced, said: cpu %v mem %v %q", cpu, mem, gaps)
	}
	cpu, mem, gaps = kept(withGaps("kube_pod_container_status_last_terminated_reason", "kube_pod_owner"))
	if cpu || !mem || len(gaps) != 2 || !strings.Contains(strings.Join(gaps, "\n"), "matched by name alone") {
		t.Errorf("OOM and owner metrics missing: want memory kept, CPU reduced, both said: cpu %v mem %v %q", cpu, mem, gaps)
	}

	out, err := runWith(t, withGaps("container_cpu_cfs_periods_total"), base...)
	if err != nil || !strings.Contains(out, "Warning: Prometheus has no CPU throttling metrics") {
		t.Errorf("table output must warn:\n%v\n%s", err, out)
	}
	out, err = runWith(t, withGaps("container_cpu_cfs_periods_total"), "scan", "--context", "kind-gitsize", "--prometheus", "http://p")
	if err != nil || !strings.Contains(out, "Warning: Prometheus has no CPU throttling metrics") {
		t.Errorf("scan must warn:\n%v\n%s", err, out)
	}
}

// verify never calls a change verified when the metrics that would show its regression are
// missing: no OOM metrics, no throttling metrics → insufficient data (exit 3).
func TestVerifyMissingMetrics(t *testing.T) {
	t.Chdir(t.TempDir())
	healthy := domain.UsageStats{DataCoverage: 1, CPUP95Milli: 300, MemMaxBytes: 1 << 30}
	for _, missing := range []string{"kube_pod_container_status_last_terminated_reason", "container_cpu_cfs_throttled_periods_total"} {
		deps := Deps{NewMetrics: func(MetricsConfig) MetricsSource {
			return usageGaps{usageMetrics{healthy}, []string{missing}}
		}}
		out, err := runWith(t, deps, "verify", "--context", "kind-gitsize", "--prometheus", "http://p", "--baseline", verifyBaseline(t, beforeRes, liveRes))
		if exitCode(err) != ExitInconclusive || !strings.Contains(out, "insufficient data") || !strings.Contains(out, "Prometheus has no") {
			t.Errorf("%s missing: exit %d (%v)\n%s", missing, exitCode(err), err, out)
		}
	}
	// With all metrics present the same usage verifies.
	out, err := runWith(t, withUsage(healthy), "verify", "--context", "kind-gitsize", "--prometheus", "http://p", "--baseline", verifyBaseline(t, beforeRes, liveRes))
	if exitCode(err) != 0 {
		t.Errorf("all metrics present: exit %d (%v)\n%s", exitCode(err), err, out)
	}
}

// usageGaps is usageMetrics on a Prometheus missing some metric families.
type usageGaps struct {
	usageMetrics
	missing []string
}

func (g usageGaps) MissingMetrics(context.Context) ([]string, error) { return g.missing, nil }

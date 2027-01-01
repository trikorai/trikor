package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/trikorai/trikor/internal/collector/prom"
	"github.com/trikorai/trikor/internal/config"
)

// Environment variables for Prometheus credentials. They are never read from the config file.
const (
	envPromToken    = "TRIKOR_PROMETHEUS_TOKEN"
	envPromUsername = "TRIKOR_PROMETHEUS_USERNAME"
	envPromPassword = "TRIKOR_PROMETHEUS_PASSWORD"
)

// metricsConfig resolves how to reach Prometheus: the URL, prometheus.* and credentials from
// getenv. It refuses credentials in the URL, a token and basic auth together, a selector that
// is not plain label matchers, and credentials sent over plain http to anything but localhost.
func metricsConfig(c config.Prometheus, rawURL string, getenv func(string) string) (MetricsConfig, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return MetricsConfig{}, fmt.Errorf("prometheus URL must be an http(s) URL, got %q", redactURL(rawURL))
	}
	if u.User != nil {
		return MetricsConfig{}, fmt.Errorf("prometheus URL must not contain credentials: set %s and %s (or %s) instead", envPromUsername, envPromPassword, envPromToken)
	}
	sel, err := prom.ParseSelector(c.Selector)
	if err != nil {
		return MetricsConfig{}, err
	}
	if strings.IndexFunc(c.Tenant, unicode.IsControl) >= 0 {
		return MetricsConfig{}, errors.New("prometheus.tenant must not contain control characters")
	}
	mc := MetricsConfig{
		URL: rawURL, QueryConcurrency: c.QueryConcurrency, Selector: sel, Tenant: c.Tenant,
		BearerToken: getenv(envPromToken), Username: getenv(envPromUsername), Password: getenv(envPromPassword),
	}
	basic := mc.Username != "" || mc.Password != ""
	switch {
	case mc.BearerToken != "" && basic:
		return MetricsConfig{}, fmt.Errorf("set %s or %s/%s, not both", envPromToken, envPromUsername, envPromPassword)
	case basic && (mc.Username == "" || mc.Password == ""):
		return MetricsConfig{}, fmt.Errorf("%s and %s must be set together", envPromUsername, envPromPassword)
	}
	if (mc.BearerToken != "" || basic) && u.Scheme == "http" && !loopback(u.Hostname()) {
		return MetricsConfig{}, fmt.Errorf("refusing to send Prometheus credentials over plain http to %s: use https, or a port-forward to localhost", u.Host)
	}
	return mc, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// redactURL hides any password in a URL for error messages.
func redactURL(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Redacted()
	}
	return "(unparseable URL)"
}

// checkMetrics asks src which metric families Prometheus lacks, when it can tell. Without usage
// metrics nothing can be measured: the run stops. Other gaps are recorded (d.missingMetrics) and
// said in words (d.metricGaps); the recommender and verify fail closed on them.
func (d *clusterData) checkMetrics(ctx context.Context, src MetricsSource) error {
	p, ok := src.(MetricsPreflight)
	if !ok {
		return nil
	}
	missing, err := p.MissingMetrics(ctx)
	if err != nil {
		return err
	}
	var usage []string
	for _, m := range prom.UsageMetrics {
		if slices.Contains(missing, m) {
			usage = append(usage, m)
		}
	}
	if len(usage) > 0 {
		return fmt.Errorf("prometheus has no %s in the last 10 minutes: trikor cannot measure usage. Check the Prometheus URL and prometheus.selector, and that your collector (e.g. Grafana Alloy) keeps cAdvisor's container metrics", strings.Join(usage, " or "))
	}
	d.missingMetrics = missing
	d.metricGaps = metricGapNotes(missing)
	return nil
}

// metricsUnknown reports which guards lack their metrics: throttling (CPU is then never
// reduced) and OOM kills (memory is then never reduced).
func (d *clusterData) metricsUnknown() (throttle, oom bool) {
	has := func(ms []string) bool {
		return slices.ContainsFunc(ms, func(m string) bool { return slices.Contains(d.missingMetrics, m) })
	}
	return has(prom.ThrottleMetrics), has(prom.OOMMetrics)
}

// unobserved names the regressions verify cannot see for lack of metrics.
func (d *clusterData) unobserved() []string {
	throttle, oom := d.metricsUnknown()
	var out []string
	if throttle {
		out = append(out, "Prometheus has no CPU throttling metrics")
	}
	if oom {
		out = append(out, "Prometheus has no OOM-kill metrics")
	}
	return out
}

// metricGapNotes says what each missing family costs, one sentence per group.
func metricGapNotes(missing []string) []string {
	group := func(ms []string) []string {
		var out []string
		for _, m := range ms {
			if slices.Contains(missing, m) {
				out = append(out, m)
			}
		}
		return out
	}
	var notes []string
	if g := group(prom.ThrottleMetrics); len(g) > 0 {
		notes = append(notes, fmt.Sprintf("Prometheus has no CPU throttling metrics (%s): CPU requests are not reduced, and verify cannot see throttling. Keep them in your collector (e.g. Grafana Alloy's metric allowlist); cAdvisor exports them only for containers with a CPU limit", strings.Join(g, ", ")))
	}
	if g := group(prom.OOMMetrics); len(g) > 0 {
		notes = append(notes, fmt.Sprintf("Prometheus has no OOM-kill metrics (%s, from kube-state-metrics): memory requests and limits are not reduced, and verify cannot see OOM kills", strings.Join(g, ", ")))
	}
	if slices.Contains(missing, prom.OwnerMetric) {
		notes = append(notes, fmt.Sprintf("Prometheus has no %s (kube-state-metrics): pods are matched by name alone, so another controller's pods with a similar name may be counted", prom.OwnerMetric))
	}
	return notes
}

// writeWarnings writes one "Warning:" line per metric gap (human-readable outputs only; JSON
// carries them in assumptions.metric_gaps).
func writeWarnings(w io.Writer, gaps []string) {
	for _, g := range gaps {
		_, _ = fmt.Fprintf(w, "Warning: %s.\n", g)
	}
}

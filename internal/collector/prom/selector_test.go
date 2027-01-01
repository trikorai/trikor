package prom

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

func TestParseSelector(t *testing.T) {
	ok := map[string]string{
		`cluster="prod-1"`:                  `cluster="prod-1"`,
		` cluster = "prod-1" , env!="dev" `: `cluster="prod-1",env!="dev"`,
		`region=~"eu-.*"`:                   `region=~"eu-.*"`,
		`k8s_cluster!~"a\"b{1}"`:            `k8s_cluster!~"a\"b{1}"`,
		``:                                  ``,
	}
	for in, want := range ok {
		got, err := ParseSelector(in)
		if err != nil || got != want {
			t.Errorf("ParseSelector(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{
		`cluster`, `cluster=prod`, `{cluster="a"}`, `cluster="a" or vector(1)`, `__name__="up"`,
		`cluster="a"}) or (up{`, `1a="b"`, `cluster=="a"`, `cluster="a",,env="b"`, `cluster="unterminated`,
	} {
		if _, err := ParseSelector(bad); err == nil {
			t.Errorf("ParseSelector(%q) accepted", bad)
		}
	}
}

// recQuerier records every query it is asked.
type recQuerier struct{ got []string }

func (r *recQuerier) Query(_ context.Context, q string, _ time.Time) ([]Sample, error) {
	r.got = append(r.got, q)
	return nil, nil
}

// The selector reaches every series selector of every query, and never a brace inside a string.
func TestWithSelector(t *testing.T) {
	rec := &recQuerier{}
	q := WithSelector(rec, `cluster="prod-1"`)
	_, _ = q.Query(context.Background(), `sum(rate(container_cpu_usage_seconds_total{namespace="a",pod=~"x-[0-9]{3}"}[5m])) / count(up{})`, time.Time{})
	want := `sum(rate(container_cpu_usage_seconds_total{cluster="prod-1",namespace="a",pod=~"x-[0-9]{3}"}[5m])) / count(up{cluster="prod-1"})`
	if rec.got[0] != want {
		t.Errorf("got  %s\nwant %s", rec.got[0], want)
	}
	if WithSelector(rec, "") != rec {
		t.Error("an empty selector must return the querier unchanged")
	}
}

// Every metric in every query trikor sends has a series selector, so WithSelector filters all of
// them (a bare metric name would silently read every cluster).
func TestEveryMetricHasASelector(t *testing.T) {
	w := domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "api"}
	var qs []NamedQuery
	qs = append(qs, Queries(w, "app", time.Hour)...)
	qs = append(qs, BatchQueries("shop", time.Hour)...)
	qs = append(qs, GPUQueries(w, "app", time.Hour)...)
	qs = append(qs, preflightQueries()...)
	metric := regexp.MustCompile(`\b((?:container|kube|DCGM)_[A-Za-z0-9_]+)(.?)`)
	for _, q := range qs {
		for _, m := range metric.FindAllStringSubmatch(q.PromQL, -1) {
			if m[2] != "{" {
				t.Errorf("%s: metric %s without a selector in %s", q.Name, m[1], q.PromQL)
			}
		}
	}
}

// The tenant header and credentials are sent on every query; a token is a bearer token.
func TestClientAuthHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer srv.Close()
	for _, tt := range []struct {
		opts      ClientOptions
		auth, org string
	}{
		{ClientOptions{}, "", ""},
		{ClientOptions{Tenant: "team-a"}, "", "team-a"},
		{ClientOptions{BearerToken: "s3cret"}, "Bearer s3cret", ""},
		{ClientOptions{Username: "12345", Password: "glc_x", Tenant: "t"}, "Basic MTIzNDU6Z2xjX3g=", "t"},
	} {
		if _, err := NewClientWith(srv.URL, nil, tt.opts).Query(context.Background(), "up", time.Now()); err != nil {
			t.Fatal(err)
		}
		if got.Get("Authorization") != tt.auth || got.Get("X-Scope-OrgID") != tt.org {
			t.Errorf("%+v: Authorization %q, X-Scope-OrgID %q", tt.opts, got.Get("Authorization"), got.Get("X-Scope-OrgID"))
		}
	}
}

// A 401 names the likely fix without echoing any credential.
func TestClientUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("invalid token"))
	}))
	defer srv.Close()
	_, err := NewClientWith(srv.URL, nil, ClientOptions{BearerToken: "s3cret"}).Query(context.Background(), "up", time.Now())
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "TRIKOR_PROMETHEUS_") || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("err = %v", err)
	}
}

// MissingMetrics asks once per metric family whether any series exists (through the selector).
func TestMissingMetrics(t *testing.T) {
	present := map[string]bool{
		"container_cpu_usage_seconds_total": true, "container_memory_working_set_bytes": true,
		"container_cpu_cfs_periods_total": true, "kube_pod_container_status_restarts_total": true,
		"kube_pod_owner": true,
	}
	v := vecQuerier{}
	for _, q := range preflightQueries() {
		if present[q.Name] {
			v[q.PromQL] = []Sample{{Value: 12}}
		}
	}
	got, err := NewSource(v, nil).MissingMetrics(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := "container_cpu_cfs_throttled_periods_total,kube_pod_container_status_last_terminated_reason"
	if strings.Join(got, ",") != want {
		t.Errorf("missing = %v, want %s", got, want)
	}
}

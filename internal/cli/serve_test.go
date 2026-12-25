package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T) *server {
	t.Helper()
	t.Chdir(t.TempDir())
	deps := Deps{NewInventory: fakeInventory, NewMetrics: fakeMetrics, Rates: fakeRates}
	fl := &scanFlags{kubeContext: "kind-gitsize", promURL: "http://prom:9090", window: "7d"}
	return newServer(deps, fl, ".trikor.yaml", false, "lab", "v0.0.1", io.Discard)
}

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestServeEndpoints(t *testing.T) {
	metricsErr = nil
	s := newTestServer(t)
	h := s.handler()

	// Before the first scan: alive, not ready, metrics carry health only.
	if code, _ := get(t, h, "/healthz"); code != http.StatusOK {
		t.Errorf("/healthz = %d", code)
	}
	if code, _ := get(t, h, "/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("/readyz before scan = %d, want 503", code)
	}
	if _, body := get(t, h, "/metrics"); strings.Contains(body, "trikor_container_requests") {
		t.Errorf("no workload metrics before the first scan:\n%s", body)
	}

	if err := s.scanOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, h, "/readyz"); code != http.StatusOK {
		t.Errorf("/readyz after scan = %d", code)
	}
	code, body := get(t, h, "/metrics")
	if code != http.StatusOK {
		t.Fatalf("/metrics = %d", code)
	}
	for _, want := range []string{
		`trikor_last_scan_success{cluster="lab"} 1`,
		`trikor_scans_total{cluster="lab",result="success"} 1`,
		`trikor_container_requests{cluster="lab",container="api",kind="Deployment",namespace="shop",resource="cpu",workload="checkout"} 1`,
		`trikor_container_recommended_requests{cluster="lab",container="api"`,
		`trikor_container_idle_cost_monthly_dollars{cluster="lab",container="api",kind="Deployment",namespace="shop",workload="checkout"} 61.32`,
		`trikor_info{cluster="lab",version="v0.0.1",window="168h0m0s"} 1`,
		// frontend is skipped (saving under the minimum): bounded reason, current cost still exported.
		`trikor_workload_skipped{cluster="lab",kind="Deployment",namespace="shop",reason="below_min_saving",workload="frontend"} 1`,
		`trikor_container_requests{cluster="lab",container="web",kind="Deployment",namespace="shop",resource="cpu",workload="frontend"} 0.1`,
		`trikor_container_idle_cost_monthly_dollars{cluster="lab",container="web",kind="Deployment",namespace="shop",workload="frontend"} 2.19`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q:\n%s", want, body)
		}
	}
	if code, _ := get(t, h, "/nope"); code != http.StatusNotFound {
		t.Errorf("/nope = %d", code)
	}
}

// A failed scan keeps the last good numbers and flips the health gauges.
func TestServeScanErrorKeepsLastResult(t *testing.T) {
	metricsErr = nil
	s := newTestServer(t)
	if err := s.scanOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	metricsErr = errors.New("prometheus down")
	t.Cleanup(func() { metricsErr = nil })
	if err := s.scanOnce(context.Background()); err == nil {
		t.Fatal("want scan error")
	}
	_, body := get(t, s.handler(), "/metrics")
	for _, want := range []string{
		`trikor_last_scan_success{cluster="lab"} 0`,
		`trikor_scans_total{cluster="lab",result="error"} 1`,
		`trikor_scans_total{cluster="lab",result="success"} 1`,
		`workload="checkout"`, // last good result still served
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q:\n%s", want, body)
		}
	}
	if code, _ := get(t, s.handler(), "/readyz"); code != http.StatusOK {
		t.Errorf("/readyz = %d; stays ready once a scan succeeded", code)
	}
}

func TestServeNeedsPrometheus(t *testing.T) {
	s := newTestServer(t)
	s.fl.promURL = ""
	if err := s.scanOnce(context.Background()); err == nil || !strings.Contains(err.Error(), "prometheus") {
		t.Fatalf("err = %v, want prometheus hint", err)
	}
}

func TestServeLoopStopsOnCancel(t *testing.T) {
	metricsErr = nil
	s := newTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.run(ctx, "127.0.0.1:0", time.Hour, time.Minute) }()
	deadline := time.Now().Add(5 * time.Second)
	for !s.ready.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !s.ready.Load() {
		t.Fatal("first scan did not run at start")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop after cancel")
	}
}

func TestServeFlags(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"context required", []string{"serve", "--prometheus", "http://p"}, "context is required"},
		{"context must be allowed", []string{"serve", "--context", "prod", "--prometheus", "http://p"}, "not allowed"},
		{"interval too short", []string{"serve", "--context", "kind-gitsize", "--interval", "30s"}, "--interval"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			_, err := run(t, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

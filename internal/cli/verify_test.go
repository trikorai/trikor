package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/gitops"
	"github.com/trikorai/trikor/internal/schema"
)

// verifyBaseline claims shop/checkout went from before to expected (container "api").
func verifyBaseline(t *testing.T, before, expected domain.Resources) string {
	t.Helper()
	rec := domain.Recommendation{
		Workload:   domain.WorkloadRef{Cluster: "kind-gitsize", Namespace: "shop", Kind: domain.Deployment, Name: "checkout"},
		Confidence: domain.High, MonthlySavings: 40,
		Containers: []domain.ContainerRec{{Container: "api", Current: before, Proposed: expected,
			Usage: domain.UsageStats{Window: 14 * 24 * time.Hour, DataCoverage: 1, CPUP95Milli: 200, MemMaxBytes: 1 << 30}}},
	}
	m, err := schema.BaselineMarker(schema.NewBaseline("abc123def456", []domain.Recommendation{rec}, time.Now().Add(-48*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "pr.md")
	writeFile(t, p, "## Summary\n\nsome PR\n\n"+m+"\n")
	return p
}

// The stub inventory's live checkout/api: 1000m, 2Gi request, 2Gi limit, 3 replicas.
var (
	liveRes   = domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 2 << 30, MemLimitBytes: 2 << 30}
	beforeRes = domain.Resources{CPURequestMilli: 2000, MemRequestBytes: 4 << 30, MemLimitBytes: 4 << 30}
)

// usageMetrics returns u for checkout and full coverage for the rest.
type usageMetrics struct{ u domain.UsageStats }

func (m usageMetrics) Usage(_ context.Context, w domain.WorkloadRef, _ string, window time.Duration) (domain.UsageStats, error) {
	if w.Name == "checkout" {
		u := m.u
		u.Window = window
		return u, nil
	}
	return domain.UsageStats{Window: window, DataCoverage: 1}, nil
}

func withUsage(u domain.UsageStats) Deps {
	return Deps{NewMetrics: func(MetricsConfig) MetricsSource { return usageMetrics{u} }}
}

func TestVerify(t *testing.T) {
	t.Chdir(t.TempDir())
	healthy := domain.UsageStats{DataCoverage: 1, CPUP95Milli: 300, MemMaxBytes: 1 << 30}
	oom := healthy
	oom.OOMKills, oom.Restarts = 2, 2
	tests := []struct {
		name     string
		deps     Deps
		base     string
		args     []string
		wantCode int
		want     []string
	}{
		{
			name: "deployed and healthy", deps: withUsage(healthy), base: verifyBaseline(t, beforeRes, liveRes), wantCode: 0,
			want: []string{
				"trikor verify: VERIFIED — baseline abc123def456", "window 24h0m0s",
				"1 workload(s): 1 verified, 0 regressed",
				"Requests at live replicas: expected -3.00 CPU, -6.00 GiB; live -3.00 CPU, -6.00 GiB",
				"Saving of the live change: $83.22/month at today's prices (the PR estimated $40.00; not a bill)",
				"Verified infrastructure savings: unavailable (no billing data)",
				"shop/Deployment/checkout: VERIFIED",
			},
		},
		{
			name: "not deployed yet", deps: withUsage(healthy), base: verifyBaseline(t, liveRes, domain.Resources{CPURequestMilli: 500, MemRequestBytes: 1 << 30, MemLimitBytes: 1 << 30}), wantCode: 3,
			want: []string{"trikor verify: INCONCLUSIVE", "NOT-DEPLOYED — still the values from before the PR (not merged or synced yet)", "live +0.00 CPU"},
		},
		{
			name: "regressed", deps: withUsage(oom), base: verifyBaseline(t, beforeRes, liveRes), wantCode: 1,
			want: []string{"trikor verify: REGRESSED", "ERROR oom-kill [api] 2 restart(s) in the window ended OOMKilled", "restore api: cpu 2000m request / unset limit, memory 4096Mi request / 4096Mi limit"},
		},
		{
			name: "markdown", deps: withUsage(healthy), base: verifyBaseline(t, beforeRes, liveRes), args: []string{"-o", "md"}, wantCode: 0,
			want: []string{"## trikor verify: VERIFIED", "### `shop/Deployment/checkout`: verified"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"verify", "--context", "kind-gitsize", "--prometheus", "http://p", "--baseline", tt.base}, tt.args...)
			out, err := runWith(t, tt.deps, args...)
			if code := exitCode(err); code != tt.wantCode {
				t.Fatalf("exit %d (%v), want %d\n%s", code, err, tt.wantCode, out)
			}
			// Regressed (1) and inconclusive (3) are results the report already states: main
			// must not add an "error:" line for them.
			if e, ok := errors.AsType[*ExitError](err); ok && !e.Quiet {
				t.Errorf("exit %d must be quiet (the report states it): %v", e.Code, e.Err)
			}
			if len(tt.args) == 0 {
				for _, l := range strings.Split(out, "\n") {
					if n := utf8.RuneCountInString(l); n > 110 {
						t.Errorf("table line is %d characters (max 110, so it fits a terminal):\n%s", n, l)
					}
				}
			}
			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %q:\n%s", w, out)
				}
			}
		})
	}
}

func TestVerifyJSON(t *testing.T) {
	t.Chdir(t.TempDir())
	out, err := runWith(t, withUsage(domain.UsageStats{DataCoverage: 1}), "verify", "--context", "kind-gitsize", "--prometheus", "http://p",
		"--baseline", verifyBaseline(t, beforeRes, liveRes), "-o", "json", "--window", "6h")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var v schema.Verification
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if v.Schema != schema.VerificationV1 || v.Result != "verified" || v.Window != "6h0m0s" || v.VerifiedBilling.Available || v.Requested.Kind != "estimate" {
		t.Errorf("doc = %+v", v)
	}
}

// Baseline from a real `pr --body-dir` dry run, read back by verify: nothing is deployed yet.
func TestPRBodyDirFeedsVerify(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	origin := gitOrigin(t)
	var opened []openCall
	dir := filepath.Join(t.TempDir(), "bodies")
	if out, err := runWith(t, prDeps(&opened), "pr", "--context", "kind-gitsize", "--prometheus", "http://p", "--repo", origin, "--confidence", "low", "--body-dir", dir); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "trikor-shop-checkout-*.md"))
	if len(files) != 1 {
		t.Fatalf("bodies = %v", files)
	}
	body, _ := os.ReadFile(files[0])
	if !strings.Contains(string(body), "<!-- trikor.baseline/v1\n") || !strings.Contains(string(body), "## Summary") {
		t.Fatalf("body:\n%s", body)
	}
	b, err := schema.ParseBaseline(body)
	if err != nil || b.Workloads[0].Containers[0].Expected.CPURequestMillicores != 500 || b.Workloads[0].Containers[0].Before.CPURequestMillicores != 1000 {
		t.Fatalf("baseline = %+v, %v", b, err)
	}
	// verify reads the same file. (The stub inventory leaves Cluster empty, unlike the real one,
	// so verify refuses it as another cluster: it never verifies a baseline from elsewhere.)
	out, err := runWith(t, Deps{}, "verify", "--context", "kind-gitsize", "--prometheus", "http://p", "--baseline", files[0])
	if exitCode(err) != ExitUsage || !strings.Contains(err.Error(), `is from cluster ""`) {
		t.Errorf("verify: %v\n%s", err, out)
	}
}

func TestVerifyRollbackDryRun(t *testing.T) {
	t.Chdir(t.TempDir())
	origin := gitOrigin(t)
	oom := domain.UsageStats{DataCoverage: 1, MemMaxBytes: 2 << 30, OOMKills: 3, Restarts: 3}
	var opened []openCall
	deps := prDeps(&opened)
	deps.NewMetrics = withUsage(oom).NewMetrics
	out, err := runWith(t, deps, "verify", "--context", "kind-gitsize", "--prometheus", "http://p",
		"--baseline", verifyBaseline(t, beforeRes, liveRes), "--rollback", "--repo", origin)
	if exitCode(err) != ExitRegressed {
		t.Fatalf("exit %d (%v)\n%s", exitCode(err), err, out)
	}
	for _, w := range []string{
		"Rollback (1 workload(s)):",
		"=== trikor: roll back rightsizing of checkout (shop) — reliability fix",
		"branch: trikor/rollback-shop-checkout-",
		"+              cpu: 2000m   # keep this comment",
		"+              memory: 4Gi",
		"dry run: nothing pushed",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
	if len(opened) != 0 {
		t.Error("a dry run must not open a PR")
	}
	if src, _ := os.ReadFile(filepath.Join(origin, "apps", "shop.yaml")); string(src) != shopYAML {
		t.Error("the source repo must never be modified")
	}
}

func TestVerifyUsageErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	good := verifyBaseline(t, beforeRes, liveRes)
	notTrikor := filepath.Join(t.TempDir(), "pr.md")
	writeFile(t, notTrikor, "a human PR")
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no baseline", []string{"--context", "kind-gitsize", "--prometheus", "http://p"}, "--baseline is required"},
		{"not a trikor PR", []string{"--context", "kind-gitsize", "--prometheus", "http://p", "--baseline", notTrikor}, "no trikor.baseline/v1 marker"},
		{"other cluster", []string{"--context", "kind-other", "--prometheus", "http://p", "--baseline", good}, `is from cluster "kind-gitsize"`},
		{"no prometheus", []string{"--context", "kind-gitsize", "--baseline", good}, "needs usage data"},
		{"bad output", []string{"--context", "kind-gitsize", "--baseline", good, "-o", "xml"}, "--output must be"},
		{"rollback needs repo", []string{"--context", "kind-gitsize", "--baseline", good, "--rollback"}, "--rollback needs --repo"},
		{"create-pr needs rollback", []string{"--context", "kind-gitsize", "--baseline", good, "--create-pr"}, "only applies with --rollback"},
		{"bad window", []string{"--context", "kind-gitsize", "--prometheus", "http://p", "--baseline", good, "--window", "soon"}, "--window"},
		{"unknown flag", []string{"--nope"}, "unknown flag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runWith(t, Deps{}, append([]string{"verify"}, tt.args...)...)
			if exitCode(err) != ExitUsage || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v (code %d), want code 2 and %q\n%s", err, exitCode(err), tt.want, out)
			}
		})
	}
}

func TestVerifyWindow(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		flag, recorded string
		want           time.Duration
		note, wantErr  string
	}{
		{"", "2026-12-10T12:00:00Z", 24 * time.Hour, "", ""},
		{"2d", "2026-12-10T12:00:00Z", 48 * time.Hour, "", ""},
		{"24h", "2026-12-20T06:30:20Z", 5*time.Hour + 29*time.Minute, "window cut to 5h29m0s", ""},
		{"", "2026-12-20T11:59:30Z", 0, "", "try again after 12:04 UTC"},
		{"", "2026-12-20T11:57:00Z", 0, "", "verify needs at least 5m0s of usage after it"},
		{"", "yesterday", 0, "", "recorded_at"},
		{"0h", "2026-12-10T12:00:00Z", 0, "", "must be > 0"},
	}
	for _, tt := range tests {
		w, notes, err := verifyWindow(tt.flag, tt.recorded, now)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("%s/%s: err = %v, want %q", tt.flag, tt.recorded, err, tt.wantErr)
			}
			if strings.HasPrefix(tt.recorded, "2026-12-20T11:5") && !errors.Is(err, errBaselineTooNew) {
				t.Errorf("%s: a too-new baseline must be errBaselineTooNew (exit 3, inconclusive): %v", tt.recorded, err)
			}
			continue
		}
		if err != nil || w != tt.want || (tt.note != "" && !strings.Contains(strings.Join(notes, ";"), tt.note)) {
			t.Errorf("%s/%s = %v %v %v", tt.flag, tt.recorded, w, notes, err)
		}
	}
}

// countingMetrics records which workloads Prometheus was asked about.
type countingMetrics struct{ asked map[string]bool }

func (m countingMetrics) Usage(_ context.Context, w domain.WorkloadRef, _ string, window time.Duration) (domain.UsageStats, error) {
	m.asked[w.Name] = true
	return domain.UsageStats{Window: window, DataCoverage: 1, CPUP95Milli: 200, MemMaxBytes: 1 << 30}, nil
}

// verify reads usage only for the PR's workloads, not every workload in their namespaces.
func TestVerifyQueriesOnlyBaselineWorkloads(t *testing.T) {
	t.Chdir(t.TempDir())
	asked := map[string]bool{}
	deps := Deps{NewMetrics: func(MetricsConfig) MetricsSource { return countingMetrics{asked} }}
	_, _ = runWith(t, deps, "verify", "--context", "kind-gitsize", "--prometheus", "http://p", "--baseline", verifyBaseline(t, beforeRes, liveRes))
	if !asked["checkout"] || asked["frontend"] {
		t.Errorf("Prometheus asked about %v; want checkout only (frontend is not in the PR)", asked)
	}
}

// trikorHistory makes an origin whose apps/shop.yaml was changed by trikor's own commit from
// before (cpu, memory) to the live values in shopYAML.
func trikorHistory(t *testing.T, beforeCPU, beforeMem string) string {
	t.Helper()
	dir := gitOrigin(t)
	file := filepath.Join(dir, "apps", "shop.yaml")
	old := strings.NewReplacer("cpu: 1000m", "cpu: "+beforeCPU, "memory: 2Gi", "memory: "+beforeMem).Replace(shopYAML)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	writeFile(t, file, old)
	git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qam", "before")
	writeFile(t, file, shopYAML)
	git("-c", "user.name=trikor", "-c", "user.email="+gitops.AuthorEmail, "commit", "-qam", "trikor: rightsize checkout")
	return dir
}

// The rollback's values (from the editable PR description) must undo trikor's commit in Git.
func TestVerifyRollbackCheckedAgainstGit(t *testing.T) {
	t.Chdir(t.TempDir())
	oom := domain.UsageStats{DataCoverage: 1, MemMaxBytes: 2 << 30, OOMKills: 3, Restarts: 3}
	rollback := func(origin string) (string, error) {
		var opened []openCall
		deps := prDeps(&opened)
		deps.NewMetrics = withUsage(oom).NewMetrics
		return runWith(t, deps, "verify", "--context", "kind-gitsize", "--prometheus", "http://p",
			"--baseline", verifyBaseline(t, beforeRes, liveRes), "--rollback", "--repo", origin)
	}
	out, _ := rollback(trikorHistory(t, "2000m", "4Gi"))
	if !strings.Contains(out, "rollback values: checked against Git: undoes exactly what trikor's commit") || !strings.Contains(out, "dry run: nothing pushed") {
		t.Errorf("matching history must verify the rollback:\n%s", out)
	}
	// trikor really changed 3000m → 1000m; the description claims 2000m: refused.
	out, _ = rollback(trikorHistory(t, "3000m", "4Gi"))
	if !strings.Contains(out, "FAILED: ") || !strings.Contains(out, "does not undo trikor's commit") || !strings.Contains(out, "1 failed") {
		t.Errorf("an edited baseline must be refused:\n%s", out)
	}
	// No trikor commit (squash-merged): goes ahead, says so.
	out, _ = rollback(gitOrigin(t))
	if !strings.Contains(out, "rollback values: not checked against Git: no trikor commit changed apps/shop.yaml") || !strings.Contains(out, "pass --pr N") {
		t.Errorf("without history the rollback must say it was not checked:\n%s", out)
	}
	if _, err := runWith(t, prDeps(nil), "verify", "--context", "kind-gitsize", "--prometheus", "http://p",
		"--baseline", verifyBaseline(t, beforeRes, liveRes), "--pr", "7"); err == nil || !strings.Contains(err.Error(), "only applies with --rollback") {
		t.Errorf("--pr without --rollback: %v", err)
	}
}

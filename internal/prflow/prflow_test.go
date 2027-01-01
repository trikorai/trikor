package prflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/schema"
	"github.com/trikorai/trikor/internal/testutil"
)

func ref(name string) domain.WorkloadRef {
	return domain.WorkloadRef{Cluster: "kind-gitsize", Namespace: "shop", Kind: domain.Deployment, Name: name}
}

func rec(name string, saving float64, conf domain.Confidence) domain.Recommendation {
	return domain.Recommendation{
		Workload: ref(name), MonthlySavings: saving, Confidence: conf,
		Containers: []domain.ContainerRec{{
			Container: "api",
			Current:   domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 2 << 30, MemLimitBytes: 2 << 30},
			Proposed:  domain.Resources{CPURequestMilli: 500, MemRequestBytes: 1232 << 20, MemLimitBytes: 1232 << 20},
			Usage:     domain.UsageStats{Window: 14 * 24 * time.Hour, CPUP95Milli: 200, MemMaxBytes: 1 << 30},
			Reasons:   []string{"cpu: p95 200m, +15% headroom → 230m (was 1000m)", "cpu request: capped at -50% per PR → 500m (target 230m in a later PR)"},
		}},
	}
}

// mapLocator returns a fixed location per workload name; "boom" errors, "lost" is not found.
type mapLocator map[string]string

func (m mapLocator) Locate(_ context.Context, w domain.Workload) (*domain.SourceLocation, error) {
	if w.Ref.Name == "boom" {
		return nil, errors.New("argocd app x: remote chart unsupported")
	}
	f, ok := m[w.Ref.Name]
	if !ok {
		return nil, nil
	}
	return &domain.SourceLocation{FilePath: f, Format: domain.Manifest, Strategy: "search"}, nil
}

func TestPlan(t *testing.T) {
	names := []string{"checkout", "cart", "boom", "lost", "ghost"}
	var ws []domain.Workload
	var recs []domain.Recommendation
	for _, n := range names {
		if n != "ghost" {
			ws = append(ws, domain.Workload{Ref: ref(n)})
		}
		recs = append(recs, rec(n, 10, domain.High))
	}
	groups, skips := Plan(context.Background(), mapLocator{"checkout": "apps/shop.yaml", "cart": "apps/shop.yaml"}, ws, recs)
	if len(groups) != 1 || len(groups[0].Recs) != 2 || len(groups[0].Locs) != 2 || groups[0].Loc.FilePath != "apps/shop.yaml" {
		t.Fatalf("groups = %+v", groups)
	}
	want := map[string]string{"boom": "remote chart", "lost": "owner not found", "ghost": "not in inventory"}
	if len(skips) != len(want) {
		t.Fatalf("skips = %+v", skips)
	}
	for _, s := range skips {
		if !strings.Contains(s.Reason, want[s.Workload.Name]) {
			t.Errorf("skip %s reason = %q", s.Workload.Name, s.Reason)
		}
	}
}

type fakeRepo struct {
	dir       string // "" = an empty temp dir
	log       []string
	failPush  bool
	dirtyDiff string
	foreign   string // RemoteTip's "who"
	tip       string // RemoteTip's sha
	moved     bool   // Push reports the lease refused
	pushedAt  string // the lease Push was given
	diffed    []string
	committed []string
}

func (f *fakeRepo) Dir() string {
	if f.dir == "" {
		f.dir = os.TempDir()
	}
	return f.dir
}
func (f *fakeRepo) Checkout(_ context.Context, b, base string) error {
	f.log = append(f.log, "checkout "+b+" "+base)
	return nil
}
func (f *fakeRepo) Diff(_ context.Context, paths []string) (string, error) {
	f.diffed = paths
	return f.dirtyDiff, nil
}
func (f *fakeRepo) RemoteTip(context.Context, string) (string, string, error) {
	return f.tip, f.foreign, nil
}
func (f *fakeRepo) Reset(context.Context) error { f.log = append(f.log, "reset"); return nil }
func (f *fakeRepo) Commit(_ context.Context, m string, paths []string) error {
	f.log = append(f.log, "commit "+m)
	f.committed = paths
	return nil
}
func (f *fakeRepo) Push(_ context.Context, b, expect string) (bool, error) {
	if f.failPush {
		return false, errors.New("push denied")
	}
	f.pushedAt = expect
	if f.moved {
		return true, nil
	}
	f.log = append(f.log, "push "+b)
	return false, nil
}

type fakePatcher struct {
	applied int
	extra   []string // more files Apply reports writing (a Kustomize patch file)
}

func (*fakePatcher) Supports(f domain.SourceFormat) bool {
	return f == domain.Manifest || f == domain.Kustomize
}
func (p *fakePatcher) Apply(_ string, loc domain.SourceLocation, _ domain.Recommendation) ([]string, error) {
	p.applied++
	return append([]string{loc.FilePath}, p.extra...), nil
}

type fakeValidator struct{ fail bool }

func (fakeValidator) Snapshot(context.Context, string, domain.SourceLocation) ([]byte, error) {
	return []byte("x"), nil
}
func (v fakeValidator) Check([]byte, []byte, domain.SourceLocation, domain.Recommendation) error {
	if v.fail {
		return errors.New("image changed")
	}
	return nil
}

func group(recs ...domain.Recommendation) Group {
	loc := domain.SourceLocation{FilePath: "apps/shop.yaml", Format: domain.Manifest, Strategy: "search"}
	g := Group{Loc: loc, Recs: recs}
	for range recs {
		g.Locs = append(g.Locs, loc)
	}
	return g
}

func TestRunDryRun(t *testing.T) {
	repo := &fakeRepo{dirtyDiff: "+cpu: 500m"}
	p := &fakePatcher{}
	res := Runner{Repo: repo, Base: "main", Patchers: []Patcher{p}, Validator: fakeValidator{}}.Run(context.Background(), []Group{group(rec("checkout", 24.8, domain.High))})
	if len(res) != 1 || res[0].Err != nil || res[0].Diff != "+cpu: 500m" || res[0].PRURL != "" {
		t.Fatalf("res = %+v", res)
	}
	if p.applied != 1 || strings.Join(repo.log, "|") != "checkout "+res[0].Branch+" main|reset" {
		t.Errorf("log = %v", repo.log)
	}
	if !slices.Equal(repo.diffed, []string{"apps/shop.yaml"}) {
		t.Errorf("diffed %v, want only the patched file", repo.diffed)
	}
	if !strings.HasPrefix(res[0].Branch, "trikor/shop-checkout-") {
		t.Errorf("branch = %s", res[0].Branch)
	}
}

func TestRunCreatePR(t *testing.T) {
	repo := &fakeRepo{}
	var gotMarker, gotBody string
	var gotLabels []string
	open := func(_ context.Context, _, _, _, body, marker string, labels []string) (string, error) {
		gotMarker, gotBody, gotLabels = marker, body, labels
		return "https://github.com/acme/gitops/pull/7", nil
	}
	g := group(rec("checkout", 24.8, domain.High), rec("cart", 10, domain.Medium))
	res := Runner{Repo: repo, Base: "main", Patchers: []Patcher{&fakePatcher{extra: []string{"apps/patch.yaml"}}}, Validator: fakeValidator{}, Open: open}.Run(context.Background(), []Group{g})
	if res[0].Err != nil || res[0].PRURL == "" {
		t.Fatalf("res = %+v", res[0])
	}
	// Two workloads in one file: each file once, sorted; nothing else is committed.
	if !slices.Equal(repo.committed, []string{"apps/patch.yaml", "apps/shop.yaml"}) {
		t.Errorf("committed %v, want exactly the patched files", repo.committed)
	}
	if !strings.Contains(gotBody, gotMarker) || !strings.HasPrefix(gotMarker, "<!-- trikor:id=") {
		t.Errorf("marker %q not in body", gotMarker)
	}
	if strings.Join(gotLabels, ",") != "trikor,cost-optimization,confidence:medium" {
		t.Errorf("labels = %v", gotLabels)
	}
	if res[0].Title != "trikor: rightsize 2 workloads in apps/shop.yaml — requested-resource cost change ~-$35/mo" {
		t.Errorf("title = %q", res[0].Title)
	}
	if !strings.Contains(strings.Join(repo.log, "|"), "push trikor/apps-shop-yaml-") {
		t.Errorf("log = %v", repo.log)
	}
}

type fakeExplain struct{ body string }

func (f fakeExplain) PRBody(context.Context, []domain.Recommendation, string) (string, error) {
	return f.body, nil
}

func TestRunCreatePRUsesExplainer(t *testing.T) {
	repo := &fakeRepo{}
	var gotBody string
	open := func(_ context.Context, _, _, _, body, _ string, _ []string) (string, error) {
		gotBody = body
		return "https://github.com/acme/gitops/pull/8", nil
	}
	g := group(rec("checkout", 24.8, domain.High))
	id := GroupID(g)
	res := Runner{
		Repo: repo, Base: "main", Patchers: []Patcher{&fakePatcher{}}, Validator: fakeValidator{},
		Open: open, Explain: fakeExplain{body: "LLM rewrite without marker"},
	}.Run(context.Background(), []Group{g})
	if res[0].Err != nil {
		t.Fatal(res[0].Err)
	}
	if !strings.Contains(gotBody, "LLM rewrite") || !strings.Contains(gotBody, Marker(id)) {
		t.Fatalf("body = %q", gotBody)
	}
}

func TestRunFailures(t *testing.T) {
	tests := []struct {
		name      string
		repo      *fakeRepo
		validator fakeValidator
		patchers  []Patcher
		want      string
	}{
		{"validation blocks the PR", &fakeRepo{}, fakeValidator{fail: true}, []Patcher{&fakePatcher{}}, "refusing to open a PR"},
		{"no patcher for format", &fakeRepo{}, fakeValidator{}, nil, "no patcher"},
		{"push fails", &fakeRepo{failPush: true}, fakeValidator{}, []Patcher{&fakePatcher{}}, "push denied"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			open := func(context.Context, string, string, string, string, string, []string) (string, error) {
				t.Fatal("PR must not be opened")
				return "", nil
			}
			res := Runner{Repo: tt.repo, Base: "main", Patchers: tt.patchers, Validator: tt.validator, Open: open}.
				Run(context.Background(), []Group{group(rec("checkout", 5, domain.High))})
			if res[0].Err == nil || !strings.Contains(res[0].Err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", res[0].Err, tt.want)
			}
			if tt.repo.log[len(tt.repo.log)-1] != "reset" {
				t.Errorf("working tree must be reset after failure: %v", tt.repo.log)
			}
		})
	}
}

func TestGroupIDStable(t *testing.T) {
	a := GroupID(group(rec("checkout", 1, domain.High), rec("cart", 1, domain.High)))
	b := GroupID(group(rec("cart", 99, domain.Low), rec("checkout", 5, domain.High)))
	if a != b || len(a) != 12 {
		t.Errorf("ids differ or bad length: %s %s", a, b)
	}
}

// bodyRec is a fully populated recommendation for the body golden.
func bodyRec() domain.Recommendation {
	r := rec("checkout", 24.82, domain.Medium)
	r.Workload.Cluster = "kind-gitsize"
	r.ConfidenceReasons = []string{`data coverage 90% (< 95%) for container "api"`}
	r.CPURequestChangeMilli, r.MemRequestChangeBytes = -1000, -1632<<20
	r.Containers[0].Usage = domain.UsageStats{
		Window: 14 * 24 * time.Hour, DataCoverage: 0.9,
		CPUP50Milli: 100, CPUP95Milli: 200, CPUP99Milli: 300, CPUMaxMilli: 400,
		MemP50Bytes: 800 << 20, MemP95Bytes: 900 << 20, MemP99Bytes: 950 << 20, MemMaxBytes: 1 << 30,
		OOMKills: 0, Restarts: 1, CPUThrottlePct: 0.01,
	}
	return r
}

var bodyAssumptions = schema.Assumptions{
	Pricing: schema.Pricing{
		Source:                "embedded on-demand list-price tables (GCP, AWS, Azure); spot nodes discounted",
		ClusterCPUCoreHourUSD: 0.0218, ClusterMemGiBHourUSD: 0.0029, PerWorkloadNodeBlend: true,
		Regions: []string{"AWS: us-east-1 list prices used for nodes in ap-south-1 (no embedded table for that region; real prices there differ)"},
	},
	Policy: schema.Policy{CPUPercentile: 95, CPUHeadroomPct: 15, MemHeadroomPct: 20, MaxReductionPerPRPct: 50, MinCoveragePct: 80},
}

func TestBodyGolden(t *testing.T) {
	g := group(bodyRec())
	testutil.Golden(t, "prflow/body.md", []byte(Body(g, GroupID(g), bodyAssumptions)))
}

// The body keeps the three kinds of "savings" apart and states its assumptions.
func TestBodyHonestSavings(t *testing.T) {
	g := group(bodyRec())
	body := Body(g, GroupID(g), bodyAssumptions)
	for _, want := range []string{
		"| Requested-resource change | **-1.00 CPU cores, -1.59 GiB memory**",
		"| Estimated requested-resource cost change | **-$24.82/month** (estimate",
		"| Reclaimable / verified infrastructure savings | unavailable (no billing data) |",
		"| shop/checkout | api | 100m / 200m / 300m / 400m | 800Mi / 950Mi / 1024Mi | 1.0% | 0 | 90% | +15% / +20% |",
		"Confidence medium: data coverage 90% (< 95%)",
		"capacity-weighted blend of the nodes its pods run on (cluster blend: $0.0218/core-hour, $0.0029/GiB-hour)",
		"not usage and not your bill",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "save ~") || strings.Contains(body, "saves") {
		t.Errorf("body must not promise savings:\n%s", body)
	}
	// Without recorded assumptions the body says so rather than inventing them.
	bare := Body(g, GroupID(g), schema.Assumptions{})
	if !strings.Contains(bare, "Prices: not recorded") || !strings.Contains(bare, "| - |") {
		t.Errorf("bare body:\n%s", bare)
	}
}

func TestTitle(t *testing.T) {
	tests := []struct {
		saving float64
		want   string
	}{
		{412.4, "trikor: rightsize checkout (shop) — requested-resource cost change ~-$412/mo"},
		{4.2, "trikor: rightsize checkout (shop) — requested-resource cost change ~-$4.20/mo"},
		{-3, "trikor: rightsize checkout (shop) — reliability fix (requested-resource cost change ~+$3.00/mo)"},
		{0, "trikor: rightsize checkout (shop) — reliability fix"},
	}
	for _, tt := range tests {
		if got := Title(group(rec("checkout", tt.saving, domain.High))); got != tt.want {
			t.Errorf("Title(%v) = %q, want %q", tt.saving, got, tt.want)
		}
	}
}

func TestBranchName(t *testing.T) {
	long := domain.WorkloadRef{Namespace: "ns", Kind: domain.Deployment, Name: strings.Repeat("a", 46) + "-b"}
	tests := []struct {
		name string
		g    Group
		want string
	}{
		{"single workload", Group{Recs: []domain.Recommendation{{Workload: ref("checkout")}}}, "trikor/shop-checkout-abcdef"},
		{"file path", Group{Loc: domain.SourceLocation{FilePath: "apps/Prod/values.yaml"}, Recs: make([]domain.Recommendation, 2)}, "trikor/apps-prod-values-yaml-abcdef"},
		{"cut never leaves a trailing dash", Group{Recs: []domain.Recommendation{{Workload: long}}}, "trikor/ns-" + strings.Repeat("a", 46) + "-abcdef"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := BranchName(tt.g, "abcdef123456"); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

// A location must stay inside the clone: patchers join it onto the repo dir and write there.
func TestRunRefusesPathOutsideRepo(t *testing.T) {
	for _, path := range []string{"../../etc/x.yaml", "/etc/x.yaml"} {
		t.Run(path, func(t *testing.T) {
			g := group(rec("checkout", 24.8, domain.High))
			g.Loc.FilePath, g.Locs[0].FilePath = path, path
			p := &fakePatcher{}
			res := Runner{Repo: &fakeRepo{}, Base: "main", Patchers: []Patcher{p}, Validator: fakeValidator{}}.Run(context.Background(), []Group{g})
			if res[0].Err == nil || !strings.Contains(res[0].Err.Error(), "outside the repository") || p.applied != 0 {
				t.Fatalf("err = %v, applied = %d", res[0].Err, p.applied)
			}
		})
	}
}

// A location (or a values file it renders) that is a symlink out of the clone is refused before
// any patcher runs: the patchers write through the path, even in a dry run.
func TestRunRefusesSymlinkOutOfRepo(t *testing.T) {
	base := t.TempDir()
	dir, outside := filepath.Join(base, "repo"), filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(dir, "apps"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "x.yaml"), []byte("a: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "apps", "values.yaml"), []byte("a: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{"apps/shop.yaml", "apps/prod.yaml"} {
		if err := os.Symlink(filepath.Join(outside, "x.yaml"), filepath.Join(dir, l)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*domain.SourceLocation){
		// kubectl kustomize follows symlinks anywhere in the repo (bases live outside the overlay).
		"a kustomize overlay in a repo with an escaping link": func(l *domain.SourceLocation) { l.FilePath, l.Format = "apps", domain.Kustomize },
		"the file itself":      func(l *domain.SourceLocation) { l.FilePath = "apps/shop.yaml" },
		"through a linked dir": func(l *domain.SourceLocation) { l.FilePath = "linked/x.yaml" },
		"a values file it renders": func(l *domain.SourceLocation) {
			l.FilePath = "apps/values.yaml"
			l.Chart = &domain.ChartRef{Dir: "apps", ValueFiles: []string{"apps/prod.yaml"}}
		},
		"the chart dir it renders": func(l *domain.SourceLocation) {
			l.FilePath = "apps/values.yaml"
			l.Chart = &domain.ChartRef{Dir: "linked"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := group(rec("checkout", 24.8, domain.High))
			mutate(&g.Loc)
			g.Locs[0] = g.Loc
			p := &fakePatcher{}
			res := Runner{Repo: &fakeRepo{dir: dir}, Base: "main", Patchers: []Patcher{p}, Validator: fakeValidator{}}.Run(context.Background(), []Group{g})
			if res[0].Err == nil || !strings.Contains(res[0].Err.Error(), "outside the repository") || p.applied != 0 {
				t.Fatalf("err = %v, applied = %d", res[0].Err, p.applied)
			}
		})
	}
}

// Every PR body ends with the baseline `trikor verify` reads back, in a dry run too, and an
// explainer rewrite cannot drop it.
func TestBodyCarriesBaseline(t *testing.T) {
	at := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	g := group(rec("checkout", 24.8, domain.High))
	var created string
	open := func(_ context.Context, _, _, _, body, _ string, _ []string) (string, error) {
		created = body
		return "u", nil
	}
	for _, r := range []Runner{
		{Repo: &fakeRepo{}, Base: "main", Patchers: []Patcher{&fakePatcher{}}, Validator: fakeValidator{}, Now: func() time.Time { return at }},
		{Repo: &fakeRepo{}, Base: "main", Patchers: []Patcher{&fakePatcher{}}, Validator: fakeValidator{}, Now: func() time.Time { return at }, Open: open, Explain: fakeExplain{body: "LLM rewrite"}},
	} {
		res := r.Run(context.Background(), []Group{g})[0]
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		if r.Open != nil && created != res.Body {
			t.Errorf("opened body differs from Result.Body")
		}
		b, err := schema.ParseBaseline([]byte(res.Body))
		if err != nil {
			t.Fatalf("body has no baseline: %v\n%s", err, res.Body)
		}
		c := b.Workloads[0].Containers[0]
		if b.ID != GroupID(g) || b.RecordedAt != "2026-12-18T09:00:00Z" || c.Before.CPURequestMillicores != 1000 || c.Expected.CPURequestMillicores != 500 {
			t.Errorf("baseline = %+v", b)
		}
	}
}

func TestRollbackGroup(t *testing.T) {
	g := group(rec("checkout", -24.8, domain.High))
	rb := g
	rb.Purpose = PurposeRollback
	if GroupID(rb) == GroupID(g) {
		t.Error("a rollback must not reuse the original PR's id (it would update the merged PR's branch)")
	}
	if got := BranchName(rb, GroupID(rb)); !strings.HasPrefix(got, "trikor/rollback-shop-checkout-") {
		t.Errorf("branch = %s", got)
	}
	if got := Title(rb); got != "trikor: roll back rightsizing of checkout (shop) — reliability fix (requested-resource cost change ~+$25/mo)" {
		t.Errorf("title = %q", got)
	}
	if got := strings.Join(Labels(rb), ","); got != "trikor,rollback" {
		t.Errorf("labels = %s", got)
	}
	if body := Body(rb, "x", schema.Assumptions{}); !strings.Contains(body, "restore the values from before an earlier trikor PR") {
		t.Errorf("body summary:\n%s", body)
	}
}

// A remote chart is named in the body: reviewers see which chart version was rendered.
func TestBodyRemoteChart(t *testing.T) {
	g := group(bodyRec())
	if strings.Contains(Body(g, GroupID(g), bodyAssumptions), "Remote chart") {
		t.Fatal("no remote chart line for charts in Git")
	}
	g.Loc.Chart = &domain.ChartRef{RepoURL: "https://charts.example.com", Name: "shop", Version: "1.2.3", Release: "shop"}
	want := "Remote chart: `shop` 1.2.3 from https://charts.example.com (downloaded because helm.pullRemoteCharts is on, to find and validate the values key)"
	if body := Body(g, GroupID(g), bodyAssumptions); !strings.Contains(body, want) {
		t.Errorf("body missing %q:\n%s", want, body)
	}
}

// Requests proposed for containers that had none change the pod's QoS class: the body says so
// up front, with what it means operationally. Without a QoS change there is no such section.
func TestBodyQoSChange(t *testing.T) {
	g := group(bodyRec())
	if strings.Contains(Body(g, GroupID(g), bodyAssumptions), "QoS change") {
		t.Fatal("no QoS section without a QoS change")
	}
	g.Recs[0].QoSChange = "BestEffort → Burstable"
	body := Body(g, GroupID(g), bodyAssumptions)
	for _, want := range []string{
		"## ⚠ QoS change",
		"| shop/checkout | BestEffort → Burstable |",
		"policy.missingRequests: propose",
		"may stay Pending",
		"these pods are no longer the first",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
	for _, line := range strings.Split(body[strings.Index(body, "## ⚠ QoS change"):strings.Index(body, "## Proposed changes")], "\n") {
		if len(line) > 100 && !strings.HasPrefix(line, "|") {
			t.Errorf("QoS section prose must be wrapped for terminals (cat/grep of the body), got %d chars: %q", len(line), line)
		}
	}
	if strings.Index(body, "QoS change") > strings.Index(body, "## Proposed changes") {
		t.Error("the QoS warning must come before the proposed changes")
	}
}

// The node-consolidation estimate: this PR alone vs all current recommendations, per pool,
// with the assumptions; the summary row says what is estimated and what is not verified.
func TestBodyNodesGolden(t *testing.T) {
	g := Group{Loc: domain.SourceLocation{FilePath: "apps/checkout/values.yaml", Format: domain.HelmValues, Strategy: "argocd"}, Recs: []domain.Recommendation{bodyRec()}}
	g.Nodes = &domain.Consolidation{Available: true,
		Pools:       []domain.PoolConsolidation{{Pool: "default-pool", Nodes: 4, FreeableBefore: 0, FreeableAfter: 0, Priced: true}},
		Assumptions: []string{"PodDisruptionBudgets are not checked"},
	}
	g.NodesAll = &domain.Consolidation{Available: true,
		Pools: []domain.PoolConsolidation{{Pool: "default-pool", Nodes: 4, FreeableBefore: 0, FreeableAfter: 1, FreedNodes: []string{"gke-a-3"}, MonthlyNodeUSD: 70.08, Priced: true}},
	}
	testutil.Golden(t, "prflow/body-nodes.md", []byte(Body(g, GroupID(g), bodyAssumptions)))
}

func TestBodyNodes(t *testing.T) {
	g := Group{Loc: domain.SourceLocation{FilePath: "v.yaml"}, Recs: []domain.Recommendation{bodyRec()}}
	if b := Body(g, "x", bodyAssumptions); strings.Contains(b, "## Nodes") || !strings.Contains(b, "unavailable (no billing data)") {
		t.Errorf("without an estimate the body must stay as before:\n%s", b)
	}
	g.Nodes = &domain.Consolidation{Reason: "list pods in all namespaces: forbidden"}
	if b := Body(g, "x", bodyAssumptions); !strings.Contains(b, "| Nodes freed (estimate) | unavailable: list pods in all namespaces: forbidden |") || strings.Contains(b, "## Nodes") {
		t.Errorf("unavailable: one row with the reason, no section:\n%s", b)
	}
	g.Nodes = &domain.Consolidation{Available: true, Pools: []domain.PoolConsolidation{{Pool: "p", Nodes: 3, FreeableAfter: 1, FreedNodes: []string{"n2"}, Priced: false}}}
	g.NodesAll = g.Nodes
	b := Body(g, "x", bodyAssumptions)
	if !strings.Contains(b, "| Nodes freed (estimate) | **1** node (this PR alone) |") || !strings.Contains(b, "unpriced") || strings.Contains(b, "Together with") {
		t.Errorf("this PR frees n2 (unpriced); no 'together' line when it is the same estimate:\n%s", b)
	}
}

// A branch someone else changed is never committed to or pushed: the group is skipped (not a
// failure) with the reason. The push is a lease on the tip that was read; if the branch moved
// meanwhile, the group is skipped too.
func TestRunKeepsForeignBranch(t *testing.T) {
	open := func(opened *int) OpenPR {
		return func(context.Context, string, string, string, string, string, []string) (string, error) {
			*opened++
			return "https://example.test/pr/1", nil
		}
	}
	t.Run("someone else's tip: skipped before any commit", func(t *testing.T) {
		repo := &fakeRepo{foreign: "its latest commit is by rev@example.com (committed by rev@example.com)", tip: "abc"}
		opened := 0
		res := Runner{Repo: repo, Base: "main", Patchers: []Patcher{&fakePatcher{}}, Validator: fakeValidator{}, Open: open(&opened)}.
			Run(context.Background(), []Group{group(rec("checkout", 24.8, domain.High))})
		if res[0].Err != nil || !strings.Contains(res[0].Skipped, "not overwritten") || opened != 0 {
			t.Fatalf("err = %v, skipped = %q, opened = %d", res[0].Err, res[0].Skipped, opened)
		}
		for _, l := range repo.log {
			if strings.HasPrefix(l, "commit") || strings.HasPrefix(l, "push") {
				t.Errorf("%q must not happen on a foreign branch (log %v)", l, repo.log)
			}
		}
	})
	t.Run("moved while trikor ran: the lease refuses, skipped", func(t *testing.T) {
		repo := &fakeRepo{tip: "abc123", moved: true}
		opened := 0
		res := Runner{Repo: repo, Base: "main", Patchers: []Patcher{&fakePatcher{}}, Validator: fakeValidator{}, Open: open(&opened)}.
			Run(context.Background(), []Group{group(rec("checkout", 24.8, domain.High))})
		if res[0].Err != nil || !strings.Contains(res[0].Skipped, "changed on the remote while trikor ran") || opened != 0 || repo.pushedAt != "abc123" {
			t.Fatalf("err = %v, skipped = %q, opened = %d, lease = %q", res[0].Err, res[0].Skipped, opened, repo.pushedAt)
		}
	})
}

// historyRepo is a fakeRepo with Git history: the original trikor commit's diff of the file.
type historyRepo struct {
	*fakeRepo
	commit, diff string
	err          error
	ref          string // the ref OriginalChange was asked for
}

func (h *historyRepo) OriginalChange(_ context.Context, ref, _ string) (string, string, error) {
	h.ref = ref
	return h.commit, h.diff, h.err
}

// A rollback is checked against trikor's original commit: each change must reverse one of that
// commit's changes at the same line, text and indentation. The PR description's values
// (editable by anyone on the PR) are never trusted alone.
func TestRollbackCheckedAgainstGit(t *testing.T) {
	// The rollback's own diff: checkout's cpu (line 10) from 250m back to 500m.
	rollbackDiff := "--- a/apps/shop.yaml\n+++ b/apps/shop.yaml\n@@ -10 +10 @@\n-          cpu: 250m\n+          cpu: 500m\n"
	orig := func(pos, from, to string) string {
		return "--- a/apps/shop.yaml\n+++ b/apps/shop.yaml\n@@ -" + pos + " +" + pos + " @@\n-          cpu: " + from + "\n+          cpu: " + to + "\n"
	}
	both := orig("10", "500m", "250m") + "@@ -30 +30 @@\n-          cpu: 900m\n+          cpu: 450m\n"
	tests := []struct {
		name           string
		repo           *historyRepo
		ref            string
		wantErr        string
		wantProvenance string
	}{
		{name: "reverses the original change: verified",
			repo:           &historyRepo{commit: "0123456789abcdef", diff: orig("10", "500m", "250m")},
			wantProvenance: "checked against Git: undoes exactly what trikor's commit 0123456789ab changed in apps/shop.yaml"},
		{name: "one of two workloads rolled back: part of it",
			repo:           &historyRepo{commit: "0123456789abcdef", diff: both},
			wantProvenance: "undoes only part of what (the regressed workloads)"},
		{name: "via the PR ref", ref: "refs/pull/7/head",
			repo:           &historyRepo{commit: "0123456789abcdef", diff: orig("10", "500m", "250m")},
			wantProvenance: "checked against Git"},
		{name: "edited baseline (another value): refused",
			repo:    &historyRepo{commit: "0123456789abcdef", diff: orig("10", "400m", "250m")},
			wantErr: "does not undo trikor's commit 0123456789ab line for line"},
		{name: "the same change, but another workload's line: refused",
			repo:    &historyRepo{commit: "0123456789abcdef", diff: orig("20", "500m", "250m")},
			wantErr: "does not undo trikor's commit"},
		{name: "no trikor commit found: goes ahead, says so",
			repo:           &historyRepo{},
			wantProvenance: "not checked against Git"},
		{name: "history unreadable (a PR tip by someone else): refused",
			repo:    &historyRepo{err: errors.New("refs/pull/7/head's tip is not trikor's commit")},
			wantErr: "not trikor's commit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.repo.fakeRepo = &fakeRepo{dirtyDiff: rollbackDiff}
			g := group(rec("checkout", -24.8, domain.High))
			g.Purpose = PurposeRollback
			res := Runner{Repo: tt.repo, Base: "main", Patchers: []Patcher{&fakePatcher{}}, Validator: fakeValidator{}, RollbackRef: tt.ref}.Run(context.Background(), []Group{g})
			if tt.wantErr != "" {
				if res[0].Err == nil || !strings.Contains(res[0].Err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", res[0].Err, tt.wantErr)
				}
				return
			}
			if res[0].Err != nil || !strings.Contains(res[0].Provenance, tt.wantProvenance) || !strings.Contains(res[0].Body, tt.wantProvenance) {
				t.Fatalf("res = %v, provenance %q; want %q in it and in the body", res[0].Err, res[0].Provenance, tt.wantProvenance)
			}
			if tt.repo.ref != tt.ref {
				t.Errorf("asked history for ref %q, want %q", tt.repo.ref, tt.ref)
			}
		})
	}
	// A rightsizing PR never consults history.
	h := &historyRepo{fakeRepo: &fakeRepo{dirtyDiff: rollbackDiff}, err: errors.New("must not be called")}
	if res := (Runner{Repo: h, Base: "main", Patchers: []Patcher{&fakePatcher{}}, Validator: fakeValidator{}}).Run(context.Background(), []Group{group(rec("checkout", 24.8, domain.High))}); res[0].Err != nil {
		t.Fatalf("rightsizing consulted history: %v", res[0].Err)
	}
}

// The PR body explains each value from its receipt, in a collapsed section.
func TestBodyReceipt(t *testing.T) {
	r := rec("checkout", 24.8, domain.High)
	r.Containers[0].Receipt = &domain.Receipt{
		CPURequest: domain.ValueReceipt{Basis: "p95", Observed: 200, Headroom: 0.15, Target: 230, Proposed: 500, Guards: []string{"max_reduction_per_pr"}},
		MemRequest: domain.ValueReceipt{Basis: "oom: peak × 1.3", Observed: 320 << 20, Headroom: 0.3, Target: 416 << 20, Proposed: 1 << 30, Guards: []string{"oom_never_reduced"}},
		CPULimit:   domain.LimitReceipt{Rule: "keep-ratio", Outcome: "kept", Proposed: 2000},
		MemLimit:   domain.LimitReceipt{Rule: "equal-to-request", Outcome: "none"},
	}
	body := Body(group(r), "x", schema.Assumptions{})
	for _, want := range []string{
		"<details><summary>How these numbers were computed</summary>",
		"- `checkout/api` CPU request: p95 200m × 1.15 → 230m; proposed 500m (capped at the per-PR reduction limit, maxReductionPerPR)",
		"- `checkout/api` memory request: oom: peak × 1.3 320Mi → 416Mi; proposed 1024Mi (not reduced: OOM-killed in the window)",
		"- `checkout/api` CPU limit: keep-ratio → kept at 2000m",
		"</details>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "memory limit:") {
		t.Error("a limit that does not exist (outcome none) is not listed")
	}
}

// The whole-repo symlink check for Kustomize runs once per Run, not once per workload: groups
// all start from the same base, and trikor writes only regular files. A bad tree still fails
// every Kustomize group.
func TestTreeCheckedOncePerRun(t *testing.T) {
	calls := 0
	orig := checkTree
	t.Cleanup(func() { checkTree = orig })
	var treeErr error
	checkTree = func(string) error { calls++; return treeErr }
	kgroup := func(name string) Group {
		loc := domain.SourceLocation{FilePath: "overlays/" + name, Format: domain.Kustomize, Strategy: "search"}
		return Group{Loc: loc, Recs: []domain.Recommendation{rec(name, 5, domain.High), rec(name+"-b", 5, domain.High)}, Locs: []domain.SourceLocation{loc, loc}}
	}
	run := func() []Result {
		return Runner{Repo: &fakeRepo{dir: t.TempDir()}, Base: "main", Patchers: []Patcher{&fakePatcher{}}, Validator: fakeValidator{}}.Run(context.Background(), []Group{kgroup("a"), kgroup("b"), kgroup("c")})
	}
	for _, r := range run() {
		if r.Err != nil {
			t.Fatal(r.Err)
		}
	}
	if calls != 1 {
		t.Errorf("tree checked %d times for 6 Kustomize workloads, want once", calls)
	}
	calls, treeErr = 0, errors.New("symlink apps/x.yaml leads outside the repo")
	for _, r := range run() {
		if r.Err == nil || !strings.Contains(r.Err.Error(), "leads outside the repo") {
			t.Errorf("a bad tree must fail every Kustomize group: %v", r.Err)
		}
	}
	if calls != 1 {
		t.Errorf("a failed check is reused too (the tree does not change): %d calls", calls)
	}
}

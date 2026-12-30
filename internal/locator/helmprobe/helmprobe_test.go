package helmprobe

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

// chart writes a tiny chart whose Deployment reads .Values.backend.api.resources.
func chart(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"Chart.yaml":        "apiVersion: v2\nname: shop\nversion: 0.1.0\n",
		"values.yaml":       "backend:\n  api:\n    resources:\n      requests:\n        cpu: 1\n",
		"values-prod.yaml":  "backend:\n  api:\n    resources:\n      requests:\n        cpu: 2\n",
		"values-empty.yaml": "replicas: 3\n",
		"templates/deploy.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}-api
spec:
  template:
    spec:
      containers:
      - name: api
        resources:
          {{- toYaml .Values.backend.api.resources | nindent 10 }}
`,
	}
	for name, c := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCandidates(t *testing.T) {
	got := Candidates(chart(t), "api")
	want := []string{"api.resources", "resources", "backend.api.resources"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSentinelValues(t *testing.T) {
	want := "backend:\n  api:\n    resources:\n      requests:\n        cpu: 777m\n"
	if got := string(sentinelValues("backend.api.resources")); got != want {
		t.Errorf("got\n%s", got)
	}
}

// fakeRenderer simulates the chart: only backend.api.resources reaches the container.
type fakeRenderer struct{ calls int }

func (f *fakeRenderer) Render(_ context.Context, release, _ string, _ []string, extra []byte) ([]byte, error) {
	f.calls++
	cpu := "1"
	if strings.HasPrefix(string(extra), "backend:\n  api:\n    resources:") {
		cpu = Sentinel
	}
	return []byte("kind: Deployment\nmetadata:\n  name: " + release + "-api\nspec:\n  template:\n    spec:\n      containers:\n      - name: api\n        resources:\n          requests:\n            cpu: " + cpu + "\n"), nil
}

func TestFind(t *testing.T) {
	dir := chart(t)
	w := domain.WorkloadRef{Kind: domain.Deployment, Name: "shop-api"}
	tests := []struct {
		name       string
		valueFiles []string
		want       Result
	}{
		{"most specific values file wins", []string{"values-prod.yaml"}, Result{ValuesFile: "values-prod.yaml", Path: "backend.api.resources"}},
		{"falls back to chart values.yaml", []string{"values-empty.yaml"}, Result{ValuesFile: "values.yaml", Path: "backend.api.resources"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &fakeRenderer{}
			got, err := Find(context.Background(), r, "shop", dir, tt.valueFiles, w, "api")
			if err != nil || got != tt.want {
				t.Errorf("Find = %+v, %v; want %+v", got, err, tt.want)
			}
			if r.calls != 3 {
				t.Errorf("renders = %d, want 3 (two conventions fail first)", r.calls)
			}
		})
	}
}

func TestFindNoKey(t *testing.T) {
	_, err := Find(context.Background(), &fakeRenderer{}, "shop", chart(t), nil, domain.WorkloadRef{Kind: domain.Deployment, Name: "x"}, "worker")
	if err == nil || !strings.Contains(err.Error(), "no values key") {
		t.Errorf("err = %v", err)
	}
}

// TestFindWithRealHelm runs the real `helm template` when helm is installed.
func TestFindWithRealHelm(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	got, err := Find(context.Background(), ExecRenderer{}, "shop", chart(t), []string{"values-prod.yaml"},
		domain.WorkloadRef{Kind: domain.Deployment, Name: "shop-api"}, "api")
	if err != nil || got != (Result{ValuesFile: "values-prod.yaml", Path: "backend.api.resources"}) {
		t.Errorf("Find = %+v, %v", got, err)
	}
}

// When no rendered name matches exactly, a kind+container match is only trusted if it is the
// only one: otherwise a sentinel in a sibling workload (same container name) would be taken.
func TestHasSentinelFallbackMustBeUnique(t *testing.T) {
	dep := func(name, cpu string) string {
		return "kind: Deployment\nmetadata:\n  name: " + name + "\nspec:\n  template:\n    spec:\n      containers:\n      - name: app\n        resources:\n          requests:\n            cpu: " + cpu + "\n"
	}
	w := domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "prod-worker"}
	tests := []struct {
		name     string
		rendered string
		want     bool
	}{
		{"exact name", dep("prod-worker", Sentinel), true},
		{"single renamed workload", dep("rel-worker", Sentinel), true},
		{"sentinel in a sibling", dep("rel-api", Sentinel) + "---\n" + dep("rel-worker", "100m"), false},
		{"exact name without sentinel", dep("prod-worker", "100m") + "---\n" + dep("rel-api", Sentinel), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasSentinel([]byte(tt.rendered), w, "app"); got != tt.want {
				t.Errorf("hasSentinel = %v, want %v", got, tt.want)
			}
		})
	}
}

// The release name comes from the cluster (an ArgoCD Application, Helm labels): a value such as
// "--post-renderer=…" would make helm run a program. Nothing that could be a flag reaches helm.
func TestRenderRefusesFlagLikeArgs(t *testing.T) {
	// Bin is a program that must never run: any exec would fail differently.
	r := ExecRenderer{Bin: filepath.Join(t.TempDir(), "must-not-run")}
	tests := []struct {
		name, release, chartDir string
		files                   []string
		want                    string
	}{
		{"flag as release", "--post-renderer=/bin/sh", "/c", nil, "invalid helm release name"},
		{"short flag", "-h", "/c", nil, "invalid helm release name"},
		{"uppercase", "Shop", "/c", nil, "invalid helm release name"},
		{"too long", strings.Repeat("a", 54), "/c", nil, "invalid helm release name"},
		{"empty", "", "/c", nil, "invalid helm release name"},
		{"flag as chart dir", "shop", "--kube-context=prod", nil, "must not start with"},
		{"flag as values file", "shop", "-x", []string{"v.yaml"}, "must not start with"},
		{"flag values entry", "shop", "/c", []string{"-f"}, "must be relative and not start with"},
		{"abs values file", "shop", "/c", []string{"/etc/passwd"}, "must be relative and not start with"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := r.Render(context.Background(), tt.release, tt.chartDir, tt.files, nil)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
	for _, ok := range []string{"shop", "my-app.v2", "a"} {
		if err := validRelease(ok); err != nil {
			t.Errorf("validRelease(%q) = %v", ok, err)
		}
	}
}

// Nobody sets the key: insert it into the highest-precedence values file (the last valueFiles
// entry), or the chart's values.yaml when there are none.
func TestFindInsertTarget(t *testing.T) {
	dir := chart(t)
	if err := os.WriteFile(filepath.Join(dir, "values.yaml"), []byte("backend:\n  api:\n    image: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "values-b.yaml"), []byte("replicas: 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := domain.WorkloadRef{Kind: domain.Deployment, Name: "shop-api"}
	tests := []struct {
		name       string
		valueFiles []string
		want       Result
	}{
		{"last values file wins", []string{"values-empty.yaml", "values-b.yaml"}, Result{ValuesFile: "values-b.yaml", Path: "backend.api.resources", Insert: true}},
		{"no values files: chart values.yaml", nil, Result{ValuesFile: "values.yaml", Path: "backend.api.resources", Insert: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Find(context.Background(), &fakeRenderer{}, "shop", dir, tt.valueFiles, w, "api")
			if err != nil || got != tt.want {
				t.Errorf("Find = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

// A chart default of `resources: {}` (or null) is a placeholder, not a setting: the key goes to
// the highest-precedence file, so the change stays scoped to this deployment's values.
func TestFindEmptyDefaultIsUnset(t *testing.T) {
	dir := chart(t)
	if err := os.WriteFile(filepath.Join(dir, "values.yaml"), []byte("backend:\n  api:\n    resources: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := domain.WorkloadRef{Kind: domain.Deployment, Name: "shop-api"}
	got, err := Find(context.Background(), &fakeRenderer{}, "shop", dir, []string{"values-empty.yaml"}, w, "api")
	want := Result{ValuesFile: "values-empty.yaml", Path: "backend.api.resources", Insert: true}
	if err != nil || got != want {
		t.Errorf("Find = %+v, %v; want %+v", got, err, want)
	}
	// Without override files, the chart's own values.yaml is the only place to put it.
	got, err = Find(context.Background(), &fakeRenderer{}, "shop", dir, nil, w, "api")
	want = Result{ValuesFile: "values.yaml", Path: "backend.api.resources", Insert: true}
	if err != nil || got != want {
		t.Errorf("Find = %+v, %v; want %+v", got, err, want)
	}
}

// Remote charts: their own values files can be read but not edited. The edit goes to the
// highest-precedence editable file, unless a read-only file outranks every editable one.
func TestFindInEditable(t *testing.T) {
	dir := chart(t) // values.yaml sets backend.api.resources (cpu: 1)
	if err := os.WriteFile(filepath.Join(dir, "repo-prod.yaml"), []byte("replicas: 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := domain.WorkloadRef{Kind: domain.Deployment, Name: "shop-api"}
	inRepo := func(f string) bool { return strings.HasPrefix(f, "repo-") }
	tests := []struct {
		name       string
		valueFiles []string
		want       Result
		wantErr    string
	}{
		{"chart default overridden by inserting into the repo file", []string{"repo-prod.yaml"}, Result{ValuesFile: "repo-prod.yaml", Path: "backend.api.resources", Insert: true}, ""},
		{"read-only file outranks every repo file", []string{"repo-prod.yaml", "values-prod.yaml"}, Result{}, "outside the GitOps repo"},
		{"no editable file at all", []string{"values-prod.yaml"}, Result{}, "no values file in the GitOps repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FindIn(context.Background(), &fakeRenderer{}, "shop", dir, tt.valueFiles, inRepo, w, "api")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("FindIn = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

// FindInline probes with the inline values as the only editable file and reports each
// container's key in order; a callback error stops it; the temp values file is removed.
func TestFindInline(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp) // os.MkdirTemp uses it: no other test's temp dirs in the way
	dir := chart(t)
	w := domain.WorkloadRef{Kind: domain.Deployment, Name: "shop-api"}
	var got []string
	err := FindInline(context.Background(), &fakeRenderer{}, "shop", dir, []byte("backend:\n  api:\n    resources: {}\n"), w, []string{"api"},
		func(c, path string) error { got = append(got, c+"="+path); return nil })
	if err != nil || len(got) != 1 || got[0] != "api=backend.api.resources" {
		t.Fatalf("FindInline = %v, %v", got, err)
	}
	stop := errors.New("stop")
	if err := FindInline(context.Background(), &fakeRenderer{}, "shop", dir, nil, w, []string{"api"},
		func(string, string) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("callback error must be returned: %v", err)
	}
	if err := FindInline(context.Background(), &fakeRenderer{}, "shop", dir, nil, w, []string{"worker"},
		func(string, string) error { return nil }); err == nil || !strings.Contains(err.Error(), "no values key controls") {
		t.Errorf("a container no key reaches: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "trikor-inline-*")); len(left) > 0 {
		t.Errorf("temp values dirs left behind: %v", left)
	}
}

// A template that is a symlink (possibly to a file outside the chart) contributes no keys.
func TestCandidatesSkipSymlinkedTemplates(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "x.yaml")
	if err := os.WriteFile(outside, []byte("{{ .Values.leaked.resources }}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "templates", "x.yaml")); err != nil {
		t.Fatal(err)
	}
	for _, c := range Candidates(dir, "api") {
		if c == "leaked.resources" {
			t.Fatalf("a symlinked template was read: %v", Candidates(dir, "api"))
		}
	}
}

// With a TreeCache, a chart directory's symlink check runs once per clone; a failing chart is
// never cached, so it is refused every time.
func TestRenderTreeCache(t *testing.T) {
	calls := 0
	orig := checkTree
	t.Cleanup(func() { checkTree = orig })
	fail := map[string]bool{}
	checkTree = func(dir string) error {
		calls++
		if fail[dir] {
			return errors.New("symlink leads outside")
		}
		return nil
	}
	r := ExecRenderer{Trees: &TreeCache{}}
	good, bad := t.TempDir(), t.TempDir()
	fail[bad] = true
	for range 3 {
		_, _ = r.RenderIn(context.Background(), "rel", "", good, nil, nil) // helm may be absent: the check comes first
		if _, err := r.RenderIn(context.Background(), "rel", "", bad, nil, nil); err == nil || !strings.Contains(err.Error(), "symlink leads outside") {
			t.Fatalf("a bad chart must always be refused: %v", err)
		}
	}
	if calls != 1+3 {
		t.Errorf("checks = %d, want 1 for the good chart and 3 for the bad one", calls)
	}
	calls = 0
	for range 2 {
		_, _ = (ExecRenderer{}).RenderIn(context.Background(), "rel", "", good, nil, nil)
	}
	if calls != 2 {
		t.Errorf("without a cache every render checks: %d", calls)
	}
}

// "chart" and "chart/" are one cache entry.
func TestTreeCacheCleansKeys(t *testing.T) {
	calls := 0
	orig := checkTree
	t.Cleanup(func() { checkTree = orig })
	checkTree = func(string) error { calls++; return nil }
	c := &TreeCache{}
	dir := t.TempDir()
	for _, d := range []string{dir, dir + "/", dir + "/."} {
		if err := c.check(d); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Errorf("%d checks, want 1", calls)
	}
}

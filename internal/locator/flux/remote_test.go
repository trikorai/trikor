package flux

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/locator/helmprobe"
	"github.com/trikorai/trikor/internal/patcher/helm"
	"github.com/trikorai/trikor/internal/testutil"
	"github.com/trikorai/trikor/internal/validate"
)

// A HelmRelease with a remote chart and a single top-level `resources` block: no block is keyed by
// the container's name, so only rendering the chart can say which container it controls.
const topLevelFile = echoDir + "/helmrelease.yaml"

func topLevelRelease(chart string) string {
	return "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: echo\nspec:\n  interval: 1h\n" + chart +
		"  values:\n    replicas: 1\n    resources:\n      requests:\n        cpu: 10m\n        memory: 64Mi\n      limits:\n        memory: 128Mi\n"
}

const (
	ociChartRef  = "  chartRef:\n    kind: OCIRepository\n    name: echo\n"
	helmRepoSpec = "  chart:\n    spec:\n      chart: echo\n      version: 2.0.0\n      sourceRef:\n        kind: HelmRepository\n        name: charts\n        namespace: flux-system\n"
)

func ociRepo(ns, name string, spec, status map[string]any) *unstructured.Unstructured {
	return object("source.toolkit.fluxcd.io/v1", "OCIRepository", ns, name, spec, status)
}

func helmRepo(ns, name string, spec map[string]any) *unstructured.Unstructured {
	return object("source.toolkit.fluxcd.io/v1", "HelmRepository", ns, name, spec, nil)
}

// fakePuller records pulls and returns an empty chart directory.
type fakePuller struct{ pulls []string }

func (p *fakePuller) Pull(_ context.Context, repoURL, name, version string) (string, error) {
	p.pulls = append(p.pulls, repoURL+" "+name+" "+version)
	return os.MkdirTemp("", "trikor-flux-chart-*")
}

// topLevelHelm renders the sentinel into container "app" when the extra values set top-level
// `resources`: the chart's single container uses .Values.resources.
type topLevelHelm struct{ otherWorkload bool }

func (h topLevelHelm) Render(_ context.Context, _, chartDir string, valueFiles []string, extra []byte) ([]byte, error) {
	for _, f := range valueFiles {
		if _, err := os.Stat(filepath.Join(chartDir, f)); err != nil {
			return nil, err // the inline values file must be reachable from the chart dir
		}
	}
	cpu := "10m"
	if strings.HasPrefix(string(extra), "resources:\n") {
		cpu = "777m"
	}
	name := "echo"
	if h.otherWorkload {
		name = "echo-worker"
	}
	return []byte("kind: Deployment\nmetadata:\n  name: " + name + "\nspec:\n  template:\n    spec:\n      containers:\n      - name: app\n        resources:\n          requests:\n            cpu: " + cpu +
		"\n---\nkind: Deployment\nmetadata:\n  name: echo-x\nspec:\n  template:\n    spec:\n      containers:\n      - name: app\n"), nil
}

func TestLocateHelmReleaseRemoteChart(t *testing.T) {
	ks := kustomization("flux-system", "echo", "./"+echoDir, gitSource("flux-system"), nil)
	ours := gitRepo("flux-system", "flux-system", repoURL, map[string]any{"branch": "main"})
	oci := func(ref map[string]any, status map[string]any) *unstructured.Unstructured {
		return ociRepo("default", "echo", map[string]any{"url": "oci://ghcr.io/home-operations/charts/echo", "ref": ref}, status)
	}
	https := helmRepo("flux-system", "charts", map[string]any{"url": "https://charts.example.com"})
	tests := []struct {
		name     string
		chart    string // HelmRelease chart lines in the file
		spec     map[string]any
		status   map[string]any // HelmRelease status
		sources  []runtime.Object
		file     func(string) string // edit the HelmRelease file
		noPull   bool
		helm     topLevelHelm
		wantPull string // "repo name version"
		wantErr  string
	}{
		{
			name: "OCIRepository with an exact tag", chart: ociChartRef, spec: chartRef(),
			sources: []runtime.Object{oci(map[string]any{"tag": "1.4.0"}, nil)}, wantPull: "oci://ghcr.io/home-operations/charts echo 1.4.0",
		},
		{
			name: "OCIRepository semver range: the deployed tag from status", chart: ociChartRef, spec: chartRef(),
			sources:  []runtime.Object{oci(map[string]any{"semver": ">=1.0.0"}, map[string]any{"artifact": map[string]any{"revision": "1.5.2@sha256:abc"}})},
			wantPull: "oci://ghcr.io/home-operations/charts echo 1.5.2",
		},
		{
			name: "OCIRepository by digest only: refused", chart: ociChartRef, spec: chartRef(),
			sources: []runtime.Object{oci(map[string]any{"digest": "sha256:abc"}, map[string]any{"artifact": map[string]any{"revision": "sha256:abc"}})},
			wantErr: "pinned by digest",
		},
		{
			name: "HelmRepository (https) with an exact version", chart: helmRepoSpec,
			spec:    chartSpec("echo", "HelmRepository", map[string]any{"version": "2.0.0", "sourceRef": map[string]any{"kind": "HelmRepository", "name": "charts", "namespace": "flux-system"}}),
			sources: []runtime.Object{https}, wantPull: "https://charts.example.com echo 2.0.0",
		},
		{
			// A failed upgrade attempt is not what runs: the deployed entry of status.history is.
			name: "HelmRepository version range: the deployed version, not the last attempt", chart: helmRepoSpec,
			spec: chartSpec("echo", "HelmRepository", map[string]any{"version": "^2.0.0", "sourceRef": map[string]any{"kind": "HelmRepository", "name": "charts", "namespace": "flux-system"}}),
			status: map[string]any{"lastAttemptedRevision": "2.9.0", "history": []any{
				map[string]any{"chartVersion": "2.9.0", "status": "failed"},
				map[string]any{"chartVersion": "2.3.1", "status": "deployed"},
			}},
			sources:  []runtime.Object{https},
			wantPull: "https://charts.example.com echo 2.3.1",
		},
		{
			name: "HelmRepository version range, nothing deployed yet: refused", chart: helmRepoSpec,
			spec:    chartSpec("echo", "HelmRepository", map[string]any{"version": "^2.0.0", "sourceRef": map[string]any{"kind": "HelmRepository", "name": "charts", "namespace": "flux-system"}}),
			status:  map[string]any{"lastAttemptedRevision": "2.9.0"},
			sources: []runtime.Object{https}, wantErr: "not an exact version",
		},
		{
			name: "post-renderers can change the rendered resources: refused", chart: ociChartRef,
			spec:    mergeSpec(chartRef(), map[string]any{"postRenderers": []any{map[string]any{"kustomize": map[string]any{"patches": []any{}}}}}),
			sources: []runtime.Object{oci(map[string]any{"tag": "1.4.0"}, nil)}, wantErr: "spec.postRenderers",
		},
		{
			name: "OCIRepository pinned by digest (with a tag): refused, a tag pull cannot prove the digest", chart: ociChartRef, spec: chartRef(),
			sources: []runtime.Object{oci(map[string]any{"tag": "1.4.0", "digest": "sha256:abc"}, nil)}, wantErr: "digest",
		},
		{
			name: "OCIRepository url with a trailing slash", chart: ociChartRef, spec: chartRef(),
			sources:  []runtime.Object{ociRepo("default", "echo", map[string]any{"url": "oci://ghcr.io/home-operations/charts/echo/", "ref": map[string]any{"tag": "1.4.0"}}, nil)},
			wantPull: "oci://ghcr.io/home-operations/charts echo 1.4.0",
		},
		{
			// An invalid repository must be reported as such, not masked by a version from status.
			name: "invalid repository URL is reported, not masked", chart: ociChartRef, spec: chartRef(),
			sources: []runtime.Object{ociRepo("default", "echo", map[string]any{"url": "http://insecure.example.com/charts/echo", "ref": map[string]any{"tag": "1.4.0"}}, map[string]any{"artifact": map[string]any{"revision": "1.4.0@sha256:x"}})},
			wantErr: "https:// or oci://",
		},
		{
			name: "HelmRepository of type oci", chart: helmRepoSpec,
			spec:     chartSpec("echo", "HelmRepository", map[string]any{"version": "2.0.0", "sourceRef": map[string]any{"kind": "HelmRepository", "name": "charts", "namespace": "flux-system"}}),
			sources:  []runtime.Object{helmRepo("flux-system", "charts", map[string]any{"url": "oci://ghcr.io/acme/charts", "type": "oci"})},
			wantPull: "oci://ghcr.io/acme/charts echo 2.0.0",
		},
		{
			name: "pulling is off (the default): refused with how to enable it", chart: ociChartRef, spec: chartRef(),
			sources: []runtime.Object{oci(map[string]any{"tag": "1.4.0"}, nil)}, noPull: true,
			wantErr: "enable helm.pullRemoteCharts",
		},
		{
			name: "valuesFrom adds values trikor cannot read: refused", chart: ociChartRef,
			spec:    mergeSpec(chartRef(), map[string]any{"valuesFrom": []any{map[string]any{"kind": "ConfigMap", "name": "echo-values"}}}),
			sources: []runtime.Object{oci(map[string]any{"tag": "1.4.0"}, nil)}, wantErr: "spec.valuesFrom",
		},
		{
			name: "Flux substitution in the values: refused", chart: ociChartRef, spec: chartRef(),
			sources: []runtime.Object{oci(map[string]any{"tag": "1.4.0"}, nil)},
			file:    func(s string) string { return strings.Replace(s, "replicas: 1", "replicas: ${ECHO_REPLICAS}", 1) },
			wantErr: "substitution",
		},
		{
			name: "chartRef to a HelmChart: refused", chart: ociChartRef,
			spec:    map[string]any{"chartRef": map[string]any{"kind": "HelmChart", "name": "echo"}},
			wantErr: "chartRef kind HelmChart",
		},
		{
			name: "OCIRepository not in the cluster", chart: ociChartRef, spec: chartRef(),
			wantErr: "OCIRepository default/echo not found",
		},
		{
			name: "values files inside the remote chart: refused", chart: helmRepoSpec,
			spec:    chartSpec("echo", "HelmRepository", map[string]any{"version": "2.0.0", "valuesFiles": []any{"values-prod.yaml"}, "sourceRef": map[string]any{"kind": "HelmRepository", "name": "charts", "namespace": "flux-system"}}),
			sources: []runtime.Object{https}, wantErr: "values files inside the chart",
		},
		{
			name: "the key does not reach this workload: refused (render proves it)", chart: ociChartRef, spec: chartRef(),
			sources: []runtime.Object{oci(map[string]any{"tag": "1.4.0"}, nil)}, helm: topLevelHelm{otherWorkload: true},
			wantErr: "no values key controls",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := topLevelRelease(tt.chart)
			if tt.file != nil {
				content = tt.file(content)
			}
			hr := echoRelease(tt.spec, nil)
			if tt.status != nil {
				hr.Object["status"] = tt.status
			}
			p := &fakePuller{}
			l := &Locator{Client: client(append([]runtime.Object{ks, ours, hr}, tt.sources...)...), RepoDir: repo(t, map[string]string{topLevelFile: content}),
				RepoURL: repoURL, Helm: tt.helm, Pull: p}
			if tt.noPull {
				l.Pull = nil
			}
			got, err := l.Locate(context.Background(), echo(echoCur))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(p.pulls) != 1 || p.pulls[0] != tt.wantPull {
				t.Errorf("pulls = %q, want [%q]", p.pulls, tt.wantPull)
			}
			parts := strings.Fields(tt.wantPull)
			want := domain.ChartRef{RepoURL: parts[0], Name: parts[1], Version: parts[2], Release: "echo", Namespace: "default",
				Inline: &domain.InlineValues{Document: 0, Path: "spec.values"}}
			if got == nil || got.FilePath != topLevelFile || got.Format != domain.HelmValues || got.Strategy != "flux" ||
				got.YAMLPaths["app"] != "spec.values.resources" || got.Chart == nil || got.Chart.Inline == nil ||
				got.Chart.RepoURL != want.RepoURL || got.Chart.Name != want.Name || got.Chart.Version != want.Version ||
				got.Chart.Release != want.Release || got.Chart.Namespace != want.Namespace || *got.Chart.Inline != *want.Inline {
				t.Fatalf("got %+v (chart %+v)\nwant chart %+v, path spec.values.resources", got, got.Chart, want)
			}
		})
	}
}

// A container-keyed block that matches the cluster keeps the existing path: no download.
func TestLocateHelmReleaseRemoteChartPrefersKeyedBlock(t *testing.T) {
	ks := kustomization("flux-system", "echo", "./"+echoDir, gitSource("flux-system"), nil)
	ours := gitRepo("flux-system", "flux-system", repoURL, map[string]any{"branch": "main"})
	p := &fakePuller{}
	hrFile := string(testutil.ReadGolden(t, "helm/helmrelease-inline.in.yaml"))
	l := &Locator{Client: client(ks, ours, echoRelease(chartRef(), nil)), RepoDir: repo(t, map[string]string{echoFile: hrFile}), RepoURL: repoURL, Pull: p}
	got, err := l.Locate(context.Background(), echo(echoCur))
	if err != nil || got == nil || got.YAMLPaths["app"] != echoPath || len(p.pulls) != 0 {
		t.Fatalf("got %+v, %v; pulls %q (want the keyed block, no pull)", got, err, p.pulls)
	}
}

// With the real helm: a pulled single-container chart that reads top-level .Values.resources.
// locate → patch the HelmRelease's spec.values → full render validation, and the diff is golden.
func TestRemoteChartPatchesAndValidatesWithRealHelm(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	chart := t.TempDir()
	for name, body := range map[string]string{
		"Chart.yaml":  "apiVersion: v2\nname: echo\nversion: 1.4.0\n",
		"values.yaml": "replicas: 1\nresources: {}\n",
		"templates/deployment.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: {{ .Release.Name }}\n  namespace: {{ .Release.Namespace }}\nspec:\n" +
			"  replicas: {{ .Values.replicas }}\n  template:\n    spec:\n      containers:\n      - name: app\n        image: echo:1\n" +
			"        resources:\n          {{- toYaml .Values.resources | nindent 10 }}\n",
	} {
		p := filepath.Join(chart, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pull := chartAt(chart)
	render := helmprobe.ExecRenderer{}
	in := topLevelRelease(ociChartRef)
	dir := repo(t, map[string]string{topLevelFile: in})
	ks := kustomization("flux-system", "echo", "./"+echoDir, gitSource("flux-system"), nil)
	ours := gitRepo("flux-system", "flux-system", repoURL, map[string]any{"branch": "main"})
	oci := ociRepo("default", "echo", map[string]any{"url": "oci://ghcr.io/home-operations/charts/echo", "ref": map[string]any{"tag": "1.4.0"}}, nil)
	l := &Locator{Client: client(ks, ours, oci, echoRelease(chartRef(), nil)), RepoDir: dir, RepoURL: repoURL, Helm: render, Pull: pull}
	loc, err := l.Locate(context.Background(), echo(echoCur))
	if err != nil || loc == nil {
		t.Fatalf("Locate = %+v, %v", loc, err)
	}
	rec := domain.Recommendation{
		Workload: domain.WorkloadRef{Namespace: "default", Kind: domain.Deployment, Name: "echo"},
		Containers: []domain.ContainerRec{{Container: "app", Current: echoCur,
			Proposed: domain.Resources{CPURequestMilli: 5, MemRequestBytes: 40 << 20, MemLimitBytes: 80 << 20}}},
	}
	v := validate.Validator{
		HelmRender: func(ctx context.Context, release, ns, chartDir string, files []string) ([]byte, error) {
			return render.RenderIn(ctx, release, ns, chartDir, files, nil)
		},
		ChartPull: pull.Pull,
	}
	before, err := v.Snapshot(context.Background(), dir, *loc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (helm.Patcher{}).Apply(dir, *loc, rec); err != nil {
		t.Fatal(err)
	}
	after, err := v.Snapshot(context.Background(), dir, *loc)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Check(before, after, *loc, rec); err != nil {
		t.Fatalf("validation: %v", err)
	}
	out, err := os.ReadFile(filepath.Join(dir, topLevelFile))
	if err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "helm/helmrelease-remote-toplevel.out.yaml", out)
}

// chartAt is a Puller that always returns the same local chart.
type chartAt string

func (c chartAt) Pull(context.Context, string, string, string) (string, error) { return string(c), nil }

// Two containers, one with a keyed block and one without: with pulling on, the chart is rendered
// for both instead of locating only one of them.
func TestLocateHelmReleasePartialMatchRendersAll(t *testing.T) {
	ks := kustomization("flux-system", "echo", "./"+echoDir, gitSource("flux-system"), nil)
	ours := gitRepo("flux-system", "flux-system", repoURL, map[string]any{"branch": "main"})
	oci := ociRepo("default", "echo", map[string]any{"url": "oci://ghcr.io/x/charts/echo", "ref": map[string]any{"tag": "1.4.0"}}, nil)
	content := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: echo\nspec:\n" + ociChartRef +
		"  values:\n    app:\n      resources:\n        requests:\n          cpu: 10m\n          memory: 64Mi\n        limits:\n          memory: 128Mi\n"
	w := echo(echoCur)
	w.Containers = append(w.Containers, domain.Container{Name: "sidecar", Current: domain.Resources{CPURequestMilli: 5}})
	p := &fakePuller{}
	l := &Locator{Client: client(ks, ours, oci, echoRelease(chartRef(), nil)), RepoDir: repo(t, map[string]string{topLevelFile: content}),
		RepoURL: repoURL, Helm: twoContainerHelm{}, Pull: p}
	got, err := l.Locate(context.Background(), w)
	if err != nil || got == nil || len(p.pulls) != 1 || got.YAMLPaths["app"] != "spec.values.app.resources" || got.YAMLPaths["sidecar"] != "spec.values.sidecar.resources" {
		t.Fatalf("got %+v, %v; pulls %q", got, err, p.pulls)
	}
}

// twoContainerHelm: <container>.resources reaches that container of Deployment echo.
type twoContainerHelm struct{}

func (twoContainerHelm) Render(_ context.Context, _, _ string, _ []string, extra []byte) ([]byte, error) {
	cpu := map[string]string{"app": "1m", "sidecar": "1m"}
	for c := range cpu {
		if strings.HasPrefix(string(extra), c+":\n  resources:") {
			cpu[c] = "777m"
		}
	}
	return []byte("kind: Deployment\nmetadata:\n  name: echo\nspec:\n  template:\n    spec:\n      containers:\n" +
		"      - name: app\n        resources:\n          requests:\n            cpu: " + cpu["app"] + "\n" +
		"      - name: sidecar\n        resources:\n          requests:\n            cpu: " + cpu["sidecar"] + "\n"), nil
}

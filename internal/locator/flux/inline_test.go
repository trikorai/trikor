package flux

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/helm"
	"github.com/trikorai/trikor/internal/testutil"
	"github.com/trikorai/trikor/internal/validate"
)

const (
	echoDir  = "kubernetes/apps/default/echo/app"
	echoFile = echoDir + "/helmrelease.yaml"
	echoPath = "spec.values.controllers.echo.containers.app.resources"
)

// echoRelease is the cluster's HelmRelease, applied by Flux Kustomization flux-system/echo.
func echoRelease(spec map[string]any, labels map[string]string) *unstructured.Unstructured {
	hr := helmRelease("default", "echo", spec)
	if labels == nil {
		labels = map[string]string{KustomizeNameLabel: "echo", KustomizeNamespaceLabel: "flux-system"}
	}
	hr.SetLabels(labels)
	return hr
}

func chartRef() map[string]any {
	return map[string]any{"chartRef": map[string]any{"kind": "OCIRepository", "name": "echo"}}
}

// echo is the workload as the cluster runs it: cpu 10m, memory 64Mi / limit 128Mi, as in the file.
func echo(cur domain.Resources) domain.Workload {
	return domain.Workload{
		Ref:        domain.WorkloadRef{Namespace: "default", Kind: domain.Deployment, Name: "echo"},
		Labels:     map[string]string{HelmNameLabel: "echo", HelmNamespaceLabel: "default"},
		Containers: []domain.Container{{Name: "app", Current: cur}},
	}
}

var echoCur = domain.Resources{CPURequestMilli: 10, MemRequestBytes: 64 << 20, MemLimitBytes: 128 << 20}

func TestLocateHelmReleaseInlineValues(t *testing.T) {
	hrFile := string(testutil.ReadGolden(t, "helm/helmrelease-inline.in.yaml"))
	ks := kustomization("flux-system", "echo", "./"+echoDir, gitSource("flux-system"), nil)
	ours := gitRepo("flux-system", "flux-system", repoURL, map[string]any{"branch": "main"})
	tests := []struct {
		name    string
		files   map[string]string // added to the HelmRelease file
		objs    []runtime.Object  // replaces ks + ours
		hr      *unstructured.Unstructured
		cur     domain.Resources
		want    string // YAML path for container app; "" with wantErr "" = not ours (nil, nil)
		wantErr string
	}{
		{name: "chartRef (OCI)", hr: echoRelease(chartRef(), nil), want: echoPath},
		{name: "chart from a HelmRepository", hr: echoRelease(chartSpec("app-template", "HelmRepository", nil), nil), want: echoPath},
		{
			name: "chart from this repo, inline values set the key",
			hr: echoRelease(mergeSpec(chartSpec("./charts/shop", "GitRepository", nil),
				map[string]any{"values": map[string]any{"app": map[string]any{"resources": map[string]any{}}}}), nil),
			files: map[string]string{
				"charts/shop/Chart.yaml":  "apiVersion: v2\nname: shop\nversion: 0.1.0\n",
				"charts/shop/values.yaml": "app:\n  resources:\n    requests:\n      cpu: 1\n",
			},
			want: echoPath,
		},
		{
			name: "chart by URL, no sourceRef",
			hr: echoRelease(map[string]any{"chart": map[string]any{"kind": "OCIRepository", "spec": map[string]any{
				"url": "oci://ghcr.io/x/charts/echo", "ref": map[string]any{"tag": "1.0.0"}}}}, nil),
			want: echoPath,
		},
		{
			name: "chart by URL: error names the URL, not <nil>",
			hr: echoRelease(map[string]any{"chart": map[string]any{"kind": "OCIRepository", "spec": map[string]any{
				"url": "oci://ghcr.io/x/charts/echo"}}}, nil),
			cur:     domain.Resources{CPURequestMilli: 99},
			wantErr: "the chart comes from oci://ghcr.io/x/charts/echo, not this repo",
		},
		{name: "file differs from the cluster", hr: echoRelease(chartRef(), nil), cur: domain.Resources{CPURequestMilli: 20, MemRequestBytes: 64 << 20, MemLimitBytes: 128 << 20}, wantErr: "matches what the cluster runs"},
		{name: "no Flux Kustomization label", hr: echoRelease(chartRef(), map[string]string{"app": "echo"}), wantErr: "not applied by a Flux Kustomization"},
		{name: "Kustomization not in the cluster", hr: echoRelease(chartRef(), nil), objs: []runtime.Object{ours}, wantErr: "Kustomization flux-system/echo not found"},
		{
			name: "Kustomization from another repo is not ours",
			hr:   echoRelease(chartRef(), nil),
			objs: []runtime.Object{ks, gitRepo("flux-system", "flux-system", "https://github.com/other/home-ops", nil)},
		},
		{name: "HelmRelease file not under the Kustomization path", hr: echoRelease(chartRef(), nil), objs: []runtime.Object{kustomization("flux-system", "echo", "./elsewhere", gitSource("flux-system"), nil), ours}, wantErr: "not found under elsewhere"},
		{
			name:    "two HelmRelease files with that name",
			hr:      echoRelease(chartRef(), nil),
			files:   map[string]string{echoDir + "/copy.yaml": hrFile},
			wantErr: "2 HelmRelease",
		},
		{
			name:    "HelmRelease for another namespace is ignored",
			hr:      echoRelease(chartRef(), nil),
			files:   map[string]string{echoDir + "/other.yaml": strings.Replace(hrFile, "  name: echo\nspec:\n  interval: 1h", "  name: echo\n  namespace: media\nspec:\n  interval: 1h", 1)},
			want:    echoPath,
			wantErr: "",
		},
		{
			name: "two blocks match: ambiguous",
			hr:   echoRelease(chartRef(), nil),
			files: map[string]string{echoFile: strings.Replace(hrFile, "    service:\n",
				"      echo2:\n        containers:\n          app:\n            resources:\n              requests:\n                cpu: 10m\n                memory: 64Mi\n              limits:\n                memory: 128Mi\n    service:\n", 1)},
			wantErr: "2 blocks",
		},
		{
			name:    "values with Flux substitution never match",
			hr:      echoRelease(chartRef(), nil),
			files:   map[string]string{echoFile: strings.Replace(hrFile, "memory: 64Mi", "memory: ${ECHO_MEM}", 1)},
			wantErr: "matches what the cluster runs",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := map[string]string{echoFile: hrFile}
			for k, v := range tt.files {
				fs[k] = v
			}
			objs := tt.objs
			if objs == nil {
				objs = []runtime.Object{ks, ours}
			}
			cur := tt.cur
			if cur == (domain.Resources{}) {
				cur = echoCur
			}
			l := &Locator{Client: client(append(objs, tt.hr)...), RepoDir: repo(t, fs), RepoURL: repoURL, Helm: &inlineHelm{}}
			got, err := l.Locate(context.Background(), echo(cur))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == "" {
				if got != nil {
					t.Fatalf("got %+v, want nil (not ours)", got)
				}
				return
			}
			want := domain.SourceLocation{RepoURL: repoURL, Revision: "main", FilePath: echoFile, Format: domain.HelmValues, Strategy: "flux", YAMLPaths: map[string]string{"app": tt.want}}
			if got == nil || got.FilePath != want.FilePath || got.Format != want.Format || got.Revision != want.Revision ||
				got.Strategy != want.Strategy || got.RepoURL != want.RepoURL || len(got.YAMLPaths) != 1 || got.YAMLPaths["app"] != tt.want {
				t.Fatalf("got %+v\nwant %+v", got, want)
			}
		})
	}
}

// inlineHelm reports the sentinel at app.resources for container "app" of Deployment echo,
// so a chart in this repo resolves to a key the inline values then override.
type inlineHelm struct{}

func (inlineHelm) Render(_ context.Context, _, _ string, _ []string, extra []byte) ([]byte, error) {
	cpu := "1"
	if strings.HasPrefix(string(extra), "app:\n  resources:") {
		cpu = "777m"
	}
	return []byte("kind: Deployment\nmetadata:\n  name: echo\nspec:\n  template:\n    spec:\n      containers:\n      - name: app\n        resources:\n          requests:\n            cpu: " + cpu + "\n"), nil
}

// The location must drive the real patcher and validator: locate → patch → validate on one file,
// and the diff is the golden (only the three resource values change).
func TestInlineLocationPatchesAndValidates(t *testing.T) {
	in := testutil.ReadGolden(t, "helm/helmrelease-inline.in.yaml")
	dir := repo(t, map[string]string{echoFile: string(in)})
	ks := kustomization("flux-system", "echo", "./"+echoDir, gitSource("flux-system"), nil)
	ours := gitRepo("flux-system", "flux-system", repoURL, map[string]any{"branch": "main"})
	l := &Locator{Client: client(ks, ours, echoRelease(chartRef(), nil)), RepoDir: dir, RepoURL: repoURL}
	loc, err := l.Locate(context.Background(), echo(echoCur))
	if err != nil || loc == nil {
		t.Fatalf("Locate = %+v, %v", loc, err)
	}
	rec := domain.Recommendation{
		Workload: domain.WorkloadRef{Namespace: "default", Kind: domain.Deployment, Name: "echo"},
		Containers: []domain.ContainerRec{{
			Container: "app", Current: echoCur,
			Proposed: domain.Resources{CPURequestMilli: 5, MemRequestBytes: 40 << 20, MemLimitBytes: 80 << 20},
		}},
	}
	v := validate.Validator{}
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
		t.Fatal(err)
	}
	testutil.Golden(t, "helm/helmrelease-inline.out.yaml", after)
}

// A HelmRelease file reachable only through a symlink is not in the repo.
func TestFindHelmReleaseSkipsSymlinks(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "hr.yaml")
	if err := os.WriteFile(outside, []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: echo\nspec: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "hr.yaml")); err != nil {
		t.Fatal(err)
	}
	if hits, err := findHelmRelease(dir, "echo", ""); err != nil || len(hits) != 0 {
		t.Fatalf("findHelmRelease = %v, %v; want none", hits, err)
	}
}

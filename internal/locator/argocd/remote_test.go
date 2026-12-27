package argocd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
)

const (
	chartRepo = "https://charts.example.com"
	// The remote chart's own default (read-only): overridden by inserting into our values.
	chartDefaults = "api:\n  resources:\n    requests:\n      cpu: 1\n"
)

// fakePuller "downloads" a chart with chartDefaults as its values.yaml.
type fakePuller struct{ calls int }

func (f *fakePuller) Pull(_ context.Context, _, name, version string) (string, error) {
	f.calls++
	dir := filepath.Join(os.TempDir(), "trikor-test-chart-"+name+"-"+version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "Chart.yaml"), []byte("apiVersion: v2\nname: "+name+"\nversion: "+version+"\n"), 0o644); err != nil {
		return "", err
	}
	return dir, os.WriteFile(filepath.Join(dir, "values.yaml"), []byte(chartDefaults), 0o644)
}

// remoteApp is the live Application CR: a single source with a remote chart.
func remoteApp(helm map[string]any, version string) *unstructured.Unstructured {
	src := map[string]any{"repoURL": chartRepo, "chart": "shop", "targetRevision": version}
	if helm != nil {
		src["helm"] = helm
	}
	return app("shop", src, map[string]any{"kind": "Deployment", "name": "checkout", "namespace": "shop"})
}

// appManifest is the same Application as committed in the GitOps repo.
func appManifest(name, version, helm string) string {
	return "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: " + name + "\n  namespace: argocd\nspec:\n  project: default\n  source:\n    repoURL: " + chartRepo + "\n    chart: shop\n    targetRevision: " + version + "\n" + helm
}

func TestLocateRemoteChartInline(t *testing.T) {
	inline := func(doc int, path string) *domain.ChartRef {
		return &domain.ChartRef{RepoURL: chartRepo, Name: "shop", Version: "1.2.3", Release: "shop", Namespace: "shop", Inline: &domain.InlineValues{Document: doc, Path: path}}
	}
	tests := []struct {
		name       string
		files      map[string]string
		live       *unstructured.Unstructured
		noPuller   bool
		wantFile   string
		wantFormat domain.SourceFormat
		wantPath   string
		wantChart  *domain.ChartRef
		wantErr    string
		wantNil    bool
	}{
		{
			name:     "valuesObject without the key: insert into the Application",
			files:    map[string]string{"apps/shop.yaml": appManifest("shop", "1.2.3", "    helm:\n      valuesObject:\n        replicas: 2\n")},
			live:     remoteApp(map[string]any{"valuesObject": map[string]any{"replicas": int64(2)}}, "1.2.3"),
			wantFile: "apps/shop.yaml", wantFormat: domain.HelmValues, wantPath: "spec.source.helm.valuesObject.api.resources",
			wantChart: inline(0, "spec.source.helm.valuesObject"),
		},
		{
			name:     "no inline values at all: valuesObject is created",
			files:    map[string]string{"apps/shop.yaml": appManifest("shop", "1.2.3", "")},
			live:     remoteApp(nil, "1.2.3"),
			wantFile: "apps/shop.yaml", wantFormat: domain.HelmValues, wantPath: "spec.source.helm.valuesObject.api.resources",
			wantChart: inline(0, "spec.source.helm.valuesObject"),
		},
		{
			name:     "values: | block string",
			files:    map[string]string{"apps/shop.yaml": appManifest("shop", "1.2.3", "    helm:\n      values: |\n        api:\n          resources:\n            requests:\n              cpu: 2\n")},
			live:     remoteApp(map[string]any{"values": "api: {}\n"}, "1.2.3"),
			wantFile: "apps/shop.yaml", wantFormat: domain.HelmValuesInline, wantPath: "api.resources",
			wantChart: inline(0, "spec.source.helm.values"),
		},
		{
			name:     "second Application in a multi-document file",
			files:    map[string]string{"apps/all.yaml": appManifest("other", "1.0.0", "") + "---\n" + appManifest("shop", "1.2.3", "")},
			live:     remoteApp(nil, "1.2.3"),
			wantFile: "apps/all.yaml", wantFormat: domain.HelmValues, wantPath: "spec.source.helm.valuesObject.api.resources",
			wantChart: inline(1, "spec.source.helm.valuesObject"),
		},
		{name: "pulling disabled (helm.pullRemoteCharts off)", files: map[string]string{"apps/shop.yaml": appManifest("shop", "1.2.3", "")}, live: remoteApp(nil, "1.2.3"), noPuller: true, wantErr: "helm.pullRemoteCharts"},
		{name: "unpinned chart version", files: map[string]string{"apps/shop.yaml": appManifest("shop", "1.x", "")}, live: remoteApp(nil, "1.x"), wantErr: "exact version"},
		{name: "values and valuesObject both set", files: map[string]string{"apps/shop.yaml": appManifest("shop", "1.2.3", "    helm:\n      values: |\n        a: 1\n      valuesObject:\n        b: 2\n")}, live: remoteApp(nil, "1.2.3"), wantErr: "both"},
		{name: "parameters override the key", files: map[string]string{"apps/shop.yaml": appManifest("shop", "1.2.3", "    helm:\n      parameters:\n      - name: api.resources.requests.cpu\n        value: \"2\"\n")}, live: remoteApp(nil, "1.2.3"), wantErr: "parameter"},
		{name: "value files inside the remote chart", files: map[string]string{"apps/shop.yaml": appManifest("shop", "1.2.3", "    helm:\n      valueFiles: [values-prod.yaml]\n")}, live: remoteApp(nil, "1.2.3"), wantErr: "value files inside"},
		{name: "Application not committed in this repo (UI or ApplicationSet)", files: map[string]string{"README.md": "x"}, live: remoteApp(nil, "1.2.3"), wantNil: true},
		{name: "same Application committed twice", files: map[string]string{"a.yaml": appManifest("shop", "1.2.3", ""), "b.yaml": appManifest("shop", "1.2.3", "")}, live: remoteApp(nil, "1.2.3"), wantErr: "ambiguous"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := &Locator{Client: client(tt.live), RepoDir: repo(t, tt.files), RepoURL: repoURL, Helm: fakeHelm{}}
			if !tt.noPuller {
				l.Pull = &fakePuller{}
			}
			got, err := l.Locate(context.Background(), checkout(nil))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if !errors.Is(err, yamledit.ErrUnsupported) {
					t.Errorf("refusal must be ErrUnsupported: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantNil {
				if got != nil {
					t.Fatalf("want nil, got %+v", got)
				}
				return
			}
			if got == nil || got.FilePath != tt.wantFile || got.Format != tt.wantFormat || got.YAMLPaths["api"] != tt.wantPath || got.Strategy != "argocd" {
				t.Fatalf("got %+v", got)
			}
			if !reflect.DeepEqual(got.Chart, tt.wantChart) {
				t.Errorf("Chart = %+v (inline %+v), want %+v (inline %+v)", got.Chart, got.Chart.Inline, tt.wantChart, tt.wantChart.Inline)
			}
		})
	}
}

func TestLocateRemoteChartMultiSource(t *testing.T) {
	multi := func(valueFiles ...any) *unstructured.Unstructured {
		a := app("shop", nil, map[string]any{"kind": "Deployment", "name": "checkout", "namespace": "shop"})
		delete(a.Object["spec"].(map[string]any), "source")
		a.Object["spec"].(map[string]any)["sources"] = []any{
			map[string]any{"repoURL": chartRepo, "chart": "shop", "targetRevision": "1.2.3", "helm": map[string]any{"valueFiles": valueFiles}},
			map[string]any{"repoURL": repoURL, "targetRevision": "main", "ref": "values"},
		}
		return a
	}
	files := map[string]string{"envs/prod/shop.yaml": "replicas: 3\n", "envs/base/shop.yaml": "replicas: 1\n"}
	tests := []struct {
		name      string
		live      *unstructured.Unstructured
		wantFile  string
		wantChart *domain.ChartRef
		wantErr   string
	}{
		{
			name: "$values file: insert into the last repo values file", live: multi("$values/envs/base/shop.yaml", "$values/envs/prod/shop.yaml"),
			wantFile:  "envs/prod/shop.yaml",
			wantChart: &domain.ChartRef{RepoURL: chartRepo, Name: "shop", Version: "1.2.3", Release: "shop", Namespace: "shop", ValueFiles: []string{"envs/base/shop.yaml", "envs/prod/shop.yaml"}},
		},
		{name: "values file inside the remote chart", live: multi("values-prod.yaml", "$values/envs/prod/shop.yaml"), wantErr: "value files inside"},
		{name: "values file from another source's ref", live: multi("$other/x.yaml"), wantErr: "$other"},
		{name: "values path escaping the repo ($values/..)", live: multi("$values/.."), wantErr: "outside the repo"},
		{name: "values path escaping the repo ($values/a/../../x)", live: multi("$values/a/../../x.yaml"), wantErr: "outside the repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := &Locator{Client: client(tt.live), RepoDir: repo(t, files), RepoURL: repoURL, Helm: fakeHelm{}, Pull: &fakePuller{}}
			got, err := l.Locate(context.Background(), checkout(nil))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || got.FilePath != tt.wantFile || got.Format != domain.HelmValues || got.YAMLPaths["api"] != "api.resources" || got.Revision != "main" {
				t.Fatalf("got %+v", got)
			}
			if !reflect.DeepEqual(got.Chart, tt.wantChart) {
				t.Errorf("Chart = %+v, want %+v", got.Chart, tt.wantChart)
			}
		})
	}
}

// The render namespace is the Application's destination namespace (what ArgoCD passes to Helm),
// else the workload's own.
func TestRemoteChartRenderNamespace(t *testing.T) {
	live := remoteApp(nil, "1.2.3")
	live.Object["spec"].(map[string]any)["destination"] = map[string]any{"namespace": "shop-prod"}
	l := &Locator{Client: client(live), RepoDir: repo(t, map[string]string{"apps/shop.yaml": appManifest("shop", "1.2.3", "")}),
		RepoURL: repoURL, Helm: fakeHelm{}, Pull: &fakePuller{}}
	got, err := l.Locate(context.Background(), checkout(nil))
	if err != nil || got == nil || got.Chart.Namespace != "shop-prod" {
		t.Fatalf("got %+v, %v; want Chart.Namespace shop-prod", got, err)
	}
}

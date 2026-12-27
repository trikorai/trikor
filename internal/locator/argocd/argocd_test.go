package argocd

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/trikorai/trikor/internal/domain"
)

const repoURL = "https://github.com/acme/gitops.git"

func app(name string, source map[string]any, resources ...map[string]any) *unstructured.Unstructured {
	res := make([]any, 0, len(resources))
	for _, r := range resources {
		res = append(res, r)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": name, "namespace": "argocd"},
		"spec":       map[string]any{"source": source},
		"status":     map[string]any{"resources": res},
	}}
}

func client(objs ...runtime.Object) *dynfake.FakeDynamicClient {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{ApplicationGVR: "ApplicationList"}, objs...)
}

func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, c := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const deployYAML = "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: checkout\nspec:\n  template:\n    spec:\n      containers:\n      - name: api\n"

func checkout(labels map[string]string) domain.Workload {
	return domain.Workload{
		Ref:        domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "checkout"},
		Labels:     labels,
		Containers: []domain.Container{{Name: "api"}},
	}
}

// fakeHelm reports the sentinel only for "api.resources".
type fakeHelm struct{}

func (fakeHelm) Render(_ context.Context, _, _ string, _ []string, extra []byte) ([]byte, error) {
	cpu := "1"
	if strings.HasPrefix(string(extra), "api:\n  resources:") {
		cpu = "777m"
	}
	return []byte("kind: Deployment\nmetadata:\n  name: checkout\nspec:\n  template:\n    spec:\n      containers:\n      - name: api\n        resources:\n          requests:\n            cpu: " + cpu + "\n"), nil
}

func TestLocate(t *testing.T) {
	files := map[string]string{
		"apps/shop/deploy.yaml":            deployYAML,
		"overlays/prod/kustomization.yaml": "resources:\n- ../../base\n",
		"charts/shop/Chart.yaml":           "apiVersion: v2\nname: shop\nversion: 0.1.0\n",
		"charts/shop/values.yaml":          "api:\n  resources:\n    requests:\n      cpu: 1\n",
		"charts/shop/values-prod.yaml":     "api:\n  resources:\n    requests:\n      cpu: 2\n",
		"envs/prod/shop.yaml":              "api:\n  resources:\n    requests:\n      cpu: 3\n",
	}
	src := func(path string, extra map[string]any) map[string]any {
		m := map[string]any{"repoURL": repoURL, "path": path, "targetRevision": "main"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	byStatus := map[string]any{"kind": "Deployment", "name": "checkout", "namespace": "shop"}

	tests := []struct {
		name    string
		app     *unstructured.Unstructured
		labels  map[string]string
		want    *domain.SourceLocation
		wantErr string
	}{
		{
			name: "plain manifests via instance label",
			app:  app("shop", src("apps/shop", nil)), labels: map[string]string{InstanceLabel: "shop"},
			want: &domain.SourceLocation{FilePath: "apps/shop/deploy.yaml", Format: domain.Manifest, Strategy: "argocd"},
		},
		{
			name: "kustomize overlay via status.resources",
			app:  app("shop-prod", src("overlays/prod", nil), byStatus),
			want: &domain.SourceLocation{FilePath: "overlays/prod", Format: domain.Kustomize, Strategy: "argocd"},
		},
		{
			name: "helm chart with value files",
			app:  app("shop", src("charts/shop", map[string]any{"helm": map[string]any{"valueFiles": []any{"values-prod.yaml"}}}), byStatus),
			want: &domain.SourceLocation{FilePath: "charts/shop/values-prod.yaml", Format: domain.HelmValues, Strategy: "argocd"},
		},
		{
			name: "app from another repo is not ours",
			app:  app("shop", map[string]any{"repoURL": "https://github.com/other/repo", "path": "x"}, byStatus),
		},
		{
			name:    "this Git repo used as a Helm repository (chart, no path): refused",
			app:     app("shop", map[string]any{"repoURL": repoURL, "chart": "nginx"}, byStatus),
			wantErr: "no path or ref",
		},
		{
			name:    "multi-source $values unsupported",
			app:     app("shop", src("charts/shop", map[string]any{"helm": map[string]any{"valueFiles": []any{"$values/prod.yaml"}}}), byStatus),
			wantErr: "multi-source",
		},
		{
			// ArgoCD resolves valueFiles against the source path; values outside the chart but in
			// the repo are common (envs/prod/...) and must keep working.
			name: "values file outside the chart dir but inside the repo",
			app:  app("shop", src("charts/shop", map[string]any{"helm": map[string]any{"valueFiles": []any{"../../envs/prod/shop.yaml"}}}), byStatus),
			want: &domain.SourceLocation{FilePath: "envs/prod/shop.yaml", Format: domain.HelmValues, Strategy: "argocd"},
		},
		{
			name:    "parent traversal out of the repo refused",
			app:     app("shop", src("charts/shop", map[string]any{"helm": map[string]any{"valueFiles": []any{"../../../secret.yaml"}}}), byStatus),
			wantErr: "outside the repo",
		},
		{
			name:    "absolute path in valueFiles refused",
			app:     app("shop", src("charts/shop", map[string]any{"helm": map[string]any{"valueFiles": []any{"/etc/passwd"}}}), byStatus),
			wantErr: "outside the repo",
		},
		{
			name: "no matching app",
			app:  app("other", src("apps/shop", nil)),
		},
		{
			// spec.source.path comes from the cluster: it must stay inside the repo before any read.
			name:    "source path escaping the repo refused",
			app:     app("shop", src("../../outside", nil), byStatus),
			wantErr: "source path \"../../outside\" is outside the repo",
		},
		{
			name:    "absolute source path refused",
			app:     app("shop", src("/etc", nil), byStatus),
			wantErr: "is outside the repo",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := &Locator{Client: client(tt.app), RepoDir: repo(t, files), RepoURL: "git@github.com:acme/gitops.git", Helm: fakeHelm{}}
			got, err := l.Locate(context.Background(), checkout(tt.labels))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == nil {
				if got != nil {
					t.Fatalf("want nil, got %+v", got)
				}
				return
			}
			if got == nil || got.FilePath != tt.want.FilePath || got.Format != tt.want.Format || got.Strategy != tt.want.Strategy || got.Revision != "main" {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
			if tt.want.Format == domain.HelmValues {
				want := &domain.ChartRef{Dir: "charts/shop", Release: "shop", Namespace: "shop", ValueFiles: []string{tt.want.FilePath}}
				if !reflect.DeepEqual(got.Chart, want) {
					t.Errorf("Chart = %+v, want %+v", got.Chart, want)
				}
			} else if got.Chart != nil {
				t.Errorf("non-Helm location must not carry a chart: %+v", got.Chart)
			}
		})
	}
}

func TestNoArgoCDInstalled(t *testing.T) {
	l := &Locator{Client: client(), RepoDir: t.TempDir(), RepoURL: repoURL}
	got, err := l.Locate(context.Background(), checkout(nil))
	if err != nil || got != nil {
		t.Errorf("got %+v, %v", got, err)
	}
}

// A source path that is a symlinked directory leading out of the repo is refused too.
func TestLocateSourcePathSymlinkOut(t *testing.T) {
	dir := repo(t, map[string]string{"apps/shop/deploy.yaml": deployYAML})
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	byStatus := map[string]any{"kind": "Deployment", "name": "checkout", "namespace": "shop"}
	a := app("shop", map[string]any{"repoURL": repoURL, "path": "linked", "targetRevision": "main"}, byStatus)
	l := &Locator{Client: client(a), RepoDir: dir, RepoURL: "git@github.com:acme/gitops.git", Helm: fakeHelm{}}
	if _, err := l.Locate(context.Background(), checkout(nil)); err == nil || !strings.Contains(err.Error(), "outside the repo") {
		t.Fatalf("err = %v, want a refusal", err)
	}
}

// An Application manifest reachable only through a symlink is not "committed in this repo".
func TestFindManifestSkipsSymlinks(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(outside, []byte("apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: shop\n  namespace: argocd\nspec: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := repo(t, map[string]string{"README.md": "x"})
	if err := os.Symlink(outside, filepath.Join(dir, "app.yaml")); err != nil {
		t.Fatal(err)
	}
	file, _, node, err := (&Locator{RepoDir: dir}).findManifest("shop", "argocd")
	if err != nil || node != nil || file != "" {
		t.Fatalf("findManifest = %q, %v, %v; want nothing found", file, node, err)
	}
}

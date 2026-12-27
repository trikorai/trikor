package flux

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/trikorai/trikor/internal/domain"
)

const repoURL = "https://github.com/acme/gitops.git"

func object(apiVersion, kind, ns, name string, spec map[string]any, status map[string]any) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec":       spec,
	}
	if status != nil {
		obj["status"] = status
	}
	return &unstructured.Unstructured{Object: obj}
}

func gitRepo(ns, name, url string, ref map[string]any) *unstructured.Unstructured {
	return object("source.toolkit.fluxcd.io/v1", "GitRepository", ns, name, map[string]any{"url": url, "ref": ref}, nil)
}

func kustomization(ns, name, path string, source map[string]any, status map[string]any) *unstructured.Unstructured {
	return object("kustomize.toolkit.fluxcd.io/v1", "Kustomization", ns, name,
		map[string]any{"path": path, "sourceRef": source}, status)
}

func gitSource(name string) map[string]any {
	return map[string]any{"kind": "GitRepository", "name": name, "namespace": "flux-system"}
}

func helmRelease(ns, name string, spec map[string]any) *unstructured.Unstructured {
	return object("helm.toolkit.fluxcd.io/v2", "HelmRelease", ns, name, spec, nil)
}

func chartSpec(chart, kind string, extra map[string]any) map[string]any {
	spec := map[string]any{
		"chart":     chart,
		"sourceRef": map[string]any{"kind": kind, "name": "flux-system", "namespace": "flux-system"},
	}
	for k, v := range extra {
		spec[k] = v
	}
	return map[string]any{"chart": map[string]any{"spec": spec}}
}

// client registers a list kind for every API version the locator may try (the fake panics otherwise).
func client(objs ...runtime.Object) *dynfake.FakeDynamicClient {
	kinds := map[schema.GroupVersionResource]string{}
	for g, kind := range map[schema.GroupVersionResource]string{
		KustomizationGVR: "KustomizationList", HelmReleaseGVR: "HelmReleaseList", GitRepositoryGVR: "GitRepositoryList",
		HelmRepositoryGVR: "HelmRepositoryList", OCIRepositoryGVR: "OCIRepositoryList",
	} {
		for _, v := range versions(g) {
			kinds[v] = kind
		}
	}
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds, objs...)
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

// fakeHelm reports the sentinel only for "api.resources" and records the release it was asked about.
type fakeHelm struct {
	mu       sync.Mutex
	releases []string
}

func (f *fakeHelm) Render(_ context.Context, release, _ string, _ []string, extra []byte) ([]byte, error) {
	f.mu.Lock()
	f.releases = append(f.releases, release)
	f.mu.Unlock()
	cpu := "1"
	if strings.HasPrefix(string(extra), "api:\n  resources:") {
		cpu = "777m"
	}
	return []byte("kind: Deployment\nmetadata:\n  name: checkout\nspec:\n  template:\n    spec:\n      containers:\n      - name: api\n        resources:\n          requests:\n            cpu: " + cpu + "\n"), nil
}

var files = map[string]string{
	"apps/shop/deploy.yaml":            deployYAML,
	"clusters/prod/kustomization.yaml": "resources:\n- ../../base\n",
	"charts/shop/Chart.yaml":           "apiVersion: v2\nname: shop\nversion: 0.1.0\n",
	"charts/shop/values.yaml":          "api:\n  resources:\n    requests:\n      cpu: 1\n",
	"charts/shop/values-prod.yaml":     "api:\n  resources:\n    requests:\n      cpu: 2\n",
}

func TestLocateKustomization(t *testing.T) {
	branch := map[string]any{"branch": "main"}
	tests := []struct {
		name     string
		objs     []runtime.Object
		labels   map[string]string
		wantFile string
		wantFmt  domain.SourceFormat
		wantRev  string
		wantNil  bool
		wantErr  string
	}{
		{
			name:     "overlay dir via name+namespace labels",
			objs:     []runtime.Object{gitRepo("flux-system", "flux-system", repoURL, branch), kustomization("flux-system", "shop", "./clusters/prod", gitSource("flux-system"), nil)},
			labels:   map[string]string{KustomizeNameLabel: "shop", KustomizeNamespaceLabel: "flux-system"},
			wantFile: "clusters/prod", wantFmt: domain.Kustomize, wantRev: "main",
		},
		{
			name: "namespace label disambiguates equal names",
			objs: []runtime.Object{
				gitRepo("flux-system", "flux-system", repoURL, map[string]any{"tag": "v1.2.3"}),
				kustomization("team-a", "shop", "./nowhere", gitSource("flux-system"), nil),
				kustomization("flux-system", "shop", "./apps/shop", gitSource("flux-system"), nil),
			},
			labels:   map[string]string{KustomizeNameLabel: "shop", KustomizeNamespaceLabel: "flux-system"},
			wantFile: "apps/shop/deploy.yaml", wantFmt: domain.Manifest, wantRev: "v1.2.3",
		},
		{
			name: "same name in two namespaces without a namespace label is ambiguous",
			objs: []runtime.Object{
				gitRepo("flux-system", "flux-system", repoURL, branch),
				kustomization("team-a", "shop", "./apps/shop", gitSource("flux-system"), nil),
				kustomization("flux-system", "shop", "./apps/shop", gitSource("flux-system"), nil),
			},
			labels:  map[string]string{KustomizeNameLabel: "shop"},
			wantErr: "ambiguous",
		},
		{
			name: "plain manifests via status.inventory when labels are missing",
			objs: []runtime.Object{
				gitRepo("flux-system", "flux-system", repoURL, branch),
				kustomization("flux-system", "shop", "apps/shop", gitSource("flux-system"),
					map[string]any{"inventory": map[string]any{"entries": []any{map[string]any{"id": "shop_checkout_apps_Deployment", "v": "v1"}}}}),
			},
			wantFile: "apps/shop/deploy.yaml", wantFmt: domain.Manifest, wantRev: "main",
		},
		{
			name:    "gitrepository of another repo is not ours",
			objs:    []runtime.Object{gitRepo("flux-system", "flux-system", "https://github.com/other/repo", branch), kustomization("flux-system", "shop", "./apps/shop", gitSource("flux-system"), nil)},
			labels:  map[string]string{KustomizeNameLabel: "shop"},
			wantNil: true,
		},
		{
			name: "oci source is unsupported",
			objs: []runtime.Object{kustomization("flux-system", "shop", "./apps/shop",
				map[string]any{"kind": "OCIRepository", "name": "shop"}, nil)},
			labels:  map[string]string{KustomizeNameLabel: "shop"},
			wantErr: "OCIRepository",
		},
		{
			name:    "missing gitrepository is reported",
			objs:    []runtime.Object{kustomization("flux-system", "shop", "./apps/shop", gitSource("gone"), nil)},
			labels:  map[string]string{KustomizeNameLabel: "shop"},
			wantErr: "GitRepository flux-system/gone not found",
		},
		{
			name:    "label names a kustomization that does not exist: let other locators try",
			objs:    []runtime.Object{gitRepo("flux-system", "flux-system", repoURL, branch)},
			labels:  map[string]string{KustomizeNameLabel: "ghost"},
			wantNil: true,
		},
		{
			name:    "workload without flux labels or inventory",
			objs:    []runtime.Object{gitRepo("flux-system", "flux-system", repoURL, branch), kustomization("flux-system", "other", "./apps/shop", gitSource("flux-system"), nil)},
			wantNil: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := &Locator{Client: client(tt.objs...), RepoDir: repo(t, files), RepoURL: "git@github.com:acme/gitops.git", Helm: &fakeHelm{}}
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
			if tt.wantNil {
				if got != nil {
					t.Fatalf("want nil, got %+v", got)
				}
				return
			}
			if got == nil || got.FilePath != tt.wantFile || got.Format != tt.wantFmt || got.Strategy != "flux" || got.Revision != tt.wantRev || got.RepoURL != "git@github.com:acme/gitops.git" {
				t.Fatalf("got %+v, want file %s format %v rev %s", got, tt.wantFile, tt.wantFmt, tt.wantRev)
			}
		})
	}
}

func TestLocateHelmRelease(t *testing.T) {
	branch := map[string]any{"branch": "main"}
	gr := gitRepo("flux-system", "flux-system", repoURL, branch)
	labels := map[string]string{HelmNameLabel: "shop", HelmNamespaceLabel: "shop"}
	tests := []struct {
		name        string
		hr          *unstructured.Unstructured
		wantFile    string
		wantRelease string
		wantErr     string
	}{
		{
			name:        "chart from git with valuesFiles",
			hr:          helmRelease("shop", "shop", chartSpec("./charts/shop", "GitRepository", map[string]any{"valuesFiles": []any{"values-prod.yaml"}})),
			wantFile:    "charts/shop/values-prod.yaml",
			wantRelease: "shop",
		},
		{
			name:        "release name defaults to targetNamespace-name",
			hr:          helmRelease("shop", "shop", mergeSpec(chartSpec("charts/shop", "GitRepository", nil), map[string]any{"targetNamespace": "prod"})),
			wantFile:    "charts/shop/values.yaml",
			wantRelease: "prod-shop",
		},
		{
			name:        "explicit releaseName wins",
			hr:          helmRelease("shop", "shop", mergeSpec(chartSpec("./charts/shop", "GitRepository", nil), map[string]any{"releaseName": "checkout-prod", "targetNamespace": "prod"})),
			wantFile:    "charts/shop/values.yaml",
			wantRelease: "checkout-prod",
		},
		{
			name:    "chart from a helm repository is unsupported",
			hr:      helmRelease("shop", "shop", chartSpec("nginx", "HelmRepository", nil)),
			wantErr: "HelmRepository",
		},
		{
			name: "inline values overriding the key are unsupported",
			hr: helmRelease("shop", "shop", mergeSpec(chartSpec("./charts/shop", "GitRepository", nil),
				map[string]any{"values": map[string]any{"api": map[string]any{"resources": map[string]any{"requests": map[string]any{"cpu": "3"}}}}})),
			wantErr: "inline spec.values",
		},
		{
			name: "inline values that do not touch the key are fine",
			hr: helmRelease("shop", "shop", mergeSpec(chartSpec("./charts/shop", "GitRepository", nil),
				map[string]any{"values": map[string]any{"replicaCount": int64(2)}})),
			wantFile:    "charts/shop/values.yaml",
			wantRelease: "shop",
		},
		{
			name:    "chart path without Chart.yaml",
			hr:      helmRelease("shop", "shop", chartSpec("./charts/missing", "GitRepository", nil)),
			wantErr: "Chart.yaml",
		},
		{
			name:    "parent traversal in valuesFiles refused",
			hr:      helmRelease("shop", "shop", chartSpec("./charts/shop", "GitRepository", map[string]any{"valuesFiles": []any{"../secret.yaml"}})),
			wantErr: "outside the repo",
		},
		{
			name:    "absolute path in valuesFiles refused",
			hr:      helmRelease("shop", "shop", chartSpec("./charts/shop", "GitRepository", map[string]any{"valuesFiles": []any{"/etc/passwd"}})),
			wantErr: "outside the repo",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &fakeHelm{}
			l := &Locator{Client: client(gr, tt.hr), RepoDir: repo(t, files), RepoURL: repoURL, Helm: h}
			got, err := l.Locate(context.Background(), checkout(labels))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || got.FilePath != tt.wantFile || got.Format != domain.HelmValues || got.Strategy != "flux" || got.Revision != "main" {
				t.Fatalf("got %+v", got)
			}
			if got.YAMLPaths["api"] != "api.resources" {
				t.Errorf("YAMLPaths = %v", got.YAMLPaths)
			}
			if len(h.releases) == 0 || h.releases[0] != tt.wantRelease {
				t.Errorf("rendered releases = %v, want %q", h.releases, tt.wantRelease)
			}
		})
	}
}

func mergeSpec(base, extra map[string]any) map[string]any {
	for k, v := range extra {
		base[k] = v
	}
	return base
}

func TestHelmReleaseInAnotherRepoIsNotOurs(t *testing.T) {
	gr := gitRepo("flux-system", "flux-system", "https://github.com/other/charts", map[string]any{"branch": "main"})
	hr := helmRelease("shop", "shop", chartSpec("./charts/shop", "GitRepository", nil))
	l := &Locator{Client: client(gr, hr), RepoDir: repo(t, files), RepoURL: repoURL, Helm: &fakeHelm{}}
	got, err := l.Locate(context.Background(), checkout(map[string]string{HelmNameLabel: "shop", HelmNamespaceLabel: "shop"}))
	if err != nil || got != nil {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestNoFluxInstalled(t *testing.T) {
	l := &Locator{Client: client(), RepoDir: t.TempDir(), RepoURL: repoURL}
	for name, labels := range map[string]map[string]string{
		"kustomize label": {KustomizeNameLabel: "shop"},
		"helm label":      {HelmNameLabel: "shop"},
		"no labels":       nil,
	} {
		got, err := l.Locate(context.Background(), checkout(labels))
		if err != nil || got != nil {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
	}
}

func TestCRDsNotInstalledIsNotAnError(t *testing.T) {
	c := client()
	c.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "kustomizations"}, "")
	})
	l := &Locator{Client: c, RepoDir: t.TempDir(), RepoURL: repoURL}
	got, err := l.Locate(context.Background(), checkout(map[string]string{KustomizeNameLabel: "shop"}))
	if err != nil || got != nil {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestOlderAPIVersionFallback(t *testing.T) {
	c := client(
		object("kustomize.toolkit.fluxcd.io/v1beta2", "Kustomization", "flux-system", "shop",
			map[string]any{"path": "./apps/shop", "sourceRef": gitSource("flux-system")}, nil),
		object("source.toolkit.fluxcd.io/v1beta2", "GitRepository", "flux-system", "flux-system",
			map[string]any{"url": repoURL, "ref": map[string]any{"branch": "main"}}, nil),
	)
	// The current API version is not served by this (older) Flux.
	c.PrependReactor("list", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetResource().Version == "v1" {
			return true, nil, apierrors.NewNotFound(a.GetResource().GroupResource(), "")
		}
		return false, nil, nil
	})
	l := &Locator{Client: c, RepoDir: repo(t, files), RepoURL: repoURL}
	got, err := l.Locate(context.Background(), checkout(map[string]string{KustomizeNameLabel: "shop"}))
	if err != nil || got == nil || got.FilePath != "apps/shop/deploy.yaml" {
		t.Errorf("got %+v, %v", got, err)
	}
}

// A Kustomization path that is a symlinked directory leading out of the repo is refused.
func TestLocateKustomizationSymlinkOut(t *testing.T) {
	dir := repo(t, map[string]string{"README.md": "x"})
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	ks := kustomization("flux-system", "apps", "./linked", gitSource("flux-system"), nil)
	ours := gitRepo("flux-system", "flux-system", repoURL, map[string]any{"branch": "main"})
	w := domain.Workload{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "checkout"},
		Labels: map[string]string{KustomizeNameLabel: "apps", KustomizeNamespaceLabel: "flux-system"}}
	l := &Locator{Client: client(ks, ours), RepoDir: dir, RepoURL: repoURL}
	if _, err := l.Locate(context.Background(), w); err == nil || !strings.Contains(err.Error(), "outside the repo") {
		t.Fatalf("err = %v, want a refusal", err)
	}
}

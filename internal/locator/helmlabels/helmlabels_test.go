package helmlabels

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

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

const (
	chartYAML  = "apiVersion: v2\nname: shop\nversion: 0.1.0\n"
	apiValues  = "api:\n  resources:\n    requests:\n      cpu: 1\n"
	flatValues = "resources:\n  requests:\n    cpu: 1\n"
)

func checkout(labels, annotations map[string]string, containers ...string) domain.Workload {
	w := domain.Workload{
		Ref:         domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "checkout"},
		Labels:      labels,
		Annotations: annotations,
	}
	if len(containers) == 0 {
		containers = []string{"api"}
	}
	for _, c := range containers {
		w.Containers = append(w.Containers, domain.Container{Name: c})
	}
	return w
}

func release(name string) map[string]string {
	return map[string]string{ReleaseNameKey: name}
}

// fakeHelm reports the sentinel only for "api.resources" and records the release rendered.
type fakeHelm struct{ releases []string }

func (f *fakeHelm) Render(_ context.Context, rel, _ string, _ []string, extra []byte) ([]byte, error) {
	f.releases = append(f.releases, rel)
	cpu := "1"
	if strings.HasPrefix(string(extra), "api:\n  resources:") {
		cpu = "777m"
	}
	return []byte("kind: Deployment\nmetadata:\n  name: checkout\nspec:\n  template:\n    spec:\n      containers:\n      - name: api\n        resources:\n          requests:\n            cpu: " + cpu + "\n"), nil
}

func TestLocate(t *testing.T) {
	helmManaged := map[string]string{"app.kubernetes.io/instance": "shop", "app.kubernetes.io/managed-by": "Helm"}
	tests := []struct {
		name       string
		files      map[string]string
		labels     map[string]string
		annots     map[string]string
		containers []string
		wantFile   string
		wantPaths  map[string]string
		wantNil    bool
		wantErr    string
	}{
		{
			name:      "chart named after the release (annotation), probe-render",
			files:     map[string]string{"charts/shop/Chart.yaml": chartYAML, "charts/shop/values.yaml": apiValues},
			annots:    release("shop"),
			wantFile:  "charts/shop/values.yaml",
			wantPaths: map[string]string{"api": "api.resources"},
		},
		{
			name:      "release name read from a label too",
			files:     map[string]string{"charts/shop/Chart.yaml": chartYAML, "charts/shop/values.yaml": apiValues},
			labels:    release("shop"),
			wantFile:  "charts/shop/values.yaml",
			wantPaths: map[string]string{"api": "api.resources"},
		},
		{
			name:      "chart dir named after the release even if Chart.yaml name differs",
			files:     map[string]string{"charts/shop/Chart.yaml": "apiVersion: v2\nname: webapp\nversion: 1\n", "charts/shop/values.yaml": apiValues},
			annots:    release("shop"),
			wantFile:  "charts/shop/values.yaml",
			wantPaths: map[string]string{"api": "api.resources"},
		},
		{
			name:      "app.kubernetes.io/instance is used when the workload is Helm-managed",
			files:     map[string]string{"charts/shop/Chart.yaml": chartYAML, "charts/shop/values.yaml": apiValues},
			labels:    helmManaged,
			wantFile:  "charts/shop/values.yaml",
			wantPaths: map[string]string{"api": "api.resources"},
		},
		{
			name:    "app.kubernetes.io/instance alone does not prove Helm",
			files:   map[string]string{"charts/shop/Chart.yaml": chartYAML, "charts/shop/values.yaml": apiValues},
			labels:  map[string]string{"app.kubernetes.io/instance": "shop"},
			wantNil: true,
		},
		{
			name:    "no helm labels",
			files:   map[string]string{"charts/shop/Chart.yaml": chartYAML, "charts/shop/values.yaml": apiValues},
			wantNil: true,
		},
		{
			name:    "helm release not found in the repo",
			files:   map[string]string{"charts/other/Chart.yaml": "name: other\n", "charts/other/values.yaml": apiValues},
			annots:  release("shop"),
			wantNil: true,
		},
		{
			name: "several env values files are ambiguous",
			files: map[string]string{
				"charts/shop/Chart.yaml": chartYAML, "charts/shop/values.yaml": apiValues,
				"charts/shop/values-prod.yaml": apiValues, "charts/shop/values-staging.yaml": apiValues,
			},
			annots:  release("shop"),
			wantErr: "cannot tell which",
		},
		{
			name: "release namespace picks the env values file",
			files: map[string]string{
				"charts/shop/Chart.yaml": chartYAML, "charts/shop/values.yaml": apiValues,
				"charts/shop/values-prod.yaml": apiValues, "charts/shop/values-staging.yaml": apiValues,
			},
			annots:    map[string]string{ReleaseNameKey: "shop", ReleaseNamespaceKey: "prod"},
			wantFile:  "charts/shop/values-prod.yaml",
			wantPaths: map[string]string{"api": "api.resources"},
		},
		{
			name: "vendored subchart named like the release is ignored",
			files: map[string]string{
				"charts/shop/Chart.yaml": chartYAML, "charts/shop/values.yaml": apiValues,
				"charts/shop/charts/shop/Chart.yaml": chartYAML, "charts/shop/charts/shop/values.yaml": apiValues,
			},
			annots:    release("shop"),
			wantFile:  "charts/shop/values.yaml",
			wantPaths: map[string]string{"api": "api.resources"},
		},
		{
			name:      "values file in a directory named after the release (no chart in repo)",
			files:     map[string]string{"releases/shop/values.yaml": apiValues, "releases/other/values.yaml": apiValues},
			annots:    release("shop"),
			wantFile:  "releases/shop/values.yaml",
			wantPaths: map[string]string{"api": "api.resources"},
		},
		{
			name:      "values file named after the release",
			files:     map[string]string{"values/values-shop.yaml": apiValues, "values/values-other.yaml": apiValues},
			annots:    release("shop"),
			wantFile:  "values/values-shop.yaml",
			wantPaths: map[string]string{"api": "api.resources"},
		},
		{
			name:    "two values files named after the release are ambiguous",
			files:   map[string]string{"a/shop/values.yaml": apiValues, "b/values-shop.yaml": apiValues},
			annots:  release("shop"),
			wantErr: "cannot tell which",
		},
		{
			name:      "values file that mentions the release",
			files:     map[string]string{"envs/x/values.yaml": "fullnameOverride: shop\n" + apiValues, "envs/y/values.yaml": "fullnameOverride: other\n" + apiValues},
			annots:    release("shop"),
			wantFile:  "envs/x/values.yaml",
			wantPaths: map[string]string{"api": "api.resources"},
		},
		{
			name:      "generic resources key is fine for a single container",
			files:     map[string]string{"releases/shop/values.yaml": flatValues},
			annots:    release("shop"),
			wantFile:  "releases/shop/values.yaml",
			wantPaths: map[string]string{"api": "resources"},
		},
		{
			name:       "generic resources key is not enough for two containers",
			files:      map[string]string{"releases/shop/values.yaml": flatValues},
			annots:     release("shop"),
			containers: []string{"api", "sidecar"},
			wantErr:    "unsupported",
		},
		{
			name:    "values file sets no resources key",
			files:   map[string]string{"releases/shop/values.yaml": "replicaCount: 2\n"},
			annots:  release("shop"),
			wantErr: "no resources key",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fh := &fakeHelm{}
			l := &Locator{RepoDir: repo(t, tt.files), RepoURL: "https://github.com/acme/gitops.git", Revision: "main"}
			// Chart-backed cases probe-render; values-only cases (no Chart.yaml) fall back to static keys.
			l.Helm = fh
			got, err := l.Locate(context.Background(), checkout(tt.labels, tt.annots, tt.containers...))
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
			if got == nil || got.FilePath != tt.wantFile || got.Format != domain.HelmValues || got.Strategy != "helm-labels" ||
				got.RepoURL != "https://github.com/acme/gitops.git" || got.Revision != "main" || !reflect.DeepEqual(got.YAMLPaths, tt.wantPaths) {
				t.Fatalf("got %+v, want file %s paths %v", got, tt.wantFile, tt.wantPaths)
			}
			for _, r := range fh.releases {
				if r != "shop" {
					t.Errorf("rendered release %q, want shop", r)
				}
			}
			// A probed location carries its chart, so validation can render before and after.
			wantNS := "shop" // the release-namespace annotation wins over the workload's namespace
			if ns := tt.annots["meta.helm.sh/release-namespace"]; ns != "" {
				wantNS = ns
			}
			if len(fh.releases) > 0 && (got.Chart == nil || got.Chart.Dir != path.Dir(tt.wantFile) || got.Chart.Release != "shop" || got.Chart.Namespace != wantNS) {
				t.Errorf("probed location must carry the chart, got %+v", got.Chart)
			}
		})
	}
}

func TestLocateWithoutRenderer(t *testing.T) {
	files := map[string]string{"charts/shop/Chart.yaml": chartYAML, "charts/shop/values.yaml": apiValues}
	l := &Locator{RepoDir: repo(t, files)}
	got, err := l.Locate(context.Background(), checkout(nil, release("shop")))
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.FilePath != "charts/shop/values.yaml" || got.YAMLPaths["api"] != "api.resources" {
		t.Errorf("got %+v", got)
	}
}

func TestReleaseOf(t *testing.T) {
	tests := []struct {
		name         string
		labels       map[string]string
		annots       map[string]string
		wantName, ns string
	}{
		{"annotation", nil, map[string]string{ReleaseNameKey: "a", ReleaseNamespaceKey: "n"}, "a", "n"},
		{"label", map[string]string{ReleaseNameKey: "b"}, nil, "b", ""},
		{"label wins over annotation", map[string]string{ReleaseNameKey: "b"}, map[string]string{ReleaseNameKey: "a"}, "b", ""},
		{"instance with managed-by Helm", map[string]string{InstanceLabel: "c", "app.kubernetes.io/managed-by": "Helm"}, nil, "c", ""},
		{"instance with helm.sh/chart", map[string]string{InstanceLabel: "d", "helm.sh/chart": "shop-0.1.0"}, nil, "d", ""},
		{"instance alone", map[string]string{InstanceLabel: "e"}, nil, "", ""},
		{"nothing", nil, nil, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, ns := releaseOf(domain.Workload{Labels: tt.labels, Annotations: tt.annots})
			if name != tt.wantName || ns != tt.ns {
				t.Errorf("releaseOf = %q, %q; want %q, %q", name, ns, tt.wantName, tt.ns)
			}
		})
	}
}

func TestElemMatches(t *testing.T) {
	tests := []struct {
		elem, release string
		want          bool
	}{
		{"shop", "shop", true},
		{"values-shop.yaml", "shop", true},
		{"shop-values.yaml", "shop", true},
		{"values_shop.yaml", "shop", true},
		{"shopping", "shop", false},
		{"workshop", "shop", false},
		{"values-shop-prod.yaml", "shop-prod", true},
		{"values.yaml", "shop", false},
	}
	for _, tt := range tests {
		if got := elemMatches(tt.elem, tt.release); got != tt.want {
			t.Errorf("elemMatches(%q, %q) = %v", tt.elem, tt.release, got)
		}
	}
}

// Charts and values files reachable only through symlinks are not indexed.
func TestIndexRepoSkipsSymlinks(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(root, "chart"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"Chart.yaml": "apiVersion: v2\nname: x\nversion: 1.0.0\n", "values-prod.yaml": "a: 1\n"} {
		outside := filepath.Join(base, name)
		if err := os.WriteFile(outside, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "chart", name)); err != nil {
			t.Fatal(err)
		}
	}
	idx, err := indexRepo(root)
	if err != nil || len(idx.charts) != 0 || len(idx.values) != 0 {
		t.Fatalf("index = %+v, %v; want nothing indexed", idx, err)
	}
}

// The chart index is read once per locator, not once per workload.
func TestIndexReadOnce(t *testing.T) {
	dir := t.TempDir()
	l := &Locator{RepoDir: dir}
	w := domain.Workload{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "api"},
		Labels: map[string]string{"app.kubernetes.io/instance": "api", "app.kubernetes.io/managed-by": "Helm"}}
	_, _ = l.Locate(context.Background(), w)
	first := l.idx
	_, _ = l.Locate(context.Background(), w)
	if first == nil || l.idx != first {
		t.Errorf("index rebuilt: %p then %p", first, l.idx)
	}
}

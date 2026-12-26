package validate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
)

// fakeHelm renders a "chart" whose Deployment(s) take resources from api.resources in the last
// values file that sets it (Helm's precedence), else from the chart's values.yaml.
type fakeHelm struct {
	random  bool // add a value that changes on every render (like randAlphaNum in a Secret)
	twoApps bool // a second Deployment uses the same key
	n       atomic.Int64
}

func (f *fakeHelm) render(_ context.Context, release, _, chartDir string, valueFiles []string) ([]byte, error) {
	res := "{}"
	for _, file := range append([]string{"values.yaml"}, valueFiles...) {
		b, err := os.ReadFile(filepath.Join(chartDir, file))
		if err != nil {
			return nil, err
		}
		var v map[string]any
		if err := yaml.Unmarshal(b, &v); err != nil {
			return nil, err
		}
		if api, ok := v["api"].(map[string]any); ok {
			if r, ok := api["resources"].(map[string]any); ok && len(r) > 0 {
				out, _ := yaml.Marshal(r)
				res = strings.ReplaceAll(strings.TrimSpace(string(out)), "\n", "\n          ")
			}
		}
	}
	doc := func(name string) string {
		return fmt.Sprintf("kind: Deployment\nmetadata:\n  name: %s\n  namespace: shop\nspec:\n  template:\n    spec:\n      containers:\n      - name: api\n        resources:\n          %s\n", name, res)
	}
	out := doc("checkout")
	if f.twoApps {
		out += "---\n" + doc("checkout-worker")
	}
	if f.random {
		out += fmt.Sprintf("---\nkind: Secret\nmetadata:\n  name: %s-pw\ndata:\n  pw: r%d\n", release, f.n.Add(1))
	}
	return []byte(out), nil
}

// chartRepo writes a chart whose values.yaml defaults api.resources to the cluster's current values.
func chartRepo(t *testing.T, defaults, prod string) (string, domain.SourceLocation) {
	t.Helper()
	repo := t.TempDir()
	for name, content := range map[string]string{
		"charts/shop/values.yaml":      defaults,
		"charts/shop/values-prod.yaml": prod,
	} {
		p := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return repo, domain.SourceLocation{
		FilePath: "charts/shop/values-prod.yaml", Format: domain.HelmValues,
		YAMLPaths: map[string]string{"api": "api.resources"},
		Chart:     &domain.ChartRef{Dir: "charts/shop", Release: "shop", ValueFiles: []string{"charts/shop/values-prod.yaml"}},
	}
}

const (
	clusterDefaults = "api:\n  resources:\n    requests:\n      cpu: 1000m\n      memory: 1Gi\n"
	prodNoKey       = "replicas: 3\n"
	prodWithKey     = "replicas: 3\napi:\n  resources:\n    requests:\n      cpu: 500m\n      memory: 512Mi\n"
)

// snapshots runs Snapshot before and after writing the patched values file.
func snapshots(t *testing.T, v Validator, repo string, loc domain.SourceLocation, patched string) (b, a []byte, err error) {
	t.Helper()
	ctx := context.Background()
	if b, err = v.Snapshot(ctx, repo, loc); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(repo, loc.FilePath), []byte(patched), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err = v.Snapshot(ctx, repo, loc)
	return b, a, err
}

func TestCheckHelmRender(t *testing.T) {
	tests := []struct {
		name               string
		helm               *fakeHelm
		defaults, prod     string
		noChart            bool
		patched, wantError string // wantError "" = must pass
	}{
		{name: "insert, stable render: passes", helm: &fakeHelm{}, defaults: clusterDefaults, prod: prodNoKey, patched: prodWithKey},
		{name: "insert, chart default is not what runs: drift", helm: &fakeHelm{}, defaults: "api:\n  resources:\n    requests:\n      cpu: 2\n", prod: prodNoKey, patched: prodWithKey, wantError: "drift"},
		{name: "insert, render not deterministic: refused", helm: &fakeHelm{random: true}, defaults: clusterDefaults, prod: prodNoKey, patched: prodWithKey, wantError: "not deterministic"},
		{name: "insert, no chart to render: refused", helm: &fakeHelm{}, defaults: clusterDefaults, prod: prodNoKey, patched: prodWithKey, noChart: true, wantError: "render"},
		{name: "insert, key also drives another workload: refused", helm: &fakeHelm{twoApps: true}, defaults: clusterDefaults, prod: prodNoKey, patched: prodWithKey, wantError: "other than the target"},
		{name: "insert also changed another value: refused", helm: &fakeHelm{}, defaults: clusterDefaults, prod: prodNoKey, patched: strings.Replace(prodWithKey, "replicas: 3", "replicas: 4", 1), wantError: "other than the target"},
		{name: "existing key, stable render: passes", helm: &fakeHelm{}, defaults: clusterDefaults, prod: "replicas: 3\napi:\n  resources:\n    requests:\n      cpu: 1000m\n      memory: 1Gi\n", patched: prodWithKey},
		{name: "existing key, unstable render: values check still applies", helm: &fakeHelm{random: true}, defaults: clusterDefaults, prod: "replicas: 3\napi:\n  resources:\n    requests:\n      cpu: 1000m\n      memory: 1Gi\n", patched: prodWithKey},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, loc := chartRepo(t, tt.defaults, tt.prod)
			if tt.noChart {
				loc.Chart = nil
			}
			v := Validator{HelmRender: tt.helm.render}
			b, a, err := snapshots(t, v, repo, loc, tt.patched)
			if err == nil {
				err = v.Check(b, a, loc, rec)
			}
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("want pass, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("err = %v, want %q", err, tt.wantError)
			}
		})
	}
}

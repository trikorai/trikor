package validate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/helm"
)

// remoteChartDir is a "pulled" remote chart whose default for api.resources is what runs.
func remoteChartDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "values.yaml"), []byte(clusterDefaults), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

const twoApps = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: other
spec:
  source:
    chart: shop
    helm:
      valuesObject:
        api:
          resources:
            requests:
              cpu: 1000m
              memory: 1Gi
---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: shop
spec:
  source:
    chart: shop
    targetRevision: 1.2.3
`

func writeRepoFile(t *testing.T, repo, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// patchAndCheck snapshots, applies the real patcher, optionally tampers, snapshots, and checks.
func patchAndCheck(t *testing.T, v Validator, repo string, loc domain.SourceLocation, tamper func(string) string) error {
	t.Helper()
	ctx := context.Background()
	before, err := v.Snapshot(ctx, repo, loc)
	if err != nil {
		t.Fatal(err)
	}
	var p interface {
		Apply(string, domain.SourceLocation, domain.Recommendation) ([]string, error)
	} = helm.Patcher{}
	if loc.Format == domain.HelmValuesInline {
		p = helm.InlinePatcher{}
	}
	if _, err := p.Apply(repo, loc, rec); err != nil {
		t.Fatal(err)
	}
	if tamper != nil {
		b, _ := os.ReadFile(filepath.Join(repo, loc.FilePath))
		writeRepoFile(t, repo, loc.FilePath, tamper(string(b)))
	}
	after, err := v.Snapshot(ctx, repo, loc)
	if err != nil {
		t.Fatal(err)
	}
	return v.Check(before, after, loc, rec)
}

func TestCheckRemoteInline(t *testing.T) {
	chartDir := remoteChartDir(t)
	pull := func(context.Context, string, string, string) (string, error) { return chartDir, nil }
	inlineLoc := func(format domain.SourceFormat, doc int, valuesPath, key string) domain.SourceLocation {
		return domain.SourceLocation{FilePath: "apps/shop.yaml", Format: format, YAMLPaths: map[string]string{"api": key},
			Chart: &domain.ChartRef{RepoURL: "https://charts.example.com", Name: "shop", Version: "1.2.3", Release: "shop",
				Inline: &domain.InlineValues{Document: doc, Path: valuesPath}}}
	}
	objLoc := inlineLoc(domain.HelmValues, 1, "spec.source.helm.valuesObject", "spec.source.helm.valuesObject.api.resources")
	strApp := "kind: Application\nmetadata:\n  name: shop\nspec:\n  source:\n    chart: shop\n    helm:\n      values: |\n        replicas: 3\n"
	strLoc := inlineLoc(domain.HelmValuesInline, 0, "spec.source.helm.values", "api.resources")
	tests := []struct {
		name, file string
		loc        domain.SourceLocation
		helm       *fakeHelm
		noPull     bool
		tamper     func(string) string
		wantErr    string
	}{
		{name: "valuesObject insert in the second Application: passes", file: twoApps, loc: objLoc, helm: &fakeHelm{}},
		{name: "the other Application changed too: refused", file: twoApps, loc: objLoc, helm: &fakeHelm{},
			tamper: func(s string) string { return strings.Replace(s, "name: other", "name: renamed", 1) }, wantErr: "outside the inline values"},
		{name: "values string insert: passes", file: strApp, loc: strLoc, helm: &fakeHelm{}},
		{name: "values string: another value changed: refused", file: strApp, loc: strLoc, helm: &fakeHelm{},
			tamper: func(s string) string { return strings.Replace(s, "replicas: 3", "replicas: 9", 1) }, wantErr: "other than the target"},
		{name: "no render (chart not pullable): an insert is refused", file: strApp, loc: strLoc, helm: &fakeHelm{}, noPull: true, wantErr: "render"},
		{name: "non-deterministic chart: an insert is refused", file: strApp, loc: strLoc, helm: &fakeHelm{random: true}, wantErr: "not deterministic"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := t.TempDir()
			writeRepoFile(t, repo, "apps/shop.yaml", tt.file)
			v := Validator{HelmRender: tt.helm.render, ChartPull: pull}
			if tt.noPull {
				v.ChartPull = nil
			}
			err := patchAndCheck(t, v, repo, tt.loc, tt.tamper)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("want pass, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// Multi-source: the values file is in the repo, the chart is pulled; the render combines both.
func TestCheckRemoteMultiSource(t *testing.T) {
	chartDir := remoteChartDir(t)
	repo := t.TempDir()
	writeRepoFile(t, repo, "envs/prod/shop.yaml", "replicas: 3\n")
	loc := domain.SourceLocation{FilePath: "envs/prod/shop.yaml", Format: domain.HelmValues, YAMLPaths: map[string]string{"api": "api.resources"},
		Chart: &domain.ChartRef{RepoURL: "https://charts.example.com", Name: "shop", Version: "1.2.3", Release: "shop", ValueFiles: []string{"envs/prod/shop.yaml"}}}
	v := Validator{HelmRender: (&fakeHelm{}).render, ChartPull: func(context.Context, string, string, string) (string, error) { return chartDir, nil }}
	if err := patchAndCheck(t, v, repo, loc, nil); err != nil {
		t.Fatalf("want pass, got %v", err)
	}
}

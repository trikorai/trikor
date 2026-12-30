package search

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
)

func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func deploy(name, ns string) string {
	s := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + name + "\n"
	if ns != "" {
		s += "  namespace: " + ns + "\n"
	}
	return s + "spec:\n  template:\n    spec:\n      containers:\n      - name: api\n"
}

func workload(ns, name string) domain.Workload {
	return domain.Workload{
		Ref:        domain.WorkloadRef{Namespace: ns, Kind: domain.Deployment, Name: name},
		Containers: []domain.Container{{Name: "api"}},
	}
}

func TestLocate(t *testing.T) {
	tests := []struct {
		name     string
		files    map[string]string
		scope    string
		w        domain.Workload
		wantFile string
		wantErr  string
	}{
		{
			name:     "single match in multi-doc file",
			files:    map[string]string{"apps/shop.yaml": "kind: Service\nmetadata:\n  name: checkout\n---\n" + deploy("checkout", "")},
			w:        workload("shop", "checkout"),
			wantFile: "apps/shop.yaml",
		},
		{
			name:  "namespace breaks a tie",
			files: map[string]string{"dev/c.yaml": deploy("checkout", "dev"), "prod/c.yaml": deploy("checkout", "prod")},
			w:     workload("prod", "checkout"), wantFile: "prod/c.yaml",
		},
		{
			// The refusal says how to resolve it: let ArgoCD/Flux say which file is deployed.
			name:    "ambiguous without namespaces",
			files:   map[string]string{"a/c.yaml": deploy("checkout", ""), "b/c.yml": deploy("checkout", "")},
			w:       workload("prod", "checkout"),
			wantErr: "found in 2 files [a/c.yaml b/c.yml]; cannot tell which one owns it (with --repo-url, or --repo as a URL, ArgoCD/Flux can say which file is deployed)",
		},
		{
			name:  "not found",
			files: map[string]string{"a.yaml": deploy("other", "")},
			w:     workload("shop", "checkout"),
		},
		{
			name: "helm templates and hidden dirs are skipped",
			files: map[string]string{
				"chart/templates/d.yaml": deploy("checkout", ""),
				".git/x.yaml":            deploy("checkout", ""),
				"broken.yaml":            "checkout: [unclosed",
			},
			w: workload("shop", "checkout"),
		},
		{
			name:  "scope limits the search",
			files: map[string]string{"apps/c.yaml": deploy("checkout", ""), "other/c.yaml": deploy("checkout", "")},
			scope: "apps", w: workload("shop", "checkout"), wantFile: "apps/c.yaml",
		},
		{
			name: "shared kustomize base is refused",
			files: map[string]string{
				"base/deploy.yaml":                 deploy("checkout", ""),
				"base/kustomization.yaml":          "resources:\n- deploy.yaml\n",
				"overlays/prod/kustomization.yaml": "resources:\n- ../../base\n",
			},
			w:       workload("shop", "checkout"),
			wantErr: "kustomize base used by overlays/prod",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := repo(t, tt.files)
			loc, err := Locator{RepoDir: root, Scope: tt.scope}.Locate(context.Background(), tt.w)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if !errors.Is(err, yamledit.ErrUnsupported) || strings.Contains(err.Error(), "yaml shape") {
					t.Errorf("an ambiguous match is unsupported (counted as such) without the misleading yaml-shape text: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantFile == "" {
				if loc != nil {
					t.Fatalf("want not found, got %+v", loc)
				}
				return
			}
			if loc == nil || loc.FilePath != tt.wantFile || loc.Format != domain.Manifest || loc.Strategy != "search" {
				t.Fatalf("loc = %+v", loc)
			}
			if loc.YAMLPaths["api"] != "spec.template.spec.containers[name=api].resources" {
				t.Errorf("yaml path = %q", loc.YAMLPaths["api"])
			}
		})
	}
}

func TestSharedBaseIsUnsupported(t *testing.T) {
	root := repo(t, map[string]string{
		"base/d.yaml":             deploy("checkout", ""),
		"prod/kustomization.yaml": "resources:\n- ../base/d.yaml\n",
	})
	_, err := Locator{RepoDir: root}.Locate(context.Background(), workload("shop", "checkout"))
	if !errors.Is(err, yamledit.ErrUnsupported) {
		t.Errorf("err = %v, want ErrUnsupported", err)
	}
}

// The deprecated `bases:` field and `components:` also pull a directory into an overlay.
func TestSharedBaseViaBasesAndComponents(t *testing.T) {
	for _, field := range []string{"bases", "components"} {
		t.Run(field, func(t *testing.T) {
			root := repo(t, map[string]string{
				"base/d.yaml":             deploy("checkout", ""),
				"prod/kustomization.yaml": field + ":\n- ../base\n",
			})
			_, err := Locator{RepoDir: root}.Locate(context.Background(), workload("shop", "checkout"))
			if !errors.Is(err, yamledit.ErrUnsupported) {
				t.Errorf("err = %v, want ErrUnsupported", err)
			}
		})
	}
}

// Ambiguity is a deliberate refusal, so callers classify it like every other unsupported shape.
func TestAmbiguousIsUnsupported(t *testing.T) {
	root := repo(t, map[string]string{"a/d.yaml": deploy("checkout", ""), "b/d.yaml": deploy("checkout", "")})
	_, err := Locator{RepoDir: root}.Locate(context.Background(), workload("shop", "checkout"))
	if !errors.Is(err, yamledit.ErrUnsupported) || !strings.Contains(err.Error(), "cannot tell") {
		t.Errorf("err = %v, want ErrUnsupported ambiguity", err)
	}
}

// ArgoCD/Flux scope the search to the app's path; an overlay elsewhere in the repo that pulls
// in that path still makes it a shared base.
func TestSharedBaseOutsideScope(t *testing.T) {
	root := repo(t, map[string]string{
		"apps/base/d.yaml":             deploy("checkout", ""),
		"apps/prod/kustomization.yaml": "resources:\n- ../base\n",
	})
	_, err := Locator{RepoDir: root, Scope: "apps/base"}.Locate(context.Background(), workload("shop", "checkout"))
	if !errors.Is(err, yamledit.ErrUnsupported) || !strings.Contains(err.Error(), "apps/prod") {
		t.Errorf("err = %v, want shared-base refusal naming apps/prod", err)
	}
}

func TestManifestPredicates(t *testing.T) {
	for name, want := range map[string]bool{"a.yaml": true, "a.yml": true, "kustomization.yaml": false, "Kustomization": false, "README.md": false} {
		if got := IsManifest(name); got != want {
			t.Errorf("IsManifest(%q) = %v", name, got)
		}
	}
	for rel, want := range map[string]bool{"a.yaml": true, "apps/a.yaml": true, ".github/x.yaml": false, "chart/templates/d.yaml": false, "x/charts/y/v.yaml": false, "./a.yaml": true} {
		if got := InManifestDir(rel); got != want {
			t.Errorf("InManifestDir(%q) = %v", rel, got)
		}
	}
	dir := t.TempDir()
	for _, p := range []string{"a.yaml", "kustomization.yaml", ".hidden/b.yaml", "templates/c.yaml", "sub/d.yml", "e.txt"} {
		full := filepath.Join(dir, p)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		_ = os.WriteFile(full, []byte("x: 1\n"), 0o644)
	}
	var got []string
	if err := Walk(dir, func(p string) error {
		rel, _ := filepath.Rel(dir, p)
		got = append(got, filepath.ToSlash(rel))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "a.yaml,sub/d.yml" {
		t.Errorf("Walk = %v", got)
	}
}

// A manifest that is a symlink (to anywhere) is never a candidate: the search only proposes files
// that are really in the repository.
func TestLocateSkipsSymlinks(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(root, "apps"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "checkout.yaml")
	if err := os.WriteFile(outside, []byte(deploy("checkout", "")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "apps", "checkout.yaml")); err != nil {
		t.Fatal(err)
	}
	loc, err := Locator{RepoDir: root}.Locate(context.Background(), workload("shop", "checkout"))
	if err != nil || loc != nil {
		t.Fatalf("Locate = %+v, %v; want nil (a symlink is not a candidate)", loc, err)
	}
}

// The kustomization index skips symlinked files (they may point outside the repo).
func TestFindKustomizationsSkipsSymlinks(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	for _, d := range []string{"a", "b"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "a", "kustomization.yaml"), []byte("resources: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "kustomization.yaml")
	if err := os.WriteFile(outside, []byte("resources: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "b", "kustomization.yaml")); err != nil {
		t.Fatal(err)
	}
	got, err := findKustomizations(root)
	if err != nil || len(got) != 1 || got[0] != filepath.Join(root, "a", "kustomization.yaml") {
		t.Fatalf("findKustomizations = %v, %v; want only a/kustomization.yaml", got, err)
	}
}

// A shared Index walks and parses the repo once per scope, however many workloads are located
// (a clone does not change while trikor plans), and finds the same files as a fresh walk.
func TestIndexIsBuiltOnce(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dep := func(name, ns string) string {
		return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + name + "\n  namespace: " + ns + "\nspec: {}\n"
	}
	write("apps/a.yaml", dep("api", "shop"))
	write("apps/b.yaml", dep("web", "shop"))
	idx := NewIndex(dir)
	shared := Locator{RepoDir: dir, Index: idx}
	ref := func(name string) domain.Workload {
		return domain.Workload{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: name}}
	}
	for _, name := range []string{"api", "web"} {
		got, err := shared.Locate(context.Background(), ref(name))
		fresh, ferr := Locator{RepoDir: dir}.Locate(context.Background(), ref(name))
		if err != nil || ferr != nil || got == nil || fresh == nil || got.FilePath != fresh.FilePath {
			t.Fatalf("%s: indexed %+v %v, fresh %+v %v", name, got, err, fresh, ferr)
		}
	}
	// A file added after the index was built is not seen through it: proof the walk ran once.
	write("apps/c.yaml", dep("late", "shop"))
	if got, err := shared.Locate(context.Background(), ref("late")); err != nil || got != nil {
		t.Errorf("index rebuilt: %+v %v", got, err)
	}
	if got, _ := (Locator{RepoDir: dir}).Locate(context.Background(), ref("late")); got == nil {
		t.Error("without an index, every Locate walks the repo")
	}
}

// BenchmarkLocate: 200 workloads in a 400-file repo, located one by one as a PR run does.
func BenchmarkLocate(b *testing.B) {
	dir := b.TempDir()
	for i := range 400 {
		p := filepath.Join(dir, fmt.Sprintf("apps/team%d/app%d.yaml", i%20, i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		body := fmt.Sprintf("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app%d\n  namespace: shop\nspec:\n  template:\n    spec:\n      containers:\n      - name: app\n        image: x\n", i)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	locateAll := func(l Locator) {
		for i := range 200 {
			w := domain.Workload{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: fmt.Sprintf("app%d", i)}}
			if loc, err := l.Locate(context.Background(), w); err != nil || loc == nil {
				b.Fatalf("app%d: %v %v", i, loc, err)
			}
		}
	}
	b.Run("walk-per-workload", func(b *testing.B) {
		for b.Loop() {
			locateAll(Locator{RepoDir: dir})
		}
	})
	b.Run("shared-index", func(b *testing.B) {
		for b.Loop() {
			locateAll(Locator{RepoDir: dir, Index: NewIndex(dir)})
		}
	})
}

// A kind written as a YAML escape is still found; "a/" and "a" share one scan.
func TestIndexEscapesAndScopeKeys(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "apps"), 0o755); err != nil {
		t.Fatal(err)
	}
	esc := "apiVersion: apps/v1\nkind: \"\\u0044eployment\"\nmetadata:\n  name: api\n  namespace: shop\nspec: {}\n"
	if err := os.WriteFile(filepath.Join(dir, "apps", "a.yaml"), []byte(esc), 0o644); err != nil {
		t.Fatal(err)
	}
	idx := NewIndex(dir)
	w := domain.Workload{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "api"}}
	for _, scope := range []string{"apps", "apps/", "./apps"} {
		got, err := Locator{RepoDir: dir, Scope: scope, Index: idx}.Locate(context.Background(), w)
		if err != nil || got == nil || got.FilePath != "apps/a.yaml" {
			t.Fatalf("scope %q: %+v %v", scope, got, err)
		}
	}
	if n := len(idx.scopes); n != 1 {
		t.Errorf("%d scans for one directory written three ways, want 1", n)
	}
}

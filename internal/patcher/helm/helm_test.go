package helm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitsize/gitsize/internal/domain"
	"github.com/gitsize/gitsize/internal/testutil"
)

var apiRec = domain.Recommendation{
	Workload: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "shop-api"},
	Containers: []domain.ContainerRec{{
		Container: "api",
		Current:   domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 2 << 30, MemLimitBytes: 2 << 30},
		Proposed:  domain.Resources{CPURequestMilli: 350, MemRequestBytes: 768 << 20, MemLimitBytes: 768 << 20},
	}},
}

func TestEditGolden(t *testing.T) {
	in := testutil.ReadGolden(t, "helm/values.in.yaml")
	out, err := Edit(in, map[string]string{"api": "api.resources"}, apiRec)
	if err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "helm/values.out.yaml", out)
}

// A Flux HelmRelease file: the values live under spec.values of the second document.
func TestEditHelmReleaseInlineGolden(t *testing.T) {
	in := testutil.ReadGolden(t, "helm/helmrelease-inline.in.yaml")
	rec := domain.Recommendation{
		Workload: domain.WorkloadRef{Namespace: "default", Kind: domain.Deployment, Name: "echo"},
		Containers: []domain.ContainerRec{{
			Container: "app",
			Current:   domain.Resources{CPURequestMilli: 10, MemRequestBytes: 64 << 20, MemLimitBytes: 128 << 20},
			Proposed:  domain.Resources{CPURequestMilli: 5, MemRequestBytes: 40 << 20, MemLimitBytes: 80 << 20},
		}},
	}
	out, err := Edit(in, map[string]string{"app": "spec.values.controllers.echo.containers.app.resources"}, rec)
	if err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "helm/helmrelease-inline.out.yaml", out)
}

func TestEditPicksDocument(t *testing.T) {
	const res = "  resources:\n    requests:\n      cpu: 1\n      memory: 2Gi\n    limits:\n      memory: 2Gi\n"
	tests := []struct {
		name, src, want string // want: "" = error expected; else the doc (0-based) that must change
		wantErr         string
	}{
		{name: "first document wins (plain values file)", src: "api:\n" + res + "---\napi:\n" + res, want: "0"},
		{name: "only a later document has the path", src: "kind: OCIRepository\n---\napi:\n" + res, want: "1"},
		{name: "several later documents: ambiguous", src: "kind: X\n---\napi:\n" + res + "---\napi:\n" + res, wantErr: "documents"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := Edit([]byte(tt.src), map[string]string{"api": "api.resources"}, apiRec)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			docs := strings.Split(string(out), "---\n")
			for i, d := range docs {
				changed := strings.Contains(d, "cpu: 350m")
				if changed != (tt.want == string(rune('0'+i))) {
					t.Errorf("doc %d changed = %v:\n%s", i, changed, out)
				}
			}
		})
	}
}

func TestEditErrors(t *testing.T) {
	in := testutil.ReadGolden(t, "helm/values.in.yaml")
	tests := []struct {
		name  string
		src   []byte
		paths map[string]string
		want  string
	}{
		{"no path for container", in, map[string]string{}, "no values path"},
		{"path missing in file", in, map[string]string{"api": "backend.resources"}, "not present"},
		{"empty resources mapping", in, map[string]string{"api": "worker.resources"}, "unsupported"},
		{"empty file", []byte(""), map[string]string{"api": "api.resources"}, "empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Edit(tt.src, tt.paths, apiRec)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestApply(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "values-prod.yaml"), testutil.ReadGolden(t, "helm/values.in.yaml"), 0o644); err != nil {
		t.Fatal(err)
	}
	loc := domain.SourceLocation{FilePath: "values-prod.yaml", Format: domain.HelmValues, YAMLPaths: map[string]string{"api": "api.resources"}}
	files, err := Patcher{}.Apply(dir, loc, apiRec)
	if err != nil || len(files) != 1 {
		t.Fatalf("Apply = %v, %v", files, err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "values-prod.yaml"))
	testutil.Golden(t, "helm/values.out.yaml", got)
	if !(Patcher{}).Supports(domain.HelmValues) {
		t.Error("Supports")
	}
}

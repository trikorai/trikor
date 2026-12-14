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

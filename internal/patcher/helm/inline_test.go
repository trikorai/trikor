package helm

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/testutil"
)

var shopRec = domain.Recommendation{
	Workload: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "shop-api"},
	Containers: []domain.ContainerRec{{
		Container: "api",
		Current:   domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 2 << 30},
		Proposed:  domain.Resources{CPURequestMilli: 350, MemRequestBytes: 768 << 20},
	}},
}

// applyGolden runs a patcher on test/golden/<name>.in.yaml and compares with <name>.out.yaml.
func applyGolden(t *testing.T, p interface {
	Apply(string, domain.SourceLocation, domain.Recommendation) ([]string, error)
}, name string, loc domain.SourceLocation, rec domain.Recommendation) {
	t.Helper()
	dir := t.TempDir()
	loc.FilePath = "app.yaml"
	if err := os.WriteFile(filepath.Join(dir, "app.yaml"), testutil.ReadGolden(t, name+".in.yaml"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Apply(dir, loc, rec); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(filepath.Join(dir, "app.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, name+".out.yaml", out)
}

func inlineLoc(format domain.SourceFormat, doc int, valuesPath, keyPath string) domain.SourceLocation {
	return domain.SourceLocation{Format: format, YAMLPaths: map[string]string{"api": keyPath},
		Chart: &domain.ChartRef{RepoURL: "https://charts.example.com", Name: "shop", Version: "1.2.3", Release: "shop",
			Inline: &domain.InlineValues{Document: doc, Path: valuesPath}}}
}

// valuesObject: the edit is pinned to the Application's document, even when another
// Application in the same file has the same path.
func TestApplyValuesObjectGolden(t *testing.T) {
	for _, name := range []string{"valuesobject-edit-second-doc", "valuesobject-insert"} {
		t.Run(name, func(t *testing.T) {
			applyGolden(t, Patcher{}, "argocd/"+name,
				inlineLoc(domain.HelmValues, 1, "spec.source.helm.valuesObject", "spec.source.helm.valuesObject.api.resources"), shopRec)
		})
	}
}

// helm.values: | — the values are edited inside the block string.
func TestApplyValuesBlockGolden(t *testing.T) {
	for _, name := range []string{"values-block-edit", "values-block-insert"} {
		t.Run(name, func(t *testing.T) {
			applyGolden(t, InlinePatcher{}, "argocd/"+name, inlineLoc(domain.HelmValuesInline, 0, "spec.source.helm.values", "api.resources"), shopRec)
		})
	}
}

func TestInlinePatcherRefusals(t *testing.T) {
	app := func(values string) string {
		return "kind: Application\nmetadata:\n  name: shop\nspec:\n  source:\n    helm:\n" + values
	}
	tests := []struct{ name, src, want string }{
		{"folded block", app("      values: >\n        api:\n          image: x\n"), "literal block"},
		{"plain string", app("      values: \"api: {}\"\n"), "literal block"},
		{"indentation indicator", app("      values: |2\n          api:\n            image: x\n"), "indentation indicator"},
		{"whitespace-only line", app("      values: |\n        a: 1\n          \n        b: 2\n"), "whitespace-only"},
		{"not a string", app("      values:\n        api: {}\n"), "literal block"},
		{"no values at the path", app("      releaseName: x\n"), "no values"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := EditInline([]byte(tt.src), *inlineLoc(domain.HelmValuesInline, 0, "spec.source.helm.values", "api.resources").Chart.Inline,
				map[string]string{"api": "api.resources"}, shopRec)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
			if !errors.Is(err, yamledit.ErrUnsupported) {
				t.Errorf("refusals must be ErrUnsupported: %v", err)
			}
		})
	}
	if (InlinePatcher{}).Supports(domain.HelmValues) || !(InlinePatcher{}).Supports(domain.HelmValuesInline) {
		t.Error("InlinePatcher handles HelmValuesInline only")
	}
}

package validate

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/helm"
)

// helmTemplate is a minimal real renderer (the product wires helmprobe.ExecRenderer).
func helmTemplate(ctx context.Context, release, namespace, chartDir string, files []string) ([]byte, error) {
	args := []string{"template", release, chartDir, "--skip-tests"}
	if namespace != "" {
		args = append(args, "--namespace", namespace)
	}
	for _, f := range files {
		args = append(args, "-f", filepath.Join(chartDir, f))
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "helm", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return out, nil
}

// End to end with the real helm: a chart whose default is `resources: {}`, a prod values file
// without the key. trikor inserts the key into values-prod.yaml and validates by rendering.
func TestInsertValidatedWithRealHelm(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	repo := t.TempDir()
	files := map[string]string{
		"charts/shop/Chart.yaml":       "apiVersion: v2\nname: shop\nversion: 0.1.0\n",
		"charts/shop/values.yaml":      "api:\n  image: shop/api:1\n  resources: {}\n",
		"charts/shop/values-prod.yaml": "# prod\nreplicas: 3\n",
		"charts/shop/templates/deploy.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout
  namespace: shop
spec:
  replicas: {{ .Values.replicas | default 1 }}
  template:
    spec:
      containers:
      - name: api
        image: {{ .Values.api.image }}
        {{- with .Values.api.resources }}
        resources:
          {{- toYaml . | nindent 10 }}
        {{- end }}
`,
	}
	for name, c := range files {
		p := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	loc := domain.SourceLocation{
		FilePath: "charts/shop/values-prod.yaml", Format: domain.HelmValues,
		YAMLPaths: map[string]string{"api": "api.resources"},
		Chart:     &domain.ChartRef{Dir: "charts/shop", Release: "shop", ValueFiles: []string{"charts/shop/values-prod.yaml"}},
	}
	// The cluster runs with no requests (chart default {}); trikor proposes some (item 4's shape).
	r := domain.Recommendation{Workload: rec.Workload, Containers: []domain.ContainerRec{{
		Container: "api", Proposed: domain.Resources{CPURequestMilli: 250, MemRequestBytes: 256 << 20},
	}}}
	v := Validator{HelmRender: helmTemplate}
	ctx := context.Background()
	before, err := v.Snapshot(ctx, repo, loc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo, loc.FilePath)
	src, _ := os.ReadFile(path)
	out, err := helm.Edit(src, loc.YAMLPaths, r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
	after, err := v.Snapshot(ctx, repo, loc)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Check(before, after, loc, r); err != nil {
		t.Fatalf("real render must validate the inserted key: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "  resources:\n    requests:\n      cpu: 250m") {
		t.Errorf("unexpected patch:\n%s", out)
	}
	// A tampered patch (another value changed) is caught.
	if err := os.WriteFile(path, bytes.Replace(out, []byte("replicas: 3"), []byte("replicas: 4"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	tampered, err := v.Snapshot(ctx, repo, loc)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Check(before, tampered, loc, r); err == nil {
		t.Error("a change besides the resources must fail validation")
	}
}

// Most charts put objects in {{ .Release.Namespace }}. With ChartRef.Namespace the render puts the
// workload where it runs and validation passes; without it Helm renders into "default", the
// target is not found, and the PR is refused.
func TestReleaseNamespaceWithRealHelm(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	repo := t.TempDir()
	for name, c := range map[string]string{
		"charts/shop/Chart.yaml":       "apiVersion: v2\nname: shop\nversion: 0.1.0\n",
		"charts/shop/values.yaml":      "api:\n  resources:\n    requests:\n      cpu: 1000m\n      memory: 1Gi\n",
		"charts/shop/values-prod.yaml": "replicas: 3\n",
		"charts/shop/templates/deploy.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout
  namespace: {{ .Release.Namespace }}
spec:
  template:
    spec:
      containers:
      - name: api
        resources:
          {{- toYaml .Values.api.resources | nindent 10 }}
`,
	} {
		writeRepoFile(t, repo, name, c)
	}
	for _, tt := range []struct {
		namespace string
		wantErr   string
	}{{"shop", ""}, {"", "not present in rendered output"}} {
		t.Run("namespace="+tt.namespace, func(t *testing.T) {
			writeRepoFile(t, repo, "charts/shop/values-prod.yaml", "replicas: 3\n")
			loc := domain.SourceLocation{FilePath: "charts/shop/values-prod.yaml", Format: domain.HelmValues,
				YAMLPaths: map[string]string{"api": "api.resources"},
				Chart: &domain.ChartRef{Dir: "charts/shop", Release: "shop", Namespace: tt.namespace,
					ValueFiles: []string{"charts/shop/values-prod.yaml"}}}
			err := patchAndCheck(t, Validator{HelmRender: helmTemplate}, repo, loc, nil)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("want pass, got %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

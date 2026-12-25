package validate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

var rec = domain.Recommendation{
	Workload: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "checkout"},
	Containers: []domain.ContainerRec{{
		Container: "api",
		Current:   domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 1 << 30},
		Proposed:  domain.Resources{CPURequestMilli: 500, MemRequestBytes: 512 << 20},
	}},
}

const before = `kind: Service
metadata: {name: checkout}
---
kind: Deployment
metadata:
  name: checkout
spec:
  replicas: 3
  template:
    spec:
      containers:
      - name: api
        image: a:1
        resources:
          requests: {cpu: "1", memory: 1Gi}
`

func TestCheckObjects(t *testing.T) {
	good := strings.Replace(before, `{cpu: "1", memory: 1Gi}`, `{cpu: 500m, memory: 512Mi}`, 1)
	tests := []struct {
		name    string
		after   string
		wantErr string
	}{
		{"only resources changed", good, ""},
		{"equivalent quantity spelling", strings.Replace(good, "512Mi", "536870912", 1), ""},
		{"wrong value", strings.Replace(good, "500m", "600m", 1), "want"},
		{"other field changed", strings.Replace(good, "replicas: 3", "replicas: 4", 1), "other than the target"},
		{"image changed", strings.Replace(good, "a:1", "a:2", 1), "other than the target"},
		{"document removed", good[strings.Index(good, "---")+4:], "document count"},
		{"workload missing", strings.Replace(good, "name: checkout\nspec", "name: other\nspec", 1), "not present"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validator{}.Check([]byte(before), []byte(tt.after), domain.SourceLocation{Format: domain.Manifest}, rec)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestCheckValues(t *testing.T) {
	loc := domain.SourceLocation{Format: domain.HelmValues, YAMLPaths: map[string]string{"api": "api.resources"}}
	b := "replicas: 2\napi:\n  image: x\n  resources:\n    requests:\n      cpu: 1\n      memory: 1Gi\n"
	good := strings.NewReplacer("cpu: 1\n", "cpu: 500m\n", "1Gi", "512Mi").Replace(b)
	if err := (Validator{}).Check([]byte(b), []byte(good), loc, rec); err != nil {
		t.Errorf("good: %v", err)
	}
	bad := strings.Replace(good, "replicas: 2", "replicas: 5", 1)
	if err := (Validator{}).Check([]byte(b), []byte(bad), loc, rec); err == nil {
		t.Error("want error for unrelated change")
	}
}

func TestSnapshot(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "d.yaml"), []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	v := Validator{KustomizeBuild: func(_ context.Context, d string) ([]byte, error) { return []byte("built " + filepath.Base(d)), nil }}
	got, err := v.Snapshot(context.Background(), dir, domain.SourceLocation{FilePath: "d.yaml", Format: domain.Manifest})
	if err != nil || string(got) != before {
		t.Errorf("manifest snapshot = %q, %v", got, err)
	}
	got, err = v.Snapshot(context.Background(), dir, domain.SourceLocation{FilePath: "prod", Format: domain.Kustomize})
	if err != nil || string(got) != "built prod" {
		t.Errorf("kustomize snapshot = %q, %v", got, err)
	}
	if _, err := v.Snapshot(context.Background(), dir, domain.SourceLocation{Format: "weird"}); err == nil {
		t.Error("want error for unknown format")
	}
}

func TestKubectlKustomize(t *testing.T) {
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl not installed")
	}
	dir := t.TempDir()
	files := map[string]string{
		"kustomization.yaml": "resources:\n- d.yaml\n",
		"d.yaml":             "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: x\n",
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := KubectlKustomize(context.Background(), dir)
	if err != nil || !strings.Contains(string(out), "name: x") {
		t.Errorf("out = %s, err = %v", out, err)
	}
}

// Keys in the target resources block other than cpu/memory (GPUs, ephemeral storage, claims)
// must come through the patch unchanged.
func TestCheckOtherResourceKeys(t *testing.T) {
	withGPU := strings.Replace(before, `requests: {cpu: "1", memory: 1Gi}`,
		"requests: {cpu: \"1\", memory: 1Gi, ephemeral-storage: 1Gi}\n          limits: {nvidia.com/gpu: 1}", 1)
	good := strings.Replace(withGPU, `{cpu: "1", memory: 1Gi,`, `{cpu: 500m, memory: 512Mi,`, 1)
	tests := []struct {
		name, after, wantErr string
	}{
		{"other keys untouched", good, ""},
		{"gpu limit dropped", strings.Replace(good, "\n          limits: {nvidia.com/gpu: 1}", "", 1), "other than the target"},
		{"ephemeral storage changed", strings.Replace(good, "ephemeral-storage: 1Gi", "ephemeral-storage: 2Gi", 1), "other than the target"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validator{}.Check([]byte(withGPU), []byte(tt.after), domain.SourceLocation{Format: domain.Manifest}, rec)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}

	loc := domain.SourceLocation{Format: domain.HelmValues, YAMLPaths: map[string]string{"api": "api.resources"}}
	b := "api:\n  resources:\n    requests: {cpu: 1, memory: 1Gi}\n    limits: {nvidia.com/gpu: 1}\n"
	bad := "api:\n  resources:\n    requests: {cpu: 500m, memory: 512Mi}\n"
	if err := (Validator{}).Check([]byte(b), []byte(bad), loc, rec); err == nil || !strings.Contains(err.Error(), "other than the target") {
		t.Errorf("values: err = %v, want unrelated-change error", err)
	}
}

// A Flux HelmRelease file: the values path lives in a later document (same rule as the patcher).
func TestCheckValuesLaterDocument(t *testing.T) {
	loc := domain.SourceLocation{Format: domain.HelmValues, YAMLPaths: map[string]string{"api": "spec.values.api.resources"}}
	const repo = "kind: OCIRepository\nmetadata: {name: shop}\n---\n"
	b := repo + "kind: HelmRelease\nspec:\n  values:\n    api:\n      resources:\n        requests: {cpu: 1, memory: 1Gi}\n"
	good := strings.Replace(b, "{cpu: 1, memory: 1Gi}", "{cpu: 500m, memory: 512Mi}", 1)
	tests := []struct{ name, before, after, wantErr string }{
		{"patched in the HelmRelease document", b, good, ""},
		{"unpatched is caught", b, b, "resources are"},
		{"drift is caught", strings.Replace(b, "cpu: 1,", "cpu: 2,", 1), good, "drift"},
		{"other document changed", b, strings.Replace(good, "name: shop", "name: other", 1), "other than the target"},
		{"document count changed", b, good + "---\nkind: X\n", "document count"},
		{"path in several later documents", repo + "x: 1\n---\n" + b[len(repo):] + "---\n" + b[len(repo):], repo + "x: 1\n---\n" + good[len(repo):] + "---\n" + b[len(repo):], "several documents"},
		{"path in no document", b, good, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := loc
			if tt.name == "path in no document" {
				l.YAMLPaths = map[string]string{"api": "spec.values.web.resources"}
				tt.wantErr = "not present"
			}
			err := Validator{}.Check([]byte(tt.before), []byte(tt.after), l, rec)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestCheckValuesEmpty(t *testing.T) {
	loc := domain.SourceLocation{Format: domain.HelmValues, YAMLPaths: map[string]string{"api": "api.resources"}}
	tests := []struct{ name, before, after, wantErr string }{
		{"empty before", "", "a: 1\n", "before values: file is empty"},
		{"empty after", "a: 1\n", "", "after values: file is empty"},
		{"bad yaml", "a: [\n", "a: 1\n", "before values"},
		{"no path for container", "a: 1\n", "a: 1\n", "no values path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := loc
			if tt.name == "no path for container" {
				l.YAMLPaths = nil
			}
			err := Validator{}.Check([]byte(tt.before), []byte(tt.after), l, rec)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// The file must declare what the cluster runs (rec.Current) for every target key it sets;
// otherwise the PR's "was" values and the step cap are based on the wrong number.
func TestCheckDrift(t *testing.T) {
	good := strings.Replace(before, `{cpu: "1", memory: 1Gi}`, `{cpu: 500m, memory: 512Mi}`, 1)
	tests := []struct {
		name, before, wantErr string
	}{
		{"file matches cluster", before, ""},
		{"file cpu differs from cluster", strings.Replace(before, `cpu: "1"`, `cpu: "2"`, 1), "drift"},
		{"key absent in file is not drift", strings.Replace(before, `{cpu: "1", memory: 1Gi}`, `{cpu: "1"}`, 1), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validator{}.Check([]byte(tt.before), []byte(good), domain.SourceLocation{Format: domain.Manifest}, rec)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
	loc := domain.SourceLocation{Format: domain.HelmValues, YAMLPaths: map[string]string{"api": "api.resources"}}
	b := "api:\n  resources:\n    requests: {cpu: 3, memory: 1Gi}\n"
	a := "api:\n  resources:\n    requests: {cpu: 500m, memory: 512Mi}\n"
	if err := (Validator{}).Check([]byte(b), []byte(a), loc, rec); err == nil || !strings.Contains(err.Error(), "drift") {
		t.Errorf("values: err = %v, want drift", err)
	}
}

// A hostile or garbage quantity in a repo file must fail fast, not hang (found by fuzzing:
// resource.ParseQuantity spins on huge decimal exponents).
func TestCheckHugeExponentFailsFast(t *testing.T) {
	loc := domain.SourceLocation{Format: domain.HelmValues, YAMLPaths: map[string]string{"api": "api.resources"}}
	b := "api:\n  resources:\n    requests: {cpu: 10E0001000000007000, memory: 1Gi}\n"
	a := "api:\n  resources:\n    requests: {cpu: 500m, memory: 512Mi}\n"
	done := make(chan error, 1)
	go func() { done <- (Validator{}).Check([]byte(b), []byte(a), loc, rec) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "exponent out of range") {
			t.Fatalf("err = %v, want exponent out of range", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Check hangs on a huge exponent")
	}
}

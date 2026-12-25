package helmprobe

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

// chart writes a tiny chart whose Deployment reads .Values.backend.api.resources.
func chart(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"Chart.yaml":        "apiVersion: v2\nname: shop\nversion: 0.1.0\n",
		"values.yaml":       "backend:\n  api:\n    resources:\n      requests:\n        cpu: 1\n",
		"values-prod.yaml":  "backend:\n  api:\n    resources:\n      requests:\n        cpu: 2\n",
		"values-empty.yaml": "replicas: 3\n",
		"templates/deploy.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}-api
spec:
  template:
    spec:
      containers:
      - name: api
        resources:
          {{- toYaml .Values.backend.api.resources | nindent 10 }}
`,
	}
	for name, c := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCandidates(t *testing.T) {
	got := Candidates(chart(t), "api")
	want := []string{"api.resources", "resources", "backend.api.resources"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSentinelValues(t *testing.T) {
	want := "backend:\n  api:\n    resources:\n      requests:\n        cpu: 777m\n"
	if got := string(sentinelValues("backend.api.resources")); got != want {
		t.Errorf("got\n%s", got)
	}
}

// fakeRenderer simulates the chart: only backend.api.resources reaches the container.
type fakeRenderer struct{ calls int }

func (f *fakeRenderer) Render(_ context.Context, release, _ string, _ []string, extra []byte) ([]byte, error) {
	f.calls++
	cpu := "1"
	if strings.HasPrefix(string(extra), "backend:\n  api:\n    resources:") {
		cpu = Sentinel
	}
	return []byte("kind: Deployment\nmetadata:\n  name: " + release + "-api\nspec:\n  template:\n    spec:\n      containers:\n      - name: api\n        resources:\n          requests:\n            cpu: " + cpu + "\n"), nil
}

func TestFind(t *testing.T) {
	dir := chart(t)
	w := domain.WorkloadRef{Kind: domain.Deployment, Name: "shop-api"}
	tests := []struct {
		name       string
		valueFiles []string
		want       Result
	}{
		{"most specific values file wins", []string{"values-prod.yaml"}, Result{"values-prod.yaml", "backend.api.resources"}},
		{"falls back to chart values.yaml", []string{"values-empty.yaml"}, Result{"values.yaml", "backend.api.resources"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &fakeRenderer{}
			got, err := Find(context.Background(), r, "shop", dir, tt.valueFiles, w, "api")
			if err != nil || got != tt.want {
				t.Errorf("Find = %+v, %v; want %+v", got, err, tt.want)
			}
			if r.calls != 3 {
				t.Errorf("renders = %d, want 3 (two conventions fail first)", r.calls)
			}
		})
	}
}

func TestFindNoKey(t *testing.T) {
	_, err := Find(context.Background(), &fakeRenderer{}, "shop", chart(t), nil, domain.WorkloadRef{Kind: domain.Deployment, Name: "x"}, "worker")
	if err == nil || !strings.Contains(err.Error(), "no values key") {
		t.Errorf("err = %v", err)
	}
}

// TestFindWithRealHelm runs the real `helm template` when helm is installed.
func TestFindWithRealHelm(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	got, err := Find(context.Background(), ExecRenderer{}, "shop", chart(t), []string{"values-prod.yaml"},
		domain.WorkloadRef{Kind: domain.Deployment, Name: "shop-api"}, "api")
	if err != nil || got != (Result{"values-prod.yaml", "backend.api.resources"}) {
		t.Errorf("Find = %+v, %v", got, err)
	}
}

// When no rendered name matches exactly, a kind+container match is only trusted if it is the
// only one: otherwise a sentinel in a sibling workload (same container name) would be taken.
func TestHasSentinelFallbackMustBeUnique(t *testing.T) {
	dep := func(name, cpu string) string {
		return "kind: Deployment\nmetadata:\n  name: " + name + "\nspec:\n  template:\n    spec:\n      containers:\n      - name: app\n        resources:\n          requests:\n            cpu: " + cpu + "\n"
	}
	w := domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "prod-worker"}
	tests := []struct {
		name     string
		rendered string
		want     bool
	}{
		{"exact name", dep("prod-worker", Sentinel), true},
		{"single renamed workload", dep("rel-worker", Sentinel), true},
		{"sentinel in a sibling", dep("rel-api", Sentinel) + "---\n" + dep("rel-worker", "100m"), false},
		{"exact name without sentinel", dep("prod-worker", "100m") + "---\n" + dep("rel-api", Sentinel), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasSentinel([]byte(tt.rendered), w, "app"); got != tt.want {
				t.Errorf("hasSentinel = %v, want %v", got, tt.want)
			}
		})
	}
}

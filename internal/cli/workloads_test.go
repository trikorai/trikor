package cli

import (
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

func TestSelectWorkloads(t *testing.T) {
	ws := []domain.Workload{
		{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "api"}},
		{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.StatefulSet, Name: "db"}},
		{Ref: domain.WorkloadRef{Namespace: "pay", Kind: domain.Deployment, Name: "api"}},
	}
	tests := []struct {
		name    string
		specs   []string
		want    []string // "ns/Kind/name"
		wantErr string
	}{
		{"no filter: everything", nil, nil, ""},
		{"unique name", []string{"db"}, []string{"shop/StatefulSet/db"}, ""},
		{"Kind/name, kind case-insensitive", []string{"statefulset/db"}, []string{"shop/StatefulSet/db"}, ""},
		{"namespace/Kind/name", []string{"pay/Deployment/api"}, []string{"pay/Deployment/api"}, ""},
		{"several values", []string{"db", "pay/Deployment/api"}, []string{"shop/StatefulSet/db", "pay/Deployment/api"}, ""},
		{"ambiguous name is refused", []string{"api"}, nil, "matches 2 workloads"},
		{"no match is refused, not ignored", []string{"checkout"}, nil, "matches no workload"},
		{"wrong kind is no match", []string{"StatefulSet/api"}, nil, "matches no workload"},
		{"malformed", []string{"a/b/c/d"}, nil, "name, Kind/name or namespace/Kind/name"},
		{"empty value", []string{""}, nil, "name, Kind/name or namespace/Kind/name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selectWorkloads(ws, tt.specs)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == nil {
				if got != nil {
					t.Fatalf("no filter must select everything (nil), got %v", got)
				}
				return
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for _, w := range tt.want {
				p := strings.SplitN(w, "/", 3)
				if !got[domain.WorkloadRef{Namespace: p[0], Kind: domain.WorkloadKind(p[1]), Name: p[2]}] {
					t.Errorf("missing %s in %v", w, got)
				}
			}
		})
	}
}

// pr --workload patches only that workload, even when its file holds others.
func TestPRWorkloadFilter(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	origin := gitOrigin(t)
	var opened []openCall
	base := []string{"pr", "--context", "kind-gitsize", "--prometheus", "http://p", "--repo", origin, "--confidence", "low", "--min-saving", "0"}
	out, err := runWith(t, prDeps(&opened), append(base, "--workload", "frontend")...)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Contains(out, "cpu: 500m") || strings.Contains(out, "checkout") {
		t.Errorf("--workload frontend must not touch checkout:\n%s", out)
	}
	out, err = runWith(t, prDeps(&opened), append(base, "--workload", "shop/Deployment/checkout")...)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "+              cpu: 500m   # keep this comment") {
		t.Errorf("--workload checkout must patch checkout:\n%s", out)
	}
	if _, err := runWith(t, prDeps(&opened), append(base, "--workload", "chekout")...); err == nil || !strings.Contains(err.Error(), "matches no workload") {
		t.Errorf("a typo must fail, not run on nothing: %v", err)
	}
	if len(opened) != 0 {
		t.Error("dry run must not open PRs")
	}
}

// recommend --workload previews exactly what pr --workload would patch.
func TestRecommendWorkloadFilter(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	out, err := run(t, "recommend", "--context", "kind-gitsize", "--prometheus", "http://p", "--confidence", "low", "--min-saving", "0", "--workload", "checkout")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "checkout") || strings.Contains(out, "frontend") {
		t.Errorf("recommend --workload checkout:\n%s", out)
	}
}

// frontend's container has a CPU request only (no memory request): with propose, a memory
// request is suggested; the pod lookup runs only then.
func TestMissingRequestsFlag(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	base := []string{"recommend", "--context", "kind-gitsize", "--prometheus", "http://p", "--confidence", "low", "--min-saving", "0", "--workload", "frontend", "-o", "json-v1", "--show-skipped"}
	podRequestCalls = 0
	out, err := run(t, base...)
	if err != nil {
		t.Fatal(err)
	}
	if podRequestCalls != 0 {
		t.Errorf("default (leave) must not list pods, got %d calls", podRequestCalls)
	}
	if strings.Contains(out, "proposing") {
		t.Errorf("leave must not propose:\n%s", out)
	}
	out, err = run(t, append(base, "--missing-requests", "propose")...)
	if err != nil {
		t.Fatal(err)
	}
	if podRequestCalls != 1 {
		t.Errorf("propose must look up the pods' admitted requests once, got %d", podRequestCalls)
	}
	if !strings.Contains(out, "memory: no request set — proposing 32Mi") {
		t.Errorf("propose must suggest a memory request:\n%s", out)
	}
	// The flag overrides the config, including profiles.
	cfg := t.TempDir() + "/trikor.yaml"
	writeFile(t, cfg, "policy:\n  missingRequests: propose\n")
	if out, err = run(t, append(base, "--config", cfg, "--missing-requests", "leave")...); err != nil || strings.Contains(out, "proposing") {
		t.Errorf("--missing-requests leave must win over the config: %v\n%s", err, out)
	}
	if _, err := run(t, append(base, "--missing-requests", "yes")...); err == nil || !strings.Contains(err.Error(), "--missing-requests must be leave|propose") {
		t.Errorf("err = %v", err)
	}
}

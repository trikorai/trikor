package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/trikorai/trikor/internal/cli"
	"github.com/trikorai/trikor/internal/collector/kube"
	"github.com/trikorai/trikor/internal/explain"
	"github.com/trikorai/trikor/internal/locator"
	"github.com/trikorai/trikor/internal/locator/argocd"
)

func TestClusterRates(t *testing.T) {
	cpu, mem, unknown, err := clusterRates([]kube.Node{
		{InstanceType: "e2-standard-4", CPUMilli: 4000, MemBytes: 16 << 30},
		{InstanceType: "kind-node", CPUMilli: 4000, MemBytes: 16 << 30},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cpu <= 0 || mem <= 0 {
		t.Errorf("rates must be positive: %v %v", cpu, mem)
	}
	if !reflect.DeepEqual(unknown, []string{"kind-node"}) {
		t.Errorf("unknown = %q", unknown)
	}
}

func TestClusterRatesAWSAndSpot(t *testing.T) {
	node := kube.Node{InstanceType: "m5.large", CPUMilli: 2000, MemBytes: 8 << 30}
	onDemandCPU, onDemandMem, unknown, err := clusterRates([]kube.Node{node})
	if err != nil || len(unknown) != 0 {
		t.Fatalf("m5.large must be priced from the AWS table: %v %q", err, unknown)
	}
	node.Spot = true
	spotCPU, spotMem, _, err := clusterRates([]kube.Node{node})
	if err != nil {
		t.Fatal(err)
	}
	if spotCPU >= onDemandCPU || spotMem >= onDemandMem {
		t.Errorf("spot (%v, %v) must be cheaper than on-demand (%v, %v)", spotCPU, spotMem, onDemandCPU, onDemandMem)
	}
}

// labKubeconfig writes a kubeconfig whose only context is kind-gitsize, pointing at an address
// nothing listens on, and points $KUBECONFIG at it so the user's real ~/.kube/config (which may
// hold production contexts) is never read. Building a client does not contact the server.
func labKubeconfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	cfg := `apiVersion: v1
kind: Config
clusters:
- name: lab
  cluster: {server: "https://127.0.0.1:1"}
users:
- name: lab
  user: {token: fake}
contexts:
- name: kind-gitsize
  context: {cluster: lab, user: lab}
`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)
	return path
}

func TestNewInventory(t *testing.T) {
	kc := labKubeconfig(t)
	tests := []struct {
		name, kubeconfig, context string
		allowed                   []string
		wantErr                   string
	}{
		{"lab context", kc, "kind-gitsize", nil, ""},
		{"lab context via $KUBECONFIG", "", "kind-gitsize", nil, ""},
		{"not in the default allowlist", kc, "EKS-PROD", nil, "not allowed"},
		{"empty context", kc, "", nil, "required"},
		{"allowed but absent from kubeconfig", kc, "other", []string{"other"}, "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv, err := newInventory(tt.kubeconfig, tt.context, tt.allowed)
			if tt.wantErr == "" {
				if err != nil || inv == nil {
					t.Fatalf("inv = %v, err = %v", inv, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestNewLocator(t *testing.T) {
	kc := labKubeconfig(t)
	tests := []struct {
		name, repoURL, context string
		wantLen                int
		wantErr                bool
	}{
		{"no repo URL: labels + search only", "", "", 2, false},
		{"repo URL adds ArgoCD and Flux", "https://github.com/acme/gitops", "kind-gitsize", 4, false},
		{"repo URL with a refused context", "https://github.com/acme/gitops", "EKS-PROD", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := newLocator(context.Background(), t.TempDir(), tt.repoURL, kc, tt.context, nil, false)
			if tt.wantErr {
				if err == nil {
					t.Fatal("want error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if chain, ok := l.(locator.Chain); !ok || len(chain) != tt.wantLen {
				t.Errorf("locator = %#v, want a chain of %d", l, tt.wantLen)
			}
		})
	}
}

func TestNewOpener(t *testing.T) {
	tests := []struct {
		name, provider, remote string
		wantErr                bool
	}{
		{"github default", "", "git@github.com:acme/gitops.git", false},
		{"github", "github", "https://github.com/acme/gitops", false},
		{"gitlab", "gitlab", "https://gitlab.com/acme/platform/gitops.git", false},
		{"github provider, gitlab URL", "github", "https://gitlab.com/acme/gitops", true},
		{"gitlab provider, bad URL", "gitlab", "not a url", true},
		{"unknown provider", "bitbucket", "https://bitbucket.org/acme/gitops", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			open, err := newOpener(tt.provider, tt.remote, "tok")
			if tt.wantErr != (err != nil) || (err == nil && open == nil) {
				t.Fatalf("open = %v, err = %v, wantErr %v", open != nil, err, tt.wantErr)
			}
			if open == nil {
				return
			}
			// A cancelled context fails inside net/http before any connection is made,
			// so this covers the opener's error path without contacting GitHub/GitLab.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if url, err := open(ctx, "trikor/x", "main", "t", "b", "m", nil); err == nil || url != "" {
				t.Errorf("url = %q, err = %v, want a context error", url, err)
			}
		})
	}
}

func TestNewExplain(t *testing.T) {
	t.Setenv(explain.APIKeyEnv, "")
	if _, err := newExplain("", true); err == nil {
		t.Error("want error without an API key")
	}
	t.Setenv(explain.APIKeyEnv, "test-key") // a fake key; nothing is called
	ex, err := newExplain("", true)
	if err != nil {
		t.Fatal(err)
	}
	if w, ok := ex.(*explain.Writer); !ok || !w.Enabled || !w.Redact {
		t.Errorf("explainer = %#v", ex)
	}
}

func TestCloneRepoAndMetrics(t *testing.T) {
	src := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	repo, err := cloneRepo(context.Background(), src, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Cleanup() })
	if repo.Dir() == "" {
		t.Error("empty clone dir")
	}
	if newMetrics(cli.MetricsConfig{URL: "http://127.0.0.1:1", QueryConcurrency: 4}) == nil {
		t.Error("nil metrics source")
	}
}

// newMetrics wires the selector into every query and the tenant and credentials into every
// request.
func TestNewMetricsWiring(t *testing.T) {
	var mu sync.Mutex
	var queries, orgs, auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		queries, orgs, auths = append(queries, r.Form.Get("query")), append(orgs, r.Header.Get("X-Scope-OrgID")), append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[0,"3"]}]}}`))
	}))
	defer srv.Close()
	src := newMetrics(cli.MetricsConfig{URL: srv.URL, QueryConcurrency: 2, Selector: `cluster="prod-1"`, Tenant: "team-a", BearerToken: "t0k"})
	pf, ok := src.(cli.MetricsPreflight)
	if !ok {
		t.Fatal("the Prometheus source must check for missing metrics")
	}
	if missing, err := pf.MissingMetrics(context.Background()); err != nil || len(missing) != 0 {
		t.Fatalf("missing %v, %v", missing, err)
	}
	if len(queries) == 0 {
		t.Fatal("no queries")
	}
	for i, q := range queries {
		if !strings.Contains(q, `{cluster="prod-1"}`) || orgs[i] != "team-a" || auths[i] != "Bearer t0k" {
			t.Errorf("query %q, org %q, auth %q", q, orgs[i], auths[i])
		}
	}
}

// helm.pullRemoteCharts off (the default): the ArgoCD locator has no puller at all, and the
// validator's pull refuses. On: both share one cache.
func TestNewLocatorPullCharts(t *testing.T) {
	kc := labKubeconfig(t)
	t.Cleanup(charts.cleanup)
	argo := func(pull bool) *argocd.Locator {
		t.Helper()
		l, err := newLocator(context.Background(), t.TempDir(), "https://github.com/acme/gitops", kc, "kind-gitsize", nil, pull)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range l.(locator.Chain) {
			if a, ok := x.(*argocd.Locator); ok {
				return a
			}
		}
		t.Fatal("no ArgoCD locator in the chain")
		return nil
	}
	if _, err := charts.pull(context.Background(), "https://charts.example.com", "x", "1.0.0"); err == nil || !strings.Contains(err.Error(), "pullRemoteCharts") {
		t.Fatalf("validator pull before anything enabled it: err = %v", err)
	}
	if a := argo(false); a.Pull != nil {
		t.Errorf("pulling off: Pull = %#v, want nil", a.Pull)
	}
	if a := argo(true); a.Pull == nil {
		t.Error("pulling on: no puller")
	}
}

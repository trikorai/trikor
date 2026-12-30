package kube

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
)

// tempKubeconfig has two contexts so the allowlist (not the file) is what refuses "prod".
// $KUBECONFIG is pointed at it so the user's real kubeconfig is never read.
func tempKubeconfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	cfg := `apiVersion: v1
kind: Config
current-context: prod
clusters:
- name: c
  cluster: {server: "https://127.0.0.1:1"}
users:
- name: u
  user: {token: fake}
contexts:
- name: kind-gitsize
  context: {cluster: c, user: u}
- name: prod
  context: {cluster: c, user: u}
`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)
	return path
}

func TestClientConstructors(t *testing.T) {
	kc := tempKubeconfig(t)
	tests := []struct {
		name, kubeconfig, context string
		wantErr                   string
	}{
		{"allowed context", kc, "kind-gitsize", ""},
		{"allowed context via $KUBECONFIG", "", "kind-gitsize", ""},
		{"current-context is never used", kc, "", "required"},
		{"context in the file but not allowed", kc, "prod", "not allowed"},
		{"missing kubeconfig file", filepath.Join(t.TempDir(), "nope"), "kind-gitsize", "load kubeconfig"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs, err := NewClient(tt.kubeconfig, tt.context, DefaultAllowedContexts)
			dc, derr := NewDynamicClient(tt.kubeconfig, tt.context, DefaultAllowedContexts)
			if tt.wantErr == "" {
				if err != nil || derr != nil || cs == nil || dc == nil {
					t.Fatalf("err = %v / %v", err, derr)
				}
				return
			}
			for _, e := range []error{err, derr} {
				if e == nil || !strings.Contains(e.Error(), tt.wantErr) {
					t.Errorf("err = %v, want %q", e, tt.wantErr)
				}
			}
		})
	}
}

func TestRestConfigIsReadOnlyUserAgent(t *testing.T) {
	cfg, err := restConfig(tempKubeconfig(t), "kind-gitsize", DefaultAllowedContexts)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UserAgent != "trikor (read-only)" || cfg.Host != "https://127.0.0.1:1" {
		t.Errorf("cfg = %s %s", cfg.UserAgent, cfg.Host)
	}
}

// TestInClusterContext: the pod's service account is used only when "in-cluster" is both
// allowlisted and passed explicitly; a kubeconfig context can never be confused with it.
func TestInClusterContext(t *testing.T) {
	kc := tempKubeconfig(t)
	fake := func() (*rest.Config, error) { return &rest.Config{Host: "https://10.0.0.1:443"}, nil }
	notInPod := func() (*rest.Config, error) { return nil, rest.ErrNotInCluster }
	withIn := []string{"kind-gitsize", InClusterContext}
	tests := []struct {
		name, kubeconfig, context string
		allowed                   []string
		load                      func() (*rest.Config, error)
		wantHost, wantErr         string
	}{
		{"allowed and explicit", "", InClusterContext, withIn, fake, "https://10.0.0.1:443", ""},
		{"not allowlisted", "", InClusterContext, DefaultAllowedContexts, fake, "", "not allowed"},
		{"not running in a pod", "", InClusterContext, withIn, notInPod, "", "running in a pod"},
		{"kubeconfig with in-cluster is ambiguous", kc, InClusterContext, withIn, fake, "", "--kubeconfig"},
		{"normal contexts still use the kubeconfig", kc, "kind-gitsize", withIn, fake, "https://127.0.0.1:1", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := inClusterConfig
			inClusterConfig = tt.load
			t.Cleanup(func() { inClusterConfig = old })
			cfg, err := restConfig(tt.kubeconfig, tt.context, tt.allowed)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Host != tt.wantHost || cfg.UserAgent != "trikor (read-only)" {
				t.Errorf("cfg = %s %q", cfg.Host, cfg.UserAgent)
			}
		})
	}
}

// client-go's default (QPS 5, burst 10) made a 50-namespace scan wait about a minute on the
// client side alone (e2e-scale). trikor only reads, so it uses kubectl-like limits.
func TestRestConfigRateLimits(t *testing.T) {
	cfg, err := restConfig(tempKubeconfig(t), "kind-gitsize", DefaultAllowedContexts)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.QPS != clientQPS || cfg.Burst != clientBurst || clientQPS < 50 {
		t.Errorf("QPS %v burst %d, want %v / %d", cfg.QPS, cfg.Burst, clientQPS, clientBurst)
	}
}

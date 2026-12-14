package kube

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if cfg.UserAgent != "gitsize (read-only)" || cfg.Host != "https://127.0.0.1:1" {
		t.Errorf("cfg = %s %s", cfg.UserAgent, cfg.Host)
	}
}

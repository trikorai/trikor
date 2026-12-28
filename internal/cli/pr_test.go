package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/gitops"
	"github.com/trikorai/trikor/internal/locator/search"
	"github.com/trikorai/trikor/internal/patcher/manifest"
	"github.com/trikorai/trikor/internal/prflow"
	"github.com/trikorai/trikor/internal/validate"
)

// The stub inventory (scan_test.go) has shop/checkout with api 1000m / 2Gi (limit 2Gi), 3 replicas.
const shopYAML = `# shop app
apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout
  namespace: shop
spec:
  replicas: 3
  template:
    spec:
      containers:
        - name: api
          image: checkout:1
          resources:
            requests:
              cpu: 1000m   # keep this comment
              memory: 2Gi
            limits:
              memory: 2Gi
`

func gitOrigin(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "apps"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "apps", "shop.yaml"), []byte(shopYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"}, {"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init"},
		{"config", "receive.denyCurrentBranch", "ignore"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

type openCall struct{ provider, remote, token, head, base, title, body, marker string }

func prDeps(opened *[]openCall) Deps {
	return Deps{PR: PRDeps{
		CloneRepo: func(ctx context.Context, src, token string) (PRRepo, error) { return gitops.Clone(ctx, src, token) },
		NewLocator: func(_ context.Context, repoDir, _, _, _ string, _ []string, _ bool) (prflow.Locator, error) {
			return search.Locator{RepoDir: repoDir}, nil
		},
		NewOpener: func(provider, remote, token string) (prflow.OpenPR, error) {
			return func(_ context.Context, head, base, title, body, marker string, _ []string) (string, error) {
				*opened = append(*opened, openCall{provider, remote, token, head, base, title, body, marker})
				return "https://github.com/acme/gitops/pull/1", nil
			}, nil
		},
		Patchers:  []prflow.Patcher{manifest.Patcher{}},
		Validator: validate.Validator{},
	}}
}

func TestPRDryRun(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	origin := gitOrigin(t)
	var opened []openCall
	out, err := runWith(t, prDeps(&opened), "pr", "--context", "kind-gitsize", "--prometheus", "http://p", "--repo", origin, "--confidence", "low")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"-              cpu: 1000m   # keep this comment",
		"+              cpu: 500m   # keep this comment",
		"+              memory: 1232Mi",
		"apps/shop.yaml (manifest, found via search)",
		"dry run: nothing pushed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if len(opened) != 0 {
		t.Error("dry run must not open PRs")
	}
	src, _ := os.ReadFile(filepath.Join(origin, "apps", "shop.yaml"))
	if string(src) != shopYAML {
		t.Error("the source repo must never be modified")
	}
}

func TestPRCreate(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(TokenEnv, "test-token")
	metricsErr = nil
	stubSched = twoNodeCluster // checkout's cut empties n2
	t.Cleanup(func() { stubSched = nil })
	origin := gitOrigin(t)
	var opened []openCall
	out, err := runWith(t, prDeps(&opened), "pr", "--context", "kind-gitsize", "--prometheus", "http://p", "--repo", origin, "--confidence", "low", "--min-saving", "1000", "--create-pr")
	if err != nil || !strings.Contains(out, "nothing to patch") {
		t.Fatalf("high min-saving should leave nothing: %v\n%s", err, out)
	}

	out, err = runWith(t, prDeps(&opened), "pr", "--context", "kind-gitsize", "--prometheus", "http://p", "--repo", origin, "--confidence", "low", "--create-pr")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(opened) != 1 || opened[0].base != "main" || !strings.HasPrefix(opened[0].head, "trikor/shop-checkout-") ||
		!strings.Contains(opened[0].body, opened[0].marker) || !strings.Contains(out, "PR: https://github.com/acme/gitops/pull/1") {
		t.Fatalf("opened = %+v\n%s", opened, out)
	}
	// The PR body states the real assumptions (policy margins and the cluster price blend).
	// It also carries the node estimate: this PR alone frees n2 (unpriced in the stub pricing).
	for _, want := range []string{"| +15% / +20% |", "$0.0300/core-hour", "| Verified infrastructure savings | unavailable (no billing data) |",
		"| Nodes freed (estimate) | **1** node (this PR alone) |", "## Nodes (estimate)", "| ng-1 | 2 | 0 | 1 | `n2` | unpriced |"} {
		if !strings.Contains(opened[0].body, want) {
			t.Errorf("PR body missing %q:\n%s", want, opened[0].body)
		}
	}
	if !strings.Contains(opened[0].title, "requested-resource cost change") {
		t.Errorf("title = %q", opened[0].title)
	}
	if opened[0].provider != "github" || opened[0].token != "test-token" {
		t.Errorf("default provider/token = %q/%q, want github/test-token", opened[0].provider, opened[0].token)
	}
	branches, _ := exec.Command("git", "-C", origin, "branch", "--list", "trikor/*").Output()
	if !strings.Contains(string(branches), opened[0].head) {
		t.Errorf("branch %s not pushed; branches: %s", opened[0].head, branches)
	}
}

func TestPRCreateGitLabProvider(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(TokenEnv, "github-token")
	t.Setenv(GitLabTokenEnv, "gitlab-token")
	metricsErr = nil
	origin := gitOrigin(t)
	cfg := filepath.Join(t.TempDir(), "trikor.yaml")
	if err := os.WriteFile(cfg, []byte("git:\n  provider: gitlab\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var opened []openCall
	out, err := runWith(t, prDeps(&opened), "pr", "--config", cfg, "--context", "kind-gitsize", "--prometheus", "http://p", "--repo", origin, "--confidence", "low", "--create-pr")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(opened) != 1 || opened[0].provider != "gitlab" || opened[0].token != "gitlab-token" {
		t.Fatalf("opened = %+v, want provider gitlab with $%s", opened, GitLabTokenEnv)
	}
}

func TestPRGitLabNeedsItsOwnToken(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(TokenEnv, "github-token")
	t.Setenv(GitLabTokenEnv, "")
	cfg := filepath.Join(t.TempDir(), "trikor.yaml")
	if err := os.WriteFile(cfg, []byte("git:\n  provider: gitlab\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var opened []openCall
	_, err := runWith(t, prDeps(&opened), "pr", "--config", cfg, "--context", "kind-gitsize", "--repo", "x", "--create-pr")
	if err == nil || !strings.Contains(err.Error(), GitLabTokenEnv) {
		t.Errorf("err = %v, want mention of %s", err, GitLabTokenEnv)
	}
}

func TestPRErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(TokenEnv, "")
	var opened []openCall
	// git.repo in config stands in for --repo (the Helm chart passes --repo, CLI users may not).
	withRepo := filepath.Join(t.TempDir(), "trikor.yaml")
	writeFile(t, withRepo, "git:\n  repo: https://github.com/acme/gitops\n")
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"repo required", []string{"pr", "--context", "kind-gitsize"}, "--repo is required (or set git.repo"},
		{"git.repo from config replaces --repo", []string{"pr", "--context", "kind-gitsize", "--config", withRepo}, "needs usage data"},
		{"token required", []string{"pr", "--context", "kind-gitsize", "--repo", "x", "--create-pr"}, TokenEnv},
		{"bad confidence", []string{"pr", "--context", "kind-gitsize", "--repo", "x", "--confidence", "x"}, "--confidence"},
		{"no prometheus", []string{"pr", "--context", "kind-gitsize", "--repo", "x"}, "needs usage data"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := runWith(t, prDeps(&opened), tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

// A local --repo checkout's origin is the repo URL for ArgoCD/Flux (so they can say which file
// is deployed); --repo-url still wins.
func TestPRLocalRepoOriginReachesLocator(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	origin := gitOrigin(t)
	if out, err := exec.Command("git", "-C", origin, "remote", "add", "origin", "https://github.com/acme/gitops.git").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var gotURL []string
	var opened []openCall
	deps := prDeps(&opened)
	deps.PR.SourceOrigin = gitops.SourceOrigin
	deps.PR.NewLocator = func(_ context.Context, repoDir, repoURL, _, _ string, _ []string, _ bool) (prflow.Locator, error) {
		gotURL = append(gotURL, repoURL)
		return search.Locator{RepoDir: repoDir}, nil
	}
	if out, err := runWith(t, deps, "pr", "--context", "kind-gitsize", "--prometheus", "http://p", "--repo", origin, "--confidence", "low"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := runWith(t, deps, "pr", "--context", "kind-gitsize", "--prometheus", "http://p", "--repo", origin, "--repo-url", "https://gitlab.com/x/y", "--confidence", "low"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(gotURL) != 2 || gotURL[0] != "https://github.com/acme/gitops.git" || gotURL[1] != "https://gitlab.com/x/y" {
		t.Errorf("repo URLs given to the locator = %q", gotURL)
	}
}

// A re-run never force-pushes over a reviewer's commit on trikor's branch: the group fails with
// the reason, and the reviewer's commit stays the branch tip.
func TestPRKeepsReviewerCommits(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(TokenEnv, "test-token")
	metricsErr = nil
	origin := gitOrigin(t)
	args := []string{"pr", "--context", "kind-gitsize", "--prometheus", "http://p", "--repo", origin, "--confidence", "low", "--create-pr"}
	var opened []openCall
	if out, err := runWith(t, prDeps(&opened), args...); err != nil || len(opened) != 1 {
		t.Fatalf("first run: %v opened=%d\n%s", err, len(opened), out)
	}
	branch := opened[0].head
	g := func(a ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", origin}, a...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	g("checkout", "-q", branch)
	g("-c", "user.name=rev", "-c", "user.email=rev@example.com", "commit", "-q", "--allow-empty", "-m", "reviewer fix-up")
	reviewed := g("rev-parse", "HEAD")
	g("checkout", "-q", "main")

	// Skipped, not failed: a scheduled run must not fail because someone touched a PR branch.
	out, err := runWith(t, prDeps(&opened), args...)
	if err != nil || !strings.Contains(out, "SKIPPED: branch "+branch) || !strings.Contains(out, "rev@example.com") ||
		!strings.Contains(out, "not overwritten") || !strings.Contains(out, "0 failed, 1 skipped") {
		t.Fatalf("second run must skip without failing: %v\n%s", err, out)
	}
	if tip := g("rev-parse", branch); tip != reviewed {
		t.Fatalf("branch tip %s, want the reviewer's %s (force-pushed over)", tip, reviewed)
	}
}

package gitops

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// origin creates a local repo with one commit to clone from.
func origin(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("cpu: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-q", "-m", "init")
	run("config", "receive.denyCurrentBranch", "ignore")
	return dir
}

func TestCloneDiffResetCommitPush(t *testing.T) {
	ctx := context.Background()
	src := origin(t)
	r, err := Clone(ctx, src, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Cleanup() }()

	base, err := r.DefaultBranch(ctx)
	if err != nil || base != "main" {
		t.Fatalf("DefaultBranch = %q, %v", base, err)
	}
	if u, err := r.RemoteURL(ctx); err != nil || !strings.HasPrefix(u, "file://") {
		t.Errorf("RemoteURL = %q, %v", u, err)
	}
	if err := r.Checkout(ctx, "trikor/test", base); err != nil {
		t.Fatal(err)
	}
	write := func() {
		_ = os.WriteFile(filepath.Join(r.Dir(), "a.yaml"), []byte("cpu: 500m\n"), 0o644)
		_ = os.WriteFile(filepath.Join(r.Dir(), "new.yaml"), []byte("x: 1\n"), 0o644)
	}
	write()
	diff, err := r.Diff(ctx)
	if err != nil || !strings.Contains(diff, "+cpu: 500m") || !strings.Contains(diff, "new.yaml") {
		t.Fatalf("diff = %s, err = %v", diff, err)
	}
	if err := r.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if d, _ := r.Diff(ctx); d != "" {
		t.Errorf("diff after reset = %q", d)
	}

	write()
	if err := r.Commit(ctx, "trikor: test"); err != nil {
		t.Fatal(err)
	}
	if err := r.Push(ctx, "trikor/test"); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("git", "-C", src, "log", "--format=%an %s", "trikor/test", "-1").Output()
	if err != nil || strings.TrimSpace(string(out)) != "trikor trikor: test" {
		t.Errorf("pushed commit = %q, %v", out, err)
	}
}

func TestCloneFailureRedactsToken(t *testing.T) {
	_, err := Clone(context.Background(), "https://127.0.0.1:1/nope.git", "s3cret-token")
	if err == nil {
		t.Fatal("want error")
	}
	if strings.Contains(err.Error(), "s3cret-token") {
		t.Errorf("token leaked: %v", err)
	}
}

func TestRedact(t *testing.T) {
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:s3cret"))
	tests := []struct{ name, in, want string }{
		{"raw token", "fatal: bad s3cret", "fatal: bad ***"},
		{"basic header form", "> Authorization: Basic " + basic, "> Authorization: Basic ***"},
		{"no token configured", "fatal: s3cret", "fatal: s3cret"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tok := "s3cret"
			if tt.name == "no token configured" {
				tok = ""
			}
			if got := redact(tt.in, tok); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// A source that looks like an option must reach git as a URL, never as a flag.
func TestCloneOptionLikeSource(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "pwned")
	_, err := Clone(context.Background(), "--upload-pack=touch "+marker, "")
	if err == nil {
		t.Fatal("want clone error")
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("source was parsed as a git option")
	}
}

func TestCheckoutRejectsOptionLikeBase(t *testing.T) {
	r, err := Clone(context.Background(), origin(t), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Cleanup() }()
	if err := r.Checkout(context.Background(), "trikor/x", "--orphan=evil"); err == nil {
		t.Error("want error for option-like base")
	}
}

// A file trikor writes into a gitignored path (e.g. a new kustomize patch under an ignored
// `kustomize/` dir) must show in the diff, be committed with the kustomization that references
// it, and be removed by Reset. Otherwise the PR points at a file that is not in it.
func TestIgnoredPathsAreHandled(t *testing.T) {
	src := origin(t)
	r, err := Clone(context.Background(), src, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Cleanup() }()
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(r.Dir(), ".gitignore"), []byte("gen/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit(ctx, "ignore gen"); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(r.Dir(), "gen", "patch.yaml")
	write := func() {
		if err := os.MkdirAll(filepath.Dir(newFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(newFile, []byte("cpu: 500m\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if diff, err := r.Diff(ctx); err != nil || !strings.Contains(diff, "gen/patch.yaml") {
		t.Fatalf("diff = %q, err = %v; want the ignored new file", diff, err)
	}
	if err := r.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(newFile); err == nil {
		t.Fatal("Reset left the ignored file behind")
	}
	write()
	if err := r.Commit(ctx, "patch"); err != nil {
		t.Fatal(err)
	}
	if out, err := r.git(ctx, "ls-files", "gen/patch.yaml"); err != nil || out != "gen/patch.yaml" {
		t.Errorf("ignored file not committed: %q %v", out, err)
	}
}

// SourceOrigin reads a local checkout's origin URL so ArgoCD/Flux can be asked which file is
// deployed; anything that is not a remote Git URL (no origin, a local path, file://) is "".
func TestSourceOrigin(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	gitIn := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitIn("init", "-q")
	if got := SourceOrigin(ctx, dir); got != "" {
		t.Errorf("no origin: got %q", got)
	}
	for _, tt := range []struct{ origin, want string }{
		{"https://github.com/acme/gitops.git", "https://github.com/acme/gitops.git"},
		{"git@github.com:acme/gitops.git", "git@github.com:acme/gitops.git"},
		{"ssh://git@gitlab.com/acme/gitops", "ssh://git@gitlab.com/acme/gitops"},
		{"/srv/git/gitops", ""},
		{"file:///srv/git/gitops", ""},
	} {
		_ = exec.Command("git", "-C", dir, "remote", "remove", "origin").Run() // none the first time
		gitIn("remote", "add", "origin", tt.origin)
		if got := SourceOrigin(ctx, dir); got != tt.want {
			t.Errorf("origin %q: got %q, want %q", tt.origin, got, tt.want)
		}
	}
	if got := SourceOrigin(ctx, "https://github.com/acme/gitops"); got != "" {
		t.Errorf("a URL is not a local checkout: got %q", got)
	}
	if got := SourceOrigin(ctx, "--upload-pack=x"); got != "" {
		t.Errorf("flag-like source: got %q", got)
	}
}

// ForeignTip reports a remote branch whose tip commit someone other than trikor authored or
// committed (a reviewer's commit on top, an amend or a rebase): pushing would discard it.
func TestForeignTip(t *testing.T) {
	ctx := context.Background()
	origin := t.TempDir()
	g := func(dir string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	g(origin, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(origin, "a.yaml"), []byte("a: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g(origin, "add", ".")
	g(origin, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init")
	// trikor's branch, as trikor pushes it.
	g(origin, "checkout", "-q", "-b", "trikor/ours")
	g(origin, "-c", "user.name="+AuthorName, "-c", "user.email="+AuthorEmail, "commit", "-q", "--allow-empty", "-m", "trikor")
	// a branch a reviewer pushed to, and one where a reviewer amended trikor's commit.
	g(origin, "checkout", "-q", "-b", "trikor/reviewed")
	g(origin, "-c", "user.name=rev", "-c", "user.email=rev@example.com", "commit", "-q", "--allow-empty", "-m", "fix-up")
	g(origin, "checkout", "-q", "-b", "trikor/amended", "trikor/ours")
	g(origin, "-c", "user.name=rev", "-c", "user.email=rev@example.com", "commit", "-q", "--amend", "--no-edit", "--allow-empty")
	g(origin, "checkout", "-q", "main")

	r, err := Clone(ctx, origin, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Cleanup() }()
	for branch, want := range map[string]string{"trikor/ours": "", "trikor/missing": "", "trikor/reviewed": "rev@example.com", "trikor/amended": "rev@example.com"} {
		got, err := r.ForeignTip(ctx, branch)
		if err != nil || !strings.Contains(got, want) || (want == "") != (got == "") {
			t.Errorf("%s: ForeignTip = %q, %v; want mention of %q", branch, got, err, want)
		}
	}
	if _, err := r.ForeignTip(ctx, "-x"); err == nil {
		t.Error("flag-like branch must be refused")
	}
}

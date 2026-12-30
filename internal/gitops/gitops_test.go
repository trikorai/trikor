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
	diff, err := r.Diff(ctx, []string{"a.yaml", "new.yaml"})
	if err != nil || !strings.Contains(diff, "+cpu: 500m") || !strings.Contains(diff, "new.yaml") {
		t.Fatalf("diff = %s, err = %v", diff, err)
	}
	if err := r.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if d, _ := r.Diff(ctx, []string{"a.yaml", "new.yaml"}); d != "" {
		t.Errorf("diff after reset = %q", d)
	}

	write()
	if err := r.Commit(ctx, "trikor: test", []string{"a.yaml", "new.yaml"}); err != nil {
		t.Fatal(err)
	}
	if moved, err := r.Push(ctx, "trikor/test", ""); err != nil || moved {
		t.Fatalf("push: moved=%v err=%v", moved, err)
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
	if err := r.Commit(ctx, "ignore gen", []string{".gitignore"}); err != nil {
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
	if diff, err := r.Diff(ctx, []string{"gen/patch.yaml"}); err != nil || !strings.Contains(diff, "gen/patch.yaml") {
		t.Fatalf("diff = %q, err = %v; want the ignored new file", diff, err)
	}
	if err := r.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(newFile); err == nil {
		t.Fatal("Reset left the ignored file behind")
	}
	write()
	if err := r.Commit(ctx, "patch", []string{"gen/patch.yaml"}); err != nil {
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

// RemoteTip returns the remote branch's tip and who else touched it (a reviewer's commit on top,
// an amend or a rebase); a missing branch is "", and git errors are errors, not "missing".
func TestRemoteTip(t *testing.T) {
	ctx := context.Background()
	origin := t.TempDir()
	g := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	g(origin, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(origin, "a.yaml"), []byte("a: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g(origin, "add", ".")
	g(origin, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init")
	g(origin, "checkout", "-q", "-b", "trikor/ours")
	g(origin, "-c", "user.name="+AuthorName, "-c", "user.email="+AuthorEmail, "commit", "-q", "--allow-empty", "-m", "trikor")
	ours := g(origin, "rev-parse", "HEAD")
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
	for branch, want := range map[string]struct{ sha, who string }{
		"trikor/ours": {ours, ""}, "trikor/missing": {"", ""},
		"trikor/reviewed": {"?", "rev@example.com"}, "trikor/amended": {"?", "rev@example.com"},
	} {
		sha, who, err := r.RemoteTip(ctx, branch)
		if err != nil || (want.sha != "?" && sha != want.sha) || (want.sha == "?" && sha == "") ||
			(want.who == "") != (who == "") || !strings.Contains(who, want.who) {
			t.Errorf("%s: RemoteTip = %q, %q, %v; want sha %q, who %q", branch, sha, who, err, want.sha, want.who)
		}
	}
	if _, _, err := r.RemoteTip(ctx, "-x"); err == nil {
		t.Error("flag-like branch must be refused")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := r.RemoteTip(canceled, "trikor/ours"); err == nil {
		t.Error("a git failure (canceled context) must be an error, not \"no branch\"")
	}
}

// Push is a lease on the tip trikor read: if the remote branch moved since (a reviewer pushed
// after the clone), or appeared when trikor expected none, nothing is overwritten.
func TestPushLease(t *testing.T) {
	ctx := context.Background()
	src := origin(t)
	g := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", src}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	r, err := Clone(ctx, src, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Cleanup() }()
	commit := func(branch string) {
		t.Helper()
		if err := r.Checkout(ctx, branch, "main"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.Dir(), "a.yaml"), []byte("cpu: 500m\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := r.Commit(ctx, "rightsize", []string{"a.yaml"}); err != nil {
			t.Fatal(err)
		}
	}
	// 1. The branch does not exist (expect ""), and nobody created it: pushed.
	commit("trikor/new")
	if moved, err := r.Push(ctx, "trikor/new", ""); err != nil || moved {
		t.Fatalf("first push: moved=%v err=%v", moved, err)
	}
	// 2. A reviewer pushes after trikor read the tip: the lease refuses, their commit stays.
	tip := g("rev-parse", "trikor/new")
	g("checkout", "-q", "trikor/new")
	g("-c", "user.name=rev", "-c", "user.email=rev@example.com", "commit", "-q", "--allow-empty", "-m", "reviewer")
	reviewer := g("rev-parse", "HEAD")
	g("checkout", "-q", "main")
	commit("trikor/new")
	moved, err := r.Push(ctx, "trikor/new", tip)
	if err != nil || !moved {
		t.Fatalf("stale lease: moved=%v err=%v, want moved", moved, err)
	}
	if got := g("rev-parse", "trikor/new"); got != reviewer {
		t.Fatalf("tip %s, want the reviewer's %s", got, reviewer)
	}
	// 3. trikor expected no branch, but one appeared meanwhile: not overwritten either.
	g("branch", "trikor/raced", "main")
	commit("trikor/raced")
	if moved, err := r.Push(ctx, "trikor/raced", ""); err != nil || !moved {
		t.Fatalf("appeared meanwhile: moved=%v err=%v, want moved", moved, err)
	}
}

// Only the files the patchers wrote are diffed and committed: whatever else a render or a chart
// build left in the clone (a stray file, an ignored download, another edit) stays out of the PR.
func TestCommitOnlyPatchedFiles(t *testing.T) {
	src := origin(t)
	ctx := context.Background()
	r, err := Clone(ctx, src, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Cleanup() }()
	if err := r.Checkout(ctx, "trikor/only", "main"); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"a.yaml": "cpu: 500m\n", "stray.yaml": "x: 1\n", ".gitignore": "charts/\n", "charts/dep-1.0.0.tgz": "binary",
	} {
		p := filepath.Join(r.Dir(), name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	diff, err := r.Diff(ctx, []string{"a.yaml"})
	if err != nil || !strings.Contains(diff, "+cpu: 500m") || strings.Contains(diff, "stray") || strings.Contains(diff, "gitignore") || strings.Contains(diff, "tgz") {
		t.Fatalf("diff must show only a.yaml: %v\n%s", err, diff)
	}
	if err := r.Commit(ctx, "rightsize", []string{"a.yaml"}); err != nil {
		t.Fatal(err)
	}
	files, err := r.git(ctx, "show", "--name-only", "--format=", "HEAD")
	if err != nil || files != "a.yaml" {
		t.Fatalf("committed files = %q, %v; want only a.yaml", files, err)
	}
	for _, bad := range [][]string{nil, {"../outside.yaml"}, {"/etc/passwd"}, {"-p"}, {"charts"}} {
		if err := r.Commit(ctx, "bad", bad); err == nil {
			t.Errorf("Commit(%q) must be refused", bad)
		}
	}
}

// OriginalChange finds trikor's commit for a file (newest on HEAD, or a PR ref) and returns the
// lines it removed and added.
func TestOriginalChange(t *testing.T) {
	src := origin(t)
	ctx := context.Background()
	r, err := Clone(ctx, src, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Cleanup() }()
	if err := r.Checkout(ctx, "work", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Dir(), "a.yaml"), []byte("cpu: 500m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit(ctx, "trikor: rightsize", []string{"a.yaml"}); err != nil {
		t.Fatal(err)
	}
	// A later commit by a person touching another file does not hide trikor's.
	if err := os.WriteFile(filepath.Join(r.Dir(), "b.yaml"), []byte("x: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.git(ctx, "add", "b.yaml"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.git(ctx, "-c", "user.name=p", "-c", "user.email=p@example.com", "commit", "-q", "-m", "person"); err != nil {
		t.Fatal(err)
	}
	commit, diff, err := r.OriginalChange(ctx, "", "a.yaml")
	if err != nil || commit == "" || !changed(diff, "cpu: 1", "cpu: 500m") {
		t.Fatalf("OriginalChange = %q %q, %v", commit, diff, err)
	}
	if commit, _, err := r.OriginalChange(ctx, "", "b.yaml"); err != nil || commit != "" {
		t.Errorf("a file trikor never changed: %q, %v", commit, err)
	}

	// Through a PR ref (survives squash merges): push trikor's commit as refs/pull/7/head.
	if _, err := r.git(ctx, "push", "-q", "origin", "HEAD~1:refs/pull/7/head", "HEAD:refs/pull/8/head"); err != nil {
		t.Fatal(err)
	}
	fresh, err := Clone(ctx, src, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fresh.Cleanup() }()
	if _, diff, err := fresh.OriginalChange(ctx, "refs/pull/7/head", "a.yaml"); err != nil || !changed(diff, "cpu: 1", "cpu: 500m") {
		t.Errorf("via PR ref: %q, %v", diff, err)
	}
	// The PR's tip is someone else's commit: not trusted.
	if _, _, err := fresh.OriginalChange(ctx, "refs/pull/8/head", "a.yaml"); err == nil || !strings.Contains(err.Error(), "not trikor's") {
		t.Errorf("a PR tip by someone else must be refused, got %v", err)
	}
	for _, bad := range []string{"-x", "refs/heads/main", "refs/pull/x/head"} {
		if _, _, err := fresh.OriginalChange(ctx, bad, "a.yaml"); err == nil {
			t.Errorf("ref %q must be refused", bad)
		}
	}
}

// Clones are shallow (--depth 1): trikor's commit, already on the remote, has no parent there, so
// its diff would look like the whole file being created. History is deepened first.
func TestOriginalChangeShallowClone(t *testing.T) {
	src := origin(t)
	ctx := context.Background()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "a.yaml"), []byte("cpu: 500m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("-c", "user.name=trikor", "-c", "user.email="+AuthorEmail, "commit", "-qam", "trikor: rightsize")
	if err := os.WriteFile(filepath.Join(src, "b.yaml"), []byte("x: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "b.yaml")
	git("-c", "user.name=p", "-c", "user.email=p@example.com", "commit", "-qm", "later")
	r, err := Clone(ctx, "file://"+src, "") // file:// so --depth applies, as for a remote
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Cleanup() }()
	commit, diff, err := r.OriginalChange(ctx, "", "a.yaml")
	if err != nil || commit == "" || !changed(diff, "cpu: 1", "cpu: 500m") {
		t.Fatalf("shallow clone: %q %q %v", commit, diff, err)
	}
}

// A lease refusal is read from git push --porcelain's flag and summary (never translated), not
// from English error text; a hook or protection refusal stays an error.
func TestLeaseRefused(t *testing.T) {
	ref := "refs/heads/trikor/x"
	tests := []struct {
		name, out string
		want      bool
	}{
		{"stale lease", "To /tmp/o\n!\tHEAD:refs/heads/trikor/x\t[rejected] (stale info)\nDone\n", true},
		{"appeared meanwhile", "To /tmp/o\n!\tHEAD:refs/heads/trikor/x\t[rejected] (fetch first)\nDone\n", true},
		{"protected branch / hook", "To /tmp/o\n!\tHEAD:refs/heads/trikor/x\t[remote rejected] (pre-receive hook declined)\nDone\n", false},
		{"another ref rejected", "To /tmp/o\n!\tHEAD:refs/heads/other\t[rejected] (stale info)\nDone\n", false},
		{"pushed", "To /tmp/o\n+\tHEAD:refs/heads/trikor/x\tabc...def (forced update)\nDone\n", false},
	}
	for _, tt := range tests {
		if got := leaseRefused(tt.out, ref); got != tt.want {
			t.Errorf("%s: leaseRefused = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// changed: diff replaces line from with to.
func changed(diff, from, to string) bool {
	return strings.Contains(diff, "\n-"+from+"\n") && strings.Contains(diff, "\n+"+to)
}

// Paths git would quote (spaces, non-ASCII) commit normally; "." and directories are refused by
// Diff too; a refused commit leaves nothing staged.
func TestCommitPathEdgeCases(t *testing.T) {
	src := origin(t)
	ctx := context.Background()
	r, err := Clone(ctx, src, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Cleanup() }()
	if err := r.Checkout(ctx, "trikor/edge", "main"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"my app/values.yaml", "café/values.yaml"} {
		p := filepath.Join(r.Dir(), name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("cpu: 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := r.Commit(ctx, "add "+name, []string{name}); err != nil {
			t.Errorf("Commit(%q): %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(r.Dir(), "stray.yaml"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{".", "my app"} {
		if _, err := r.Diff(ctx, []string{bad}); err == nil {
			t.Errorf("Diff(%q) must be refused", bad)
		}
	}
	// A commit refused by the staged-files check (the directory slipped past by a direct caller)
	// must not leave its files in the index.
	if err := os.WriteFile(filepath.Join(r.Dir(), "my app", "other.yaml"), []byte("y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit(ctx, "dir", []string{"my app"}); err == nil {
		t.Fatal("a directory path must be refused")
	}
	if staged, _ := r.git(ctx, "diff", "--cached", "--name-only"); staged != "" {
		t.Errorf("refused commit left staged files: %q", staged)
	}
	// Something else already staged: the staged-files check refuses, then unstages everything.
	if _, err := r.git(ctx, "add", "stray.yaml"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Dir(), "a.yaml"), []byte("cpu: 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit(ctx, "patch", []string{"a.yaml"}); err == nil || !strings.Contains(err.Error(), "stray.yaml") {
		t.Fatalf("a pre-staged stray file must refuse the commit: %v", err)
	}
	if staged, _ := r.git(ctx, "diff", "--cached", "--name-only"); staged != "" {
		t.Errorf("refused commit left staged files: %q", staged)
	}
}

// A multi-file rollback check fetches history (or the PR ref) once per clone, not once per file:
// after one --deepen the clone is still shallow, and each further file would deepen again.
func TestOriginalChangeFetchesOnce(t *testing.T) {
	src := origin(t)
	ctx := context.Background()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	for _, f := range []string{"a.yaml", "b.yaml"} {
		if err := os.WriteFile(filepath.Join(src, f), []byte("cpu: 500m\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".")
	git("-c", "user.name=trikor", "-c", "user.email="+AuthorEmail, "commit", "-qm", "trikor: rightsize")
	git("update-ref", "refs/pull/9/head", "HEAD")
	git("-c", "user.name=p", "-c", "user.email=p@example.com", "commit", "-q", "--allow-empty", "-m", "later")
	for _, ref := range []string{"", "refs/pull/9/head"} {
		r, err := Clone(ctx, "file://"+src, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"a.yaml", "b.yaml", "a.yaml"} {
			if c, _, err := r.OriginalChange(ctx, ref, f); err != nil || c == "" {
				t.Fatalf("ref %q %s: %q %v", ref, f, c, err)
			}
		}
		if r.fetches != 1 {
			t.Errorf("ref %q: %d fetches for 3 lookups, want 1", ref, r.fetches)
		}
		_ = r.Cleanup()
	}
}

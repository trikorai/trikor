// Package gitops wraps the `git` CLI for a disposable working clone. The user's own checkout
// is never modified: everything happens in a temporary clone. The one exception is read-only:
// ChangedSince inspects the user's checkout for `trikor check --base`.
package gitops

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Author is the identity used for trikor's commits in the temporary clone.
const (
	AuthorName  = "trikor"
	AuthorEmail = "trikor@users.noreply.github.com"
)

// Repo is a clone in a temporary directory.
type Repo struct {
	dir   string
	token string // HTTPS token, sent as an HTTP header via env (never in argv or URLs)

	// Rollback checks, once per clone: history deepened, and each PR ref's verified tip.
	deepened bool
	prTips   map[string]prTip
	fetches  int // network fetches made by OriginalChange (tests)
}

type prTip struct {
	commit string
	err    error
}

// Clone makes a shallow clone of src (a URL or a local path) into a new temp dir.
func Clone(ctx context.Context, src, token string) (*Repo, error) {
	dir, err := os.MkdirTemp("", "trikor-repo-*")
	if err != nil {
		return nil, fmt.Errorf("temp dir: %w", err)
	}
	r := &Repo{dir: dir, token: token}
	url := src
	if abs, err := filepath.Abs(src); err == nil && isDir(abs) {
		url = "file://" + abs // file:// makes --depth work for local repos
	}
	if _, err := r.git(ctx, "clone", "--depth", "1", "--no-single-branch", "--", url, dir); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return r, nil
}

// Dir is the clone's working tree.
func (r *Repo) Dir() string { return r.dir }

// Cleanup deletes the clone.
func (r *Repo) Cleanup() error { return os.RemoveAll(r.dir) }

// DefaultBranch is the branch checked out after cloning.
func (r *Repo) DefaultBranch(ctx context.Context) (string, error) {
	return r.git(ctx, "rev-parse", "--abbrev-ref", "HEAD")
}

// RemoteURL is origin's URL.
func (r *Repo) RemoteURL(ctx context.Context) (string, error) {
	return r.git(ctx, "remote", "get-url", "origin")
}

// Checkout (re)creates branch from base.
func (r *Repo) Checkout(ctx context.Context, branch, base string) error {
	if strings.HasPrefix(branch, "-") || strings.HasPrefix(base, "-") {
		return fmt.Errorf("checkout %q from %q: branch names cannot start with '-'", branch, base)
	}
	_, err := r.git(ctx, "checkout", "-q", "-B", branch, base)
	return err
}

// Diff shows the working-tree changes to paths (repo-relative), including new files.
//
// The clone is fresh, so every ignored file in it was written by trikor (e.g. a patch under a
// gitignored path): Diff, Commit and Reset therefore include ignored files (--force / -x).
func (r *Repo) Diff(ctx context.Context, paths []string) (string, error) {
	if err := r.checkPaths(paths); err != nil {
		return "", fmt.Errorf("diff: %w", err)
	}
	// --force: a new file under an ignored path (a Kustomize patch) must still show.
	if _, err := r.git(ctx, append([]string{"add", "-N", "--force", "--"}, paths...)...); err != nil {
		return "", err
	}
	return r.git(ctx, append([]string{"--no-pager", "diff", "--no-color", "--"}, paths...)...)
}

// checkPaths: at least one path, each a repo-relative file inside the repo (never "." or a
// directory, which would sweep in everything below it).
func (r *Repo) checkPaths(paths []string) error {
	if len(paths) == 0 {
		return errors.New("no files to stage")
	}
	for _, p := range paths {
		if !filepath.IsLocal(p) || strings.HasPrefix(p, "-") || filepath.Clean(p) == "." {
			return fmt.Errorf("path %q is not a file inside the repository", p)
		}
		if fi, err := os.Lstat(filepath.Join(r.dir, p)); err == nil && fi.IsDir() {
			return fmt.Errorf("path %q is a directory, not a file", p)
		}
	}
	return nil
}

// Reset discards all working-tree changes.
func (r *Repo) Reset(ctx context.Context) error {
	if _, err := r.git(ctx, "reset", "-q", "--hard"); err != nil {
		return err
	}
	_, err := r.git(ctx, "clean", "-q", "-fdx")
	return err
}

// Commit stages exactly paths (the files the patchers wrote) and commits them as trikor. Anything
// else in the clone (a render's leftovers, a downloaded chart) stays out; a path that staged other
// files (a directory) is refused.
func (r *Repo) Commit(ctx context.Context, msg string, paths []string) error {
	if err := r.checkPaths(paths); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	if _, err := r.git(ctx, append([]string{"add", "--force", "--"}, paths...)...); err != nil {
		return err
	}
	// -z: names as they are; without it git quotes non-ASCII and special characters.
	staged, err := r.git(ctx, "diff", "--cached", "--name-only", "--no-renames", "-z")
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, p := range paths {
		want[filepath.ToSlash(filepath.Clean(p))] = true
	}
	for f := range strings.SplitSeq(staged, "\x00") {
		if f != "" && !want[f] {
			_, _ = r.git(ctx, "reset", "-q") // leave nothing staged for the next caller
			return fmt.Errorf("commit: %q would be committed but no patcher wrote it", f)
		}
	}
	_, err = r.git(ctx, "-c", "user.name="+AuthorName, "-c", "user.email="+AuthorEmail, "commit", "-q", "-m", msg)
	return err
}

// Push force-pushes branch, but only over the tip trikor read (expect, from RemoteTip; "" = the
// branch must not exist yet): git's --force-with-lease refuses when the remote branch moved in the
// meantime, so a commit pushed while trikor ran is never discarded. moved reports that refusal.
func (r *Repo) Push(ctx context.Context, branch, expect string) (moved bool, err error) {
	if strings.HasPrefix(branch, "-") || strings.HasPrefix(expect, "-") {
		return false, fmt.Errorf("push %q: branch and lease cannot start with '-'", branch)
	}
	ref := "refs/heads/" + branch
	out, err := r.git(ctx, "push", "--porcelain", "--force-with-lease="+ref+":"+expect, "origin", "HEAD:"+ref)
	if err != nil && leaseRefused(out, ref) {
		return true, nil
	}
	return false, err
}

// leaseRefused reads git push --porcelain output: ref's line is flagged "!" with "[rejected]"
// (the lease, or the branch appearing meanwhile). "[remote rejected]" (a hook, a protected
// branch) is a real failure, not a moved branch.
func leaseRefused(out, ref string) bool {
	for l := range strings.SplitSeq(out, "\n") {
		f := strings.Split(l, "\t")
		if len(f) == 3 && f[0] == "!" && strings.HasSuffix(f[1], ":"+ref) && strings.HasPrefix(f[2], "[rejected]") {
			return true
		}
	}
	return false
}

// RemoteTip returns the remote branch's tip ("" when it does not exist) and, when someone other
// than trikor authored or committed that tip, who. trikor rebuilds its branch from the base on
// every run, so anyone else's commit there (a reviewer's fix-up, an amend, a rebase) would be
// discarded by the push. The clone has every branch tip (--no-single-branch); only a missing ref
// is "absent", any git failure is an error.
func (r *Repo) RemoteTip(ctx context.Context, branch string) (sha, who string, err error) {
	if strings.HasPrefix(branch, "-") {
		return "", "", fmt.Errorf("branch %q cannot start with '-'", branch)
	}
	ref := "refs/remotes/origin/" + branch
	out, err := r.git(ctx, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		return "", "", err
	}
	if sha = strings.TrimSpace(out); sha == "" {
		return "", "", nil // no such branch yet
	}
	out, err = r.git(ctx, "log", "-1", "--format=%ae%x00%ce", sha)
	if err != nil {
		return "", "", err
	}
	author, committer, _ := strings.Cut(strings.TrimSpace(out), "\x00")
	if author == AuthorEmail && committer == AuthorEmail {
		return sha, "", nil
	}
	return sha, fmt.Sprintf("its latest commit is by %s (committed by %s)", author, committer), nil
}

func (r *Repo) git(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if args[0] != "clone" {
		cmd.Dir = r.dir
	}
	// LC_ALL=C: git's messages are never translated, so what trikor reads back is stable.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	if r.token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + r.token)) // keep in sync with redact
		cmd.Env = append(cmd.Env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: Basic "+basic)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		// stdout too: git push --porcelain reports refused refs there, with a non-zero exit.
		return strings.TrimSpace(stdout.String()), fmt.Errorf("git %s: %w: %s", args[0], err, redact(strings.TrimSpace(stderr.String()), r.token))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// redact hides the token in both forms git may print it: raw, and inside the Basic header.
func redact(s, token string) string {
	if token == "" {
		return s
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return strings.NewReplacer(basic, "***", token, "***").Replace(s)
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// SourceOrigin returns the origin URL of a local checkout src, so the PR flow can ask
// ArgoCD/Flux which file in it is deployed. It is "" when src is not a local directory, has no
// origin, or the origin is not a remote Git URL (a path or file://).
func SourceOrigin(ctx context.Context, src string) string {
	if strings.HasPrefix(src, "-") || !isDir(src) {
		return ""
	}
	out, err := exec.CommandContext(ctx, "git", "-C", src, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	u := strings.TrimSpace(string(out))
	switch {
	case strings.HasPrefix(u, "https://"), strings.HasPrefix(u, "ssh://"), strings.HasPrefix(u, "git@"):
		return u
	}
	return ""
}

// prRef is a pull/merge request head ref, which hosts keep after the branch is deleted or the PR
// squash-merged: GitHub refs/pull/N/head, GitLab refs/merge-requests/N/head.
// historyDepth bounds how many commits a rollback check fetches into a shallow clone.
const historyDepth = 500

var prRef = regexp.MustCompile(`^refs/(pull|merge-requests)/[0-9]+/head$`)

// OriginalChange finds trikor's commit that changed file and returns its SHA and the lines it
// removed and added (trimmed; diff headers excluded). With ref (a PR head ref) the commit is that
// ref's tip, fetched from origin, and must be authored and committed by trikor. Without it, the
// newest commit on HEAD authored by trikor that touched file. It returns the commit's diff of
// file. commit "" = none found.
func (r *Repo) OriginalChange(ctx context.Context, ref, file string) (commit, diff string, err error) {
	if err := r.checkPaths([]string{file}); err != nil {
		return "", "", err
	}
	if ref != "" {
		if !prRef.MatchString(ref) {
			return "", "", fmt.Errorf("original change: %q is not a pull/merge request head ref", ref)
		}
		if commit, err = r.prTip(ctx, ref); err != nil {
			return "", "", err
		}
	} else {
		// Clones are shallow: fetch enough history, once, to find trikor's commit and its parent
		// (after one --deepen the clone is still shallow; deepening per file would refetch).
		if !r.deepened {
			if shallow, err := r.git(ctx, "rev-parse", "--is-shallow-repository"); err != nil {
				return "", "", err
			} else if shallow == "true" {
				r.fetches++
				if _, err := r.git(ctx, "fetch", "-q", "--deepen", strconv.Itoa(historyDepth), "origin"); err != nil {
					return "", "", fmt.Errorf("fetch history: %w", err)
				}
			}
			r.deepened = true
		}
		commit, err = r.git(ctx, "log", "-1", "--format=%H", "--fixed-strings", "--author=<"+AuthorEmail+">", "HEAD", "--", file)
		if err != nil || commit == "" {
			return "", "", err
		}
	}
	// Without its parent (beyond the fetched history) the diff would be the whole file: unusable.
	if _, err := r.git(ctx, "rev-parse", "--verify", "-q", commit+"^"); err != nil {
		return "", "", nil
	}
	diff, err = r.git(ctx, "show", "--no-color", "--no-ext-diff", "--format=", commit, "--", file)
	if err != nil {
		return "", "", err
	}
	return commit, diff, nil
}

// prTip fetches ref (with its parent: --depth 2, so the diff is the PR's change) once per clone and
// returns its tip, which must be authored and committed by trikor. A refusal is remembered too:
// the ref does not change during a run.
func (r *Repo) prTip(ctx context.Context, ref string) (string, error) {
	if t, ok := r.prTips[ref]; ok {
		return t.commit, t.err
	}
	commit, err := r.fetchPRTip(ctx, ref)
	if r.prTips == nil {
		r.prTips = map[string]prTip{}
	}
	if ctx.Err() == nil { // a canceled fetch says nothing about the ref
		r.prTips[ref] = prTip{commit, err}
	}
	return commit, err
}

func (r *Repo) fetchPRTip(ctx context.Context, ref string) (string, error) {
	r.fetches++
	if _, err := r.git(ctx, "fetch", "-q", "--depth", "2", "origin", ref); err != nil {
		return "", fmt.Errorf("fetch %s: %w", ref, err)
	}
	commit, err := r.git(ctx, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil {
		return "", err
	}
	who, err := r.git(ctx, "log", "-1", "--format=%ae%x00%ce", commit)
	if err != nil {
		return "", err
	}
	if a, c, _ := strings.Cut(who, "\x00"); a != AuthorEmail || c != AuthorEmail {
		return "", fmt.Errorf("%s's tip %.12s is not trikor's commit (author %s, committer %s): its values cannot be trusted", ref, commit, a, c)
	}
	return commit, nil
}

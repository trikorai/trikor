package gitops

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// Changes is what `trikor check --base` compares: the files that differ between the merge
// base of a ref and HEAD and the working tree, with their content at the merge base.
type Changes struct {
	MergeBase string
	Paths     []string          // changed files, relative to the directory given, sorted
	Base      map[string][]byte // content at MergeBase; a path not in it is new
}

// ChangedSince lists the files under paths (relative to dir; none = all) that changed since the
// merge base of ref and HEAD, including uncommitted and untracked files, and reads their base
// content. It only reads: dir is the user's own checkout and is never modified.
//
// The merge base (not ref itself) is the baseline, so commits that landed on the base branch
// after the PR branched off do not count as changes made by the PR.
func ChangedSince(ctx context.Context, dir, ref string, paths []string) (Changes, error) {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return Changes{}, fmt.Errorf("invalid base ref %q", ref) // never let a ref become a git option
	}
	for _, p := range paths {
		if strings.HasPrefix(p, "-") {
			return Changes{}, fmt.Errorf("invalid path %q", p)
		}
	}
	if len(paths) == 0 {
		paths = []string{"."}
	}
	out := func(args ...string) ([]byte, error) { return readGit(ctx, dir, args...) }
	mb, err := out("merge-base", ref, "HEAD")
	if err != nil {
		return Changes{}, fmt.Errorf("find merge base of %s and HEAD (in CI, fetch the base branch with full history): %w", ref, err)
	}
	c := Changes{MergeBase: strings.TrimSpace(string(mb)), Base: map[string][]byte{}}
	diff, err := out(append([]string{"diff", "--name-only", "--no-renames", "--relative", "-z", c.MergeBase, "--"}, paths...)...)
	if err != nil {
		return Changes{}, err
	}
	untracked, err := out(append([]string{"ls-files", "--others", "--exclude-standard", "-z", "--"}, paths...)...)
	if err != nil {
		return Changes{}, err
	}
	c.Paths = nulList(append(diff, untracked...))
	if len(c.Paths) == 0 {
		return c, nil
	}
	existing, err := out(append([]string{"ls-tree", "-z", "--name-only", c.MergeBase, "--"}, c.Paths...)...)
	if err != nil {
		return Changes{}, err
	}
	for _, p := range nulList(existing) {
		src, err := out("show", c.MergeBase+":./"+p)
		if err != nil {
			return Changes{}, err
		}
		c.Base[p] = src
	}
	return c, nil
}

// readGit runs a read-only git command in dir and returns its raw stdout.
func readGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// nulList splits NUL-separated git output into sorted, unique entries.
func nulList(b []byte) []string {
	var out []string
	for _, p := range strings.Split(string(b), "\x00") {
		if p != "" {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

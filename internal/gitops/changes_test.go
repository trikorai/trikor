package gitops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestChangedSince(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(p, s string) {
		t.Helper()
		_ = os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	write("apps/a.yaml", "cpu: 1\n")
	write("apps/gone.yaml", "x: 1\n")
	write("other/o.yaml", "x: 1\n")
	run("add", ".")
	run("commit", "-q", "-m", "init")
	run("checkout", "-q", "-b", "pr")
	write("apps/a.yaml", "cpu: 2\n")
	run("rm", "-q", "apps/gone.yaml")
	run("commit", "-q", "-am", "pr")
	write("apps/new.yaml", "x: 2\n") // untracked
	write("other/o.yaml", "x: 3\n")  // outside the paths
	// main moves on after the branch point: not the PR's change.
	run("checkout", "-q", "main")
	write("apps/later.yaml", "x: 4\n")
	run("add", "apps/later.yaml")
	run("commit", "-q", "-m", "later")
	run("checkout", "-q", "pr")

	c, err := ChangedSince(context.Background(), dir, "main", []string{"apps"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Paths, ","); got != "apps/a.yaml,apps/gone.yaml,apps/new.yaml" {
		t.Errorf("paths = %s", got)
	}
	if string(c.Base["apps/a.yaml"]) != "cpu: 1\n" || string(c.Base["apps/gone.yaml"]) != "x: 1\n" {
		t.Errorf("base = %q", c.Base)
	}
	if _, ok := c.Base["apps/new.yaml"]; ok {
		t.Error("a new file has no base content")
	}
	// Paths are relative to the directory given, also from a subdirectory.
	c, err = ChangedSince(context.Background(), filepath.Join(dir, "apps"), "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Paths, ","); got != "a.yaml,gone.yaml,new.yaml" || string(c.Base["a.yaml"]) != "cpu: 1\n" {
		t.Errorf("subdir: paths = %s, base %q", got, c.Base)
	}
	for _, bad := range []string{"", "--output=/tmp/x", "-p"} {
		if _, err := ChangedSince(context.Background(), dir, bad, nil); err == nil || !strings.Contains(err.Error(), "invalid base ref") {
			t.Errorf("ref %q: err = %v", bad, err)
		}
	}
	if _, err := ChangedSince(context.Background(), dir, "main", []string{"--exec=x"}); err == nil || !strings.Contains(err.Error(), "invalid path") {
		t.Errorf("option-like path: err = %v", err)
	}
	if _, err := ChangedSince(context.Background(), dir, "nope", nil); err == nil || !strings.Contains(err.Error(), "merge base of nope") {
		t.Errorf("unknown ref: err = %v", err)
	}
}

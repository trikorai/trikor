package repofs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// layout: root/app.yaml, root/inside -> app.yaml, root/out -> outside/secret.yaml, outside/secret.yaml.
func layout(t *testing.T) (root, outsideFile string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{root, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	outsideFile = filepath.Join(outside, "secret.yaml")
	for p, body := range map[string]string{filepath.Join(root, "app.yaml"): "a: 1\n", outsideFile: "keep: me\n"} {
		if err := os.WriteFile(p, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("app.yaml", filepath.Join(root, "inside.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "out.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "outdir")); err != nil {
		t.Fatal(err)
	}
	return root, outsideFile
}

func TestRepoFS(t *testing.T) {
	root, outsideFile := layout(t)
	if b, err := ReadFile(root, "app.yaml"); err != nil || string(b) != "a: 1\n" {
		t.Fatalf("read inside: %q, %v", b, err)
	}
	if b, err := ReadFile(root, "inside.yaml"); err != nil || string(b) != "a: 1\n" {
		t.Errorf("a symlink that stays in the repo is fine: %q, %v", b, err)
	}
	for _, rel := range []string{"out.yaml", "outdir/secret.yaml", "../outside/secret.yaml", outsideFile} {
		if _, err := ReadFile(root, rel); err == nil || !strings.Contains(err.Error(), "outside the repository") {
			t.Errorf("read %s: err = %v, want a refusal", rel, err)
		}
		if err := WriteFile(root, rel, []byte("pwned\n")); err == nil || !strings.Contains(err.Error(), "outside the repository") {
			t.Errorf("write %s: err = %v, want a refusal", rel, err)
		}
		if err := Check(root, rel); err == nil {
			t.Errorf("check %s: want a refusal", rel)
		}
	}
	if b, _ := os.ReadFile(outsideFile); string(b) != "keep: me\n" {
		t.Fatalf("the file outside the repository changed: %q", b)
	}
	// Writes keep an existing file's mode; new files get 0644.
	if err := WriteFile(root, "app.yaml", []byte("a: 2\n")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(root, "app.yaml")); st.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want 0640 kept", st.Mode().Perm())
	}
	if err := WriteFile(root, "new/patch.yaml", []byte("x: 1\n")); err == nil {
		t.Error("a missing parent directory is an error (patchers never create directories)")
	}
	if err := WriteFile(root, "patch.yaml", []byte("x: 1\n")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(root, "patch.yaml")); st.Mode().Perm() != 0o644 {
		t.Errorf("new file mode = %v, want 0644", st.Mode().Perm())
	}
	if ok, err := Exists(root, "patch.yaml"); !ok || err != nil {
		t.Errorf("exists = %v, %v", ok, err)
	}
	if ok, err := Exists(root, "nope.yaml"); ok || err != nil {
		t.Errorf("missing: exists = %v, %v", ok, err)
	}
	if err := Check(root, "app.yaml"); err != nil {
		t.Errorf("check inside: %v", err)
	}
	if err := Check(root, "not-yet.yaml"); err != nil {
		t.Errorf("a file that does not exist yet is fine if its directory is inside: %v", err)
	}
}

func TestIsSymlink(t *testing.T) {
	root, _ := layout(t)
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range entries {
		got[e.Name()] = IsSymlink(e)
	}
	if got["app.yaml"] || !got["inside.yaml"] || !got["out.yaml"] || !got["outdir"] {
		t.Errorf("IsSymlink = %v", got)
	}
}

// CheckTree refuses a directory holding any symlink that leads outside it; links inside it and
// dangling links are fine.
func TestCheckTree(t *testing.T) {
	root, _ := layout(t) // has inside.yaml (ok), out.yaml and outdir (escape)
	if err := CheckTree(root); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("err = %v, want a refusal naming the link", err)
	}
	clean := t.TempDir()
	if err := os.MkdirAll(filepath.Join(clean, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clean, "values.yaml"), []byte("a: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../values.yaml", filepath.Join(clean, "templates", "v.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.yaml", filepath.Join(clean, "dangling.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := CheckTree(clean); err != nil {
		t.Errorf("links that stay inside (or dangle) are fine: %v", err)
	}
}

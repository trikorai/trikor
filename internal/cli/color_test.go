package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestColorDiff(t *testing.T) {
	in := "diff --git a/x.yaml b/x.yaml\nindex 1..2 100644\n--- a/x.yaml\n+++ b/x.yaml\n@@ -1,3 +1,3 @@ spec:\n   resources:\n-    cpu: 200m\n+    cpu: 100m\n"
	got := colorDiff(in)
	for _, want := range []string{
		"\x1b[1mdiff --git a/x.yaml b/x.yaml\x1b[0m\n",
		"\x1b[1m--- a/x.yaml\x1b[0m\n", "\x1b[1m+++ b/x.yaml\x1b[0m\n",
		"\x1b[36m@@ -1,3 +1,3 @@ spec:\x1b[0m\n",
		"   resources:\n",
		"\x1b[31m-    cpu: 200m\x1b[0m\n", "\x1b[32m+    cpu: 100m\x1b[0m\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%q", want, got)
		}
	}
	if strip := ansi.ReplaceAllString(got, ""); strip != in {
		t.Errorf("colors must only wrap lines, not change them:\n%q\nwant\n%q", strip, in)
	}
}

func TestUseColor(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	if useColor(&bytes.Buffer{}) {
		t.Error("a buffer (pipe, file, test) is never colored")
	}
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if useColor(f) {
		t.Error("a regular file is not a terminal")
	}
	// A terminal is colored unless NO_COLOR or TERM=dumb says otherwise (checked via isTerminal).
	if !colorAllowed() {
		t.Error("color allowed by default")
	}
	t.Setenv("NO_COLOR", "1")
	if colorAllowed() {
		t.Error("NO_COLOR must turn color off (no-color.org)")
	}
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	if colorAllowed() {
		t.Error("TERM=dumb must turn color off")
	}
}

package difflines

import (
	"slices"
	"testing"
)

func TestBlocks(t *testing.T) {
	// Two separate changes; positions are on the old side (Old) or the new side (New).
	d := "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -3,4 +3,5 @@ kind: Deployment\n   name: api\n-    cpu: 1000m\n-    memory: 2Gi\n+    cpu: 500m\n+    memory: 1Gi\n   name: web\n+    extra: 1\n"
	old := Blocks(d, Old)
	want := []Block{
		{Pos: 4, Removed: []string{"    cpu: 1000m", "    memory: 2Gi"}, Added: []string{"    cpu: 500m", "    memory: 1Gi"}},
		{Pos: 7, Added: []string{"    extra: 1"}},
	}
	if len(old) != 2 || !equalBlock(old[0], want[0]) || !equalBlock(old[1], want[1]) {
		t.Fatalf("old-side blocks = %+v", old)
	}
	if nw := Blocks(d, New); nw[0].Pos != 4 || nw[1].Pos != 7 {
		t.Errorf("new-side positions = %d, %d", nw[0].Pos, nw[1].Pos)
	}
}

func TestUndoes(t *testing.T) {
	orig := []Block{
		{Pos: 10, Removed: []string{"  cpu: 1000m"}, Added: []string{"  cpu: 500m"}},    // checkout
		{Pos: 30, Removed: []string{"  cpu: 1000m"}, Added: []string{"  cpu: 500m"}},    // frontend
		{Pos: 12, Removed: []string{"  memory: 2Gi"}, Added: []string{"  memory: 1Gi"}}, // checkout limit
	}
	ok := []Block{{Pos: 30, Removed: []string{"  cpu: 500m"}, Added: []string{"  cpu: 1000m"}}}
	if !Undoes(ok, orig) {
		t.Error("undoing one of the original blocks must pass")
	}
	for name, rb := range map[string][]Block{
		"same text, another workload's position": {{Pos: 20, Removed: []string{"  cpu: 500m"}, Added: []string{"  cpu: 1000m"}}},
		"a different restored value":             {{Pos: 30, Removed: []string{"  cpu: 500m"}, Added: []string{"  cpu: 2000m"}}},
		"moved to another field (indentation)":   {{Pos: 12, Removed: []string{"  memory: 1Gi"}, Added: []string{"    memory: 2Gi"}}},
		"nothing undone":                         nil,
	} {
		if Undoes(rb, orig) {
			t.Errorf("%s: must not pass", name)
		}
	}
}

func equalBlock(a, b Block) bool {
	return a.Pos == b.Pos && slices.Equal(a.Removed, b.Removed) && slices.Equal(a.Added, b.Added)
}

// Blocks never panics and never yields a negative position, whatever the diff text.
func FuzzBlocks(f *testing.F) {
	for _, s := range []string{"@@ -1 +1 @@\n-a\n+b\n", "@@ -x +y @@\n-a", "@@\n+", "--- a\n+++ b\n@@ -3,4 +3,5 @@ h\n a\n-b\n+c\n d\n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, d string) {
		for _, side := range []Side{Old, New} {
			for _, b := range Blocks(d, side) {
				if b.Pos < 0 {
					t.Fatalf("negative position %d in %q", b.Pos, d)
				}
			}
		}
	})
}

package difflines

import (
	"slices"
	"testing"
)

func TestChanged(t *testing.T) {
	d := "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1,2 +1,2 @@\n   name: app\n-  cpu: 500m\n+  cpu: 250m\n"
	r, a := Changed(d)
	if !slices.Equal(r, []string{"cpu: 500m"}) || !slices.Equal(a, []string{"cpu: 250m"}) {
		t.Errorf("Changed = %v %v", r, a)
	}
}

func TestWithin(t *testing.T) {
	for _, tt := range []struct {
		sub, of []string
		want    bool
	}{
		{[]string{"a"}, []string{"a", "b"}, true},
		{[]string{"a", "a"}, []string{"a", "b"}, false}, // repeats count
		{[]string{"c"}, []string{"a"}, false},
		{nil, []string{"a"}, true},
	} {
		if got := Within(tt.sub, tt.of); got != tt.want {
			t.Errorf("Within(%v, %v) = %v", tt.sub, tt.of, got)
		}
	}
}

package repourl

import "testing"

func TestSame(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"https://github.com/acme/gitops.git", "git@github.com:acme/gitops.git", true},
		{"https://GitHub.com/acme/gitops/", "ssh://git@github.com/acme/gitops", true},
		{"https://github.com/acme/gitops", "https://github.com/acme/other", false},
		{"", "", false},
	}
	for _, tt := range tests {
		if got := Same(tt.a, tt.b); got != tt.want {
			t.Errorf("Same(%q, %q) = %v", tt.a, tt.b, got)
		}
	}
}

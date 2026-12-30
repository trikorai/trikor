// Package difflines reads the changed lines of a unified diff. It imports nothing internal.
package difflines

import "strings"

// Changed returns a unified diff's removed and added lines, trimmed, without file headers.
func Changed(diff string) (removed, added []string) {
	for l := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "---") || strings.HasPrefix(l, "+++"):
		case strings.HasPrefix(l, "-"):
			removed = append(removed, strings.TrimSpace(l[1:]))
		case strings.HasPrefix(l, "+"):
			added = append(added, strings.TrimSpace(l[1:]))
		}
	}
	return removed, added
}

// Within reports whether every line of sub occurs in of, counting repeats (a multiset subset).
func Within(sub, of []string) bool {
	n := map[string]int{}
	for _, l := range of {
		n[l]++
	}
	for _, l := range sub {
		if n[l] == 0 {
			return false
		}
		n[l]--
	}
	return true
}

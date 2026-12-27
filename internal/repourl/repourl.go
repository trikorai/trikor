// Package repourl compares Git repository URLs. It imports nothing internal, so every locator
// can use it without depending on another locator.
package repourl

import "strings"

// Same compares Git URLs ignoring scheme, user, ".git", and trailing slashes:
// "git@github.com:org/repo.git" == "https://github.com/org/repo".
func Same(a, b string) bool { return normalize(a) == normalize(b) && normalize(a) != "" }

func normalize(u string) string {
	u = strings.TrimSpace(strings.ToLower(u))
	for _, p := range []string{"https://", "http://", "ssh://", "git://"} {
		u = strings.TrimPrefix(u, p)
	}
	if at := strings.Index(u, "@"); at >= 0 {
		u = u[at+1:]
	}
	u = strings.Replace(u, ":", "/", 1)
	u = strings.TrimSuffix(strings.TrimSuffix(u, "/"), ".git")
	return u
}

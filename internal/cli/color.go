package cli

import (
	"io"
	"os"
	"regexp"
	"strings"
)

// ANSI styles for diffs, as `git diff --color` uses them.
const (
	ansiBold  = "\x1b[1m"
	ansiRed   = "\x1b[31m"
	ansiGreen = "\x1b[32m"
	ansiCyan  = "\x1b[36m"
	ansiReset = "\x1b[0m"
)

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

// useColor: color only on a terminal, and only when NO_COLOR and TERM=dumb allow it. Pipes,
// files and CI logs stay plain text.
func useColor(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && isTerminal(f) && colorAllowed()
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// colorAllowed follows no-color.org and TERM=dumb.
func colorAllowed() bool {
	return os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

// colorDiff colors a unified diff line by line: headers bold, hunks cyan, removals red,
// additions green. The text itself is unchanged.
func colorDiff(diff string) string {
	lines := strings.SplitAfter(diff, "\n")
	var b strings.Builder
	for _, l := range lines {
		body := strings.TrimSuffix(l, "\n")
		nl := l[len(body):]
		style := ""
		switch {
		case body == "":
		case strings.HasPrefix(body, "diff --git"), strings.HasPrefix(body, "index "),
			strings.HasPrefix(body, "--- "), strings.HasPrefix(body, "+++ "):
			style = ansiBold
		case strings.HasPrefix(body, "@@"):
			style = ansiCyan
		case strings.HasPrefix(body, "-"):
			style = ansiRed
		case strings.HasPrefix(body, "+"):
			style = ansiGreen
		}
		if style == "" {
			b.WriteString(l)
			continue
		}
		b.WriteString(style + body + ansiReset + nl)
	}
	return b.String()
}

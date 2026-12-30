// Package difflines reads the changes of a unified diff as positioned blocks. It imports nothing
// internal.
package difflines

import (
	"slices"
	"strconv"
	"strings"
)

// Side picks which file a block's position refers to: the diff's old (-) or new (+) side.
type Side int

// The two sides of a diff.
const (
	Old Side = iota
	New
)

// Block is one run of changed lines: at line Pos (1-based, on the chosen side), Removed lines
// were replaced by Added. Text keeps its indentation (it places the line in the YAML); trailing
// whitespace is dropped.
type Block struct {
	Pos            int
	Removed, Added []string
}

// Blocks returns the diff's change blocks, positioned on side.
func Blocks(diff string, side Side) []Block {
	var out []Block
	var cur *Block
	oldN, newN, inHunk := 0, 0, false
	flush := func() {
		if cur != nil {
			out = append(out, *cur)
			cur = nil
		}
	}
	start := func() {
		if cur == nil {
			pos := oldN
			if side == New {
				pos = newN
			}
			cur = &Block{Pos: pos}
		}
	}
	for l := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "@@"):
			flush()
			oldN, newN, inHunk = hunkStart(l)
		case !inHunk || strings.HasPrefix(l, `\`):
		case strings.HasPrefix(l, "-"):
			start()
			cur.Removed = append(cur.Removed, strings.TrimRight(l[1:], " \t\r"))
			oldN++
		case strings.HasPrefix(l, "+"):
			start()
			cur.Added = append(cur.Added, strings.TrimRight(l[1:], " \t\r"))
			newN++
		case strings.HasPrefix(l, " ") || l == "":
			flush()
			oldN++
			newN++
		default: // the next file's header
			flush()
			inHunk = false
		}
	}
	flush()
	return out
}

// hunkStart parses "@@ -a[,b] +c[,d] @@" into the first old and new line numbers.
func hunkStart(h string) (oldN, newN int, ok bool) {
	f := strings.Fields(h)
	if len(f) < 3 || f[0] != "@@" || !strings.HasPrefix(f[1], "-") || !strings.HasPrefix(f[2], "+") {
		return 0, 0, false
	}
	num := func(s string) (int, bool) {
		s, _, _ = strings.Cut(s[1:], ",")
		n, err := strconv.Atoi(s)
		return n, err == nil && n >= 0
	}
	o, okO := num(f[1])
	n, okN := num(f[2])
	return o, n, okO && okN
}

// Undoes reports whether every block of undo (positioned on the old side, i.e. the current file)
// exactly reverses a block of orig (positioned on its new side, the same file): same line, the
// lines orig added removed, the lines orig removed restored. Position and indentation pin each
// value to its workload, container and field.
func Undoes(undo, orig []Block) bool {
	if len(undo) == 0 {
		return false
	}
	for _, u := range undo {
		if !slices.ContainsFunc(orig, func(o Block) bool {
			return o.Pos == u.Pos && slices.Equal(o.Added, u.Removed) && slices.Equal(o.Removed, u.Added)
		}) {
			return false
		}
	}
	return true
}

// Package yamledit makes minimal, text-level edits to `resources` blocks in YAML.
// It parses with kyaml only to find line/column positions, then splices the original
// bytes, so comments, key order, quoting, and indentation are untouched (CLAUDE.md rule 5).
package yamledit

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/quantity"
)

// ErrUnsupported marks YAML shapes this editor deliberately does not handle (e.g. flow style).
var ErrUnsupported = errors.New("unsupported yaml shape")

// ErrNoResources means a container has no resources key (one may be inserted).
var ErrNoResources = errors.New("container has no resources block")

// ErrPathNotFound means a values path is not in the file at all (it may be inserted).
var ErrPathNotFound = errors.New("values path not present")

// ParseDocs decodes every document in src, keeping line/column positions.
func ParseDocs(src []byte) ([]*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(src))
	var docs []*yaml.Node
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("parse yaml: %w", err)
		}
		docs = append(docs, &n)
	}
}

// Lookup returns the value node for key in a mapping node, or nil.
func Lookup(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// LookupPath follows dot-separated mapping keys ("api.resources") from root.
func LookupPath(root *yaml.Node, path string) *yaml.Node {
	n := docRoot(root)
	for _, k := range strings.Split(path, ".") {
		n = Lookup(n, k)
	}
	return n
}

// PathNode finds path in a multi-document file: in the first document when it is there (a plain
// values file), otherwise in the one later document that has it (a Flux HelmRelease file whose
// first document is, say, its OCIRepository). Several later documents are ambiguous.
func PathNode(docs []*yaml.Node, path string) (*yaml.Node, error) {
	if len(docs) == 0 {
		return nil, errors.New("file is empty")
	}
	if n := LookupPath(docs[0], path); n != nil {
		return n, nil
	}
	var found *yaml.Node
	for _, d := range docs[1:] {
		if n := LookupPath(d, path); n != nil {
			if found != nil {
				return nil, fmt.Errorf("path %q is set in several documents: %w", path, ErrUnsupported)
			}
			found = n
		}
	}
	if found == nil {
		return nil, fmt.Errorf("values path %q: %w", path, ErrPathNotFound)
	}
	return found, nil
}

// docRoot unwraps a DocumentNode.
func docRoot(n *yaml.Node) *yaml.Node {
	if n != nil && n.Kind == yaml.DocumentNode && len(n.Content) == 1 {
		return n.Content[0]
	}
	return n
}

// WorkloadContainerResources finds spec.template.spec.containers[name].resources in the
// document matching kind/name (and namespace, when the document sets one).
func WorkloadContainerResources(docs []*yaml.Node, kind, name, namespace, container string) (*yaml.Node, error) {
	for _, d := range docs {
		if !MatchesWorkload(d, kind, name, namespace) {
			continue
		}
		res := ContainerResources(docRoot(d), container)
		if res == nil {
			return nil, fmt.Errorf("container %q in %s/%s: %w: %w", container, kind, name, ErrNoResources, ErrUnsupported)
		}
		return res, nil
	}
	return nil, fmt.Errorf("%s %s not found", kind, name)
}

// ContainerResources returns spec.template.spec.containers[name=container].resources under obj.
func ContainerResources(obj *yaml.Node, container string) *yaml.Node {
	cs := Lookup(Lookup(Lookup(Lookup(obj, "spec"), "template"), "spec"), "containers")
	if cs == nil || cs.Kind != yaml.SequenceNode {
		return nil
	}
	for _, c := range cs.Content {
		if n := Lookup(c, "name"); n != nil && n.Value == container {
			return Lookup(c, "resources")
		}
	}
	return nil
}

// MatchesWorkload reports whether a document is the given workload. A document without a
// namespace matches any namespace (it is set by kustomize/argocd at deploy time).
func MatchesWorkload(doc *yaml.Node, kind, name, namespace string) bool {
	root := docRoot(doc)
	if v := Lookup(root, "kind"); v == nil || v.Value != kind {
		return false
	}
	meta := Lookup(root, "metadata")
	if v := Lookup(meta, "name"); v == nil || v.Value != name {
		return false
	}
	ns := Lookup(meta, "namespace")
	return ns == nil || ns.Value == "" || namespace == "" || ns.Value == namespace
}

// FormatCPU renders millicores the way Kubernetes does: "2" for whole cores, else "250m".
func FormatCPU(m int64) string {
	if m%1000 == 0 {
		return strconv.FormatInt(m/1000, 10)
	}
	return strconv.FormatInt(m, 10) + "m"
}

// FormatMem renders bytes as Gi, Mi, or plain bytes, whichever is exact.
func FormatMem(b int64) string {
	switch {
	case b%(1<<30) == 0:
		return strconv.FormatInt(b>>30, 10) + "Gi"
	case b%(1<<20) == 0:
		return strconv.FormatInt(b>>20, 10) + "Mi"
	default:
		return strconv.FormatInt(b, 10)
	}
}

// field is one resource value inside a resources block.
type field struct {
	group, key string // e.g. "requests", "cpu"
	cur, prop  int64
	format     func(int64) string
}

func fields(cur, prop domain.Resources) []field {
	return []field{
		{"requests", "cpu", cur.CPURequestMilli, prop.CPURequestMilli, FormatCPU},
		{"requests", "memory", cur.MemRequestBytes, prop.MemRequestBytes, FormatMem},
		{"limits", "cpu", cur.CPULimitMilli, prop.CPULimitMilli, FormatCPU},
		{"limits", "memory", cur.MemLimitBytes, prop.MemLimitBytes, FormatMem},
	}
}

// edit replaces src[start:end] with text.
type edit struct {
	start, end int
	text       string
}

// changeExisting replaces or deletes the keys that exist; keys to add are returned per group.
func changeExisting(src []byte, lines []int, res *yaml.Node, cur, prop domain.Resources) ([]edit, map[string][]field, error) {
	var edits []edit
	pending := map[string][]field{} // group → keys to insert
	for _, f := range fields(cur, prop) {
		if f.cur == f.prop {
			continue
		}
		group := Lookup(res, f.group)
		val := Lookup(group, f.key)
		switch {
		case val != nil && f.prop != 0:
			text := f.format(f.prop)
			if f.key == "cpu" && strings.HasSuffix(val.Value, "m") {
				text = strconv.FormatInt(f.prop, 10) + "m" // keep the file's millicore style
			}
			e, err := replaceScalar(src, lines, val, text)
			if err != nil {
				return nil, nil, err
			}
			edits = append(edits, e)
		case val != nil && f.prop == 0:
			e, err := deleteKey(src, lines, group, f.key)
			if err != nil {
				return nil, nil, err
			}
			edits = append(edits, e)
		case val == nil && f.prop != 0:
			pending[f.group] = append(pending[f.group], f)
		}
	}
	return edits, pending, nil
}

// insertPending builds the inserts for the keys to add (and a final line ending when the file
// has none). Keys for an existing group go before a new group: when the existing group is the
// last one, both inserts land at the same offset and apply keeps this order.
func insertPending(src []byte, res *yaml.Node, pending map[string][]field) ([]edit, error) {
	groups := []string{"requests", "limits"}
	slices.SortStableFunc(groups, func(a, b string) int {
		return boolRank(Lookup(res, b) != nil) - boolRank(Lookup(res, a) != nil)
	})
	var inserts []edit
	needEOL := false
	for _, group := range groups {
		fs := pending[group]
		if len(fs) == 0 {
			continue
		}
		e, nl, err := insertKeys(src, res, group, fs)
		if err != nil {
			return nil, err
		}
		needEOL = needEOL || nl
		inserts = append(inserts, e)
	}
	if !needEOL {
		return inserts, nil
	}
	// The file's last line has no line ending: add one, once, before the inserts.
	if endsInBlockScalar(src) {
		return nil, fmt.Errorf("file ends in a block scalar without a newline (adding one would change its value): %w", ErrUnsupported)
	}
	return append([]edit{{len(src), len(src), EOL(src)}}, inserts...), nil
}

// SetResources edits the resources mapping node res (found in src) from cur to prop.
// Only changed values are touched. Zero in prop means "remove the key".
func SetResources(src []byte, res *yaml.Node, cur, prop domain.Resources) ([]byte, error) {
	if res == nil || res.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("resources is not a mapping: %w", ErrUnsupported)
	}
	if err := CheckLineBreaks(src); err != nil {
		return nil, err
	}
	if err := checkNotAliased(src, res); err != nil {
		return nil, err
	}
	lines := lineOffsets(src)
	edits, pending, err := changeExisting(src, lines, res, cur, prop)
	if err != nil {
		return nil, err
	}
	inserts, err := insertPending(src, res, pending)
	if err != nil {
		return nil, err
	}
	edits = append(edits, inserts...)

	edits = append(edits, emptiedGroups(src, lines, res, cur, prop, pending)...)
	out, err := apply(src, edits)
	if err != nil {
		return nil, err
	}
	if err := verify(src, out, res, cur, prop); err != nil {
		return nil, err
	}
	return out, nil
}

// emptiedGroups removes a `limits:`/`requests:` line whose every key is being deleted.
func emptiedGroups(src []byte, lines []int, res *yaml.Node, cur, prop domain.Resources, pending map[string][]field) []edit {
	var out []edit
	for _, group := range []string{"requests", "limits"} {
		if len(pending[group]) > 0 {
			continue
		}
		g := Lookup(res, group)
		if g == nil || g.Kind != yaml.MappingNode || g.Style&yaml.FlowStyle != 0 {
			continue
		}
		remaining := 0
		for i := 0; i+1 < len(g.Content); i += 2 {
			keep := true
			for _, f := range fields(cur, prop) {
				if f.group == group && f.key == g.Content[i].Value && f.prop == 0 && f.cur != 0 {
					keep = false
				}
			}
			if keep {
				remaining++
			}
		}
		if remaining == 0 {
			key := keyNode(res, group)
			start := lines[key.Line-1]
			out = append(out, edit{start, lineEnd(src, start), ""})
		}
	}
	return out
}

func replaceScalar(src []byte, lines []int, val *yaml.Node, text string) (edit, error) {
	if val.Kind != yaml.ScalarNode {
		return edit{}, fmt.Errorf("value at line %d is not a scalar: %w", val.Line, ErrUnsupported)
	}
	start := offset(src, lines, val.Line, val.Column)
	end := lineEnd(src, start)
	switch val.Style {
	case yaml.DoubleQuotedStyle, yaml.SingleQuotedStyle:
		q := src[start]
		if q != '"' && q != '\'' {
			return edit{}, fmt.Errorf("unexpected quoted scalar layout at line %d: %w", val.Line, ErrUnsupported)
		}
		closing := bytes.IndexByte(src[start+1:end], q)
		if closing < 0 {
			return edit{}, fmt.Errorf("multi-line quoted scalar at line %d: %w", val.Line, ErrUnsupported)
		}
		return edit{start, start + closing + 2, string(q) + text + string(q)}, nil
	case 0:
		if start+len(val.Value) > end || string(src[start:start+len(val.Value)]) != val.Value {
			return edit{}, fmt.Errorf("unexpected scalar layout at line %d: %w", val.Line, ErrUnsupported)
		}
		return edit{start, start + len(val.Value), text}, nil
	default:
		return edit{}, fmt.Errorf("scalar style at line %d: %w", val.Line, ErrUnsupported)
	}
}

// deleteKey removes a `key: value` line from a block mapping.
func deleteKey(src []byte, lines []int, m *yaml.Node, key string) (edit, error) {
	if m.Style&yaml.FlowStyle != 0 {
		return edit{}, fmt.Errorf("remove %s from flow mapping at line %d: %w", key, m.Line, ErrUnsupported)
	}
	k := keyNode(m, key)
	v := Lookup(m, key)
	if v.Line != k.Line {
		return edit{}, fmt.Errorf("multi-line value for %s at line %d: %w", key, k.Line, ErrUnsupported)
	}
	start := lines[k.Line-1]
	return edit{start, lineEnd(src, start), ""}, nil
}

// insertKeys adds keys to group (creating the group under res if missing), after the
// group's last line, matching the existing indentation.
func insertKeys(src []byte, res *yaml.Node, group string, fs []field) (e edit, needEOL bool, err error) {
	if res.Style&yaml.FlowStyle != 0 {
		return edit{}, false, fmt.Errorf("insert into flow mapping at line %d: %w", res.Line, ErrUnsupported)
	}
	if len(res.Content) == 0 {
		return edit{}, false, fmt.Errorf("empty resources block at line %d: %w", res.Line, ErrUnsupported)
	}
	resIndent := res.Content[0].Column - 1
	step := 2
	eol := EOL(src)
	g := Lookup(res, group)
	var b strings.Builder
	block := res.Content[0] // first key of the block the new lines go after
	if g == nil {
		b.WriteString(strings.Repeat(" ", resIndent) + group + ":" + eol)
		for _, f := range fs {
			fmt.Fprintf(&b, "%s%s: %s%s", strings.Repeat(" ", resIndent+step), f.key, f.format(f.prop), eol)
		}
	} else {
		if g.Kind != yaml.MappingNode || g.Style&yaml.FlowStyle != 0 || len(g.Content) == 0 {
			return edit{}, false, fmt.Errorf("insert into %s at line %d: %w", group, g.Line, ErrUnsupported)
		}
		block = g.Content[0]
		for _, f := range fs {
			fmt.Fprintf(&b, "%s%s: %s%s", strings.Repeat(" ", block.Column-1), f.key, f.format(f.prop), eol)
		}
	}
	pos, needEOL := AfterBlock(src, block.Line, block.Column-1, false)
	return edit{pos, pos, b.String()}, needEOL, nil
}

// endsInBlockScalar reports whether the last node in src is a `|` or `>` scalar, whose value
// depends on whether the file ends with a line break.
func endsInBlockScalar(src []byte) bool {
	docs, err := ParseDocs(src)
	if err != nil || len(docs) == 0 {
		return false
	}
	n := docs[len(docs)-1]
	for len(n.Content) > 0 {
		n = n.Content[len(n.Content)-1]
	}
	return n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// CheckLineBreaks refuses line breaks other than "\n" and "\r\n". YAML also breaks lines on a
// bare "\r", NEL, LS and PS; node line numbers would then disagree with this package's offsets.
func CheckLineBreaks(src []byte) error {
	for i, c := range src {
		if c == '\r' && (i+1 == len(src) || src[i+1] != '\n') {
			return fmt.Errorf("bare carriage-return line breaks: %w", ErrUnsupported)
		}
	}
	if bytes.ContainsAny(src, "\u0085\u2028\u2029") {
		return fmt.Errorf("unicode line separators (NEL/LS/PS): %w", ErrUnsupported)
	}
	return nil
}

// EOL returns the file's line ending: "\r\n" if its first line ends that way, else "\n".
func EOL(src []byte) string {
	if i := bytes.IndexByte(src, '\n'); i > 0 && src[i-1] == '\r' {
		return "\r\n"
	}
	return "\n"
}

// AfterBlock returns the byte offset just past the last line of the block that starts on
// line (1-based) and whose lines are indented at least indent columns. With seq, lines at
// exactly indent that start with "- " also belong to it (a list written at its key's
// indentation). It reads the text, not the node tree, so block scalars (`|`, `>`) are
// covered to their last line. needEOL is true when that last line has no line ending.
func AfterBlock(src []byte, line, indent int, seq bool) (pos int, needEOL bool) {
	lines := lineOffsets(src)
	last := blockEndLine(src, lines, line, indent, seq)
	if last < len(lines) {
		return lines[last], false
	}
	return len(src), len(src) > 0 && src[len(src)-1] != '\n'
}

// blockEndLine returns the 1-based last significant line of the block starting at line.
// Blank lines and comments at or left of indent never end a block; trailing ones stay outside it.
func blockEndLine(src []byte, lines []int, line, indent int, seq bool) int {
	last := line
	for l := line + 1; l <= len(lines); l++ {
		start := lines[l-1]
		text := strings.TrimRight(string(src[start:lineEnd(src, start)]), "\r\n")
		trimmed := strings.TrimLeft(text, " ")
		ind := len(text) - len(trimmed)
		switch {
		case strings.TrimSpace(trimmed) == "":
			continue
		case ind == 0 && isDocMarker(trimmed):
			return last // `---` / `...` end the document and every block in it
		case ind > indent || (ind == indent && !seq && !strings.HasPrefix(trimmed, "#")):
			last = l // deeper "#" lines count: they may be block-scalar content
		case ind == indent && (strings.HasPrefix(trimmed, "- ") || trimmed == "-"):
			last = l
		case strings.HasPrefix(trimmed, "#"):
			continue // a comment never ends a block, wherever it is indented
		default:
			return last
		}
	}
	return last
}

func isDocMarker(line string) bool {
	for _, m := range []string{"---", "..."} {
		if line == m || strings.HasPrefix(line, m+" ") || strings.HasPrefix(line, m+"\t") {
			return true
		}
	}
	return false
}

// offset converts a yaml line/column (1-based; column counts characters, not bytes) to a byte offset.
func offset(src []byte, lines []int, line, col int) int {
	start := lines[line-1]
	end := lineEnd(src, start)
	n := 0
	for i := range string(src[start:end]) { // i = byte index of each rune
		if n == col-1 {
			return start + i
		}
		n++
	}
	return end
}

// checkNotAliased refuses to edit res when an alias anywhere in src points at res, at a node
// inside it, or at one of its ancestors: the edit would also change every place that alias is used.
func checkNotAliased(src []byte, res *yaml.Node) error {
	docs, err := ParseDocs(src)
	if err != nil {
		return err
	}
	targets := map[*yaml.Node]bool{}
	var collect func(n *yaml.Node)
	collect = func(n *yaml.Node) {
		if n.Kind == yaml.AliasNode && n.Alias != nil {
			targets[n.Alias] = true
		}
		for _, c := range n.Content {
			collect(c)
		}
	}
	for _, d := range docs {
		collect(d)
	}
	if len(targets) == 0 {
		return nil
	}
	var find func(n *yaml.Node, path []*yaml.Node) []*yaml.Node
	find = func(n *yaml.Node, path []*yaml.Node) []*yaml.Node {
		path = append(path, n)
		if n.Kind == yaml.MappingNode && n.Line == res.Line && n.Column == res.Column {
			return path
		}
		for _, c := range n.Content {
			if p := find(c, path); p != nil {
				return p
			}
		}
		return nil
	}
	for _, d := range docs {
		path := find(d, nil)
		if path == nil {
			continue
		}
		shared := false
		for _, n := range path { // res and its ancestors
			shared = shared || targets[n]
		}
		collect = func(n *yaml.Node) { // res's descendants
			shared = shared || targets[n]
			for _, c := range n.Content {
				collect(c)
			}
		}
		collect(path[len(path)-1])
		if shared {
			return fmt.Errorf("resources at line %d are shared through a YAML anchor/alias: %w", res.Line, ErrUnsupported)
		}
	}
	return nil
}

func keyNode(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i]
		}
	}
	return nil
}

func lineOffsets(src []byte) []int {
	offs := []int{0}
	for i, c := range src {
		if c == '\n' && i+1 < len(src) {
			offs = append(offs, i+1)
		}
	}
	return offs
}

// lineEnd returns the offset just past the newline of the line containing pos.
func lineEnd(src []byte, pos int) int {
	if i := bytes.IndexByte(src[pos:], '\n'); i >= 0 {
		return pos + i + 1
	}
	return len(src)
}

// apply splices edits from the end of src backwards. Edits at the same offset (two inserts)
// keep their order in the output: the later one is applied first, so it ends up after.
func apply(src []byte, edits []edit) ([]byte, error) {
	edits = slices.Clone(edits)
	slices.Reverse(edits)
	slices.SortStableFunc(edits, func(a, b edit) int { return b.start - a.start })
	out := slices.Clone(src)
	prev := len(src) + 1
	for _, e := range edits {
		if e.end > prev {
			return nil, fmt.Errorf("overlapping edits at offset %d: %w", e.start, ErrUnsupported)
		}
		out = slices.Concat(out[:e.start], []byte(e.text), out[e.end:])
		prev = e.start
	}
	return out, nil
}

// verify re-reads the edited text and refuses (ErrUnsupported) unless it differs from src only in
// res's cpu/memory requests/limits, and each value the edit meant to change (cur != prop) now
// equals prop. It turns any YAML layout the text splicing gets wrong (found by fuzzing:
// multi-line quoted scalars, odd comment placement, ...) into a refusal instead of a bad file.
func verify(src, out []byte, res *yaml.Node, cur, prop domain.Resources) error {
	docIdx, path := pathTo(src, res)
	if docIdx < 0 {
		return fmt.Errorf("cannot find the resources block again to verify the edit: %w", ErrUnsupported)
	}
	before, err := decodeDocs(src)
	if err != nil {
		return fmt.Errorf("source does not decode (%v): %w", err, ErrUnsupported)
	}
	after, err := decodeDocs(out)
	if err != nil {
		return fmt.Errorf("edited YAML would not parse (%v): %w", err, ErrUnsupported)
	}
	if len(before) != len(after) || docIdx >= len(after) {
		return fmt.Errorf("edit would change the document count: %w", ErrUnsupported)
	}
	was := takeTargets(before[docIdx], path)
	got := takeTargets(after[docIdx], path)
	if !reflect.DeepEqual(before, after) {
		return fmt.Errorf("edit would change more than the target values at line %d (unusual YAML layout): %w", res.Line, ErrUnsupported)
	}
	want := was
	for _, f := range []struct {
		dst           *int64
		cur, proposed int64
	}{
		{&want.CPURequestMilli, cur.CPURequestMilli, prop.CPURequestMilli},
		{&want.MemRequestBytes, cur.MemRequestBytes, prop.MemRequestBytes},
		{&want.CPULimitMilli, cur.CPULimitMilli, prop.CPULimitMilli},
		{&want.MemLimitBytes, cur.MemLimitBytes, prop.MemLimitBytes},
	} {
		if f.cur != f.proposed {
			*f.dst = f.proposed
		}
	}
	if got != want {
		return fmt.Errorf("edit at line %d produced %+v, want %+v: %w", res.Line, got, want, ErrUnsupported)
	}
	return nil
}

// pathTo finds res (a mapping at res's line/column) in a fresh parse of src and returns its
// document index and the key/index path to it; -1 when not found.
func pathTo(src []byte, res *yaml.Node) (int, []any) {
	docs, err := ParseDocs(src)
	if err != nil {
		return -1, nil
	}
	var walk func(n *yaml.Node, path []any) ([]any, bool)
	walk = func(n *yaml.Node, path []any) ([]any, bool) {
		if n.Kind == yaml.MappingNode && n.Line == res.Line && n.Column == res.Column {
			return path, true
		}
		switch n.Kind {
		case yaml.DocumentNode:
			for _, c := range n.Content {
				if p, ok := walk(c, path); ok {
					return p, true
				}
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				if p, ok := walk(n.Content[i+1], append(slices.Clone(path), nodeKey(n.Content[i]))); ok {
					return p, true
				}
			}
		case yaml.SequenceNode:
			for i, c := range n.Content {
				if p, ok := walk(c, append(slices.Clone(path), i)); ok {
					return p, true
				}
			}
		}
		return nil, false
	}
	for i, d := range docs {
		if p, ok := walk(d, nil); ok {
			return i, p
		}
	}
	return -1, nil
}

func decodeDocs(src []byte) ([]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(src))
	var out []any
	for {
		var v any
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, stringKeys(v))
	}
}

// stringKeys turns map[any]any (maps with keys like `0:`) into map[string]any, recursively,
// so pathTo's string keys index them.
// keyString names a decoded map key. Non-string keys carry their type, so keys that print
// alike (int 0 from `000`, float 0 from `.00`) stay distinct.
func keyString(k any) string {
	if s, ok := k.(string); ok {
		return s
	}
	return fmt.Sprintf("\x00%T:%v", k, k)
}

// nodeKey names a mapping key node the way stringKeys names its decoded value.
func nodeKey(n *yaml.Node) string {
	var k any
	if n.Decode(&k) != nil {
		return n.Value
	}
	return keyString(k)
}

func stringKeys(v any) any {
	switch x := v.(type) {
	case map[any]any:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[keyString(k)] = stringKeys(val)
		}
		return m
	case map[string]any:
		for k, val := range x {
			x[k] = stringKeys(val)
		}
		return x
	case []any:
		for i := range x {
			x[i] = stringKeys(x[i])
		}
		return x
	default:
		return v
	}
}

// takeTargets removes {requests,limits}.{cpu,memory} from the resources map at path in doc
// (dropping groups, and the block itself, that end up empty) and returns their values.
func takeTargets(doc any, path []any) domain.Resources {
	var got domain.Resources
	parent, key := doc, any(nil)
	node := doc
	for _, step := range path {
		parent, key = node, step
		switch s := step.(type) {
		case string:
			m, _ := node.(map[string]any)
			node = m[s]
		case int:
			l, _ := node.([]any)
			if s >= len(l) {
				return got
			}
			node = l[s]
		}
	}
	res, _ := node.(map[string]any)
	for _, f := range []struct {
		group, key string
		milli      bool
		dst        *int64
	}{
		{"requests", "cpu", true, &got.CPURequestMilli},
		{"requests", "memory", false, &got.MemRequestBytes},
		{"limits", "cpu", true, &got.CPULimitMilli},
		{"limits", "memory", false, &got.MemLimitBytes},
	} {
		g, _ := res[f.group].(map[string]any)
		v, ok := g[f.key]
		if !ok {
			continue
		}
		delete(g, f.key)
		if q, err := quantity.Parse(fmt.Sprint(v)); err == nil {
			if f.milli {
				*f.dst = q.MilliValue()
			} else {
				*f.dst = q.Value()
			}
		}
	}
	for _, g := range []string{"requests", "limits"} {
		if v, ok := res[g]; ok {
			if gm, _ := v.(map[string]any); v == nil || len(gm) == 0 {
				delete(res, g)
			}
		}
	}
	if pm, ok := parent.(map[string]any); ok && res != nil && len(res) == 0 {
		if k, isStr := key.(string); isStr {
			delete(pm, k)
		}
	}
	return got
}

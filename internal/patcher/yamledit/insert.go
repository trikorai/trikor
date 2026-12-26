package yamledit

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
)

// InsertResources adds a resources mapping holding prop's non-zero values at path (e.g.
// "api.resources") in document doc of src, creating the missing parent keys. It only adds lines
// (and turns an empty `{}` on the path into a block), appending the new keys as the last keys of
// the deepest existing mapping with the file's own indentation and line endings. Anything it
// cannot do without rewriting existing text is refused with ErrUnsupported: a scalar, null or
// sequence on the path, a non-empty flow mapping, anchors, aliases and merge keys.
func InsertResources(src []byte, doc int, path string, prop domain.Resources) ([]byte, error) {
	if err := CheckLineBreaks(src); err != nil {
		return nil, err
	}
	if !hasValues(prop) {
		return nil, errors.New("nothing to write: every proposed value is zero")
	}
	docs, err := ParseDocs(src)
	if err != nil {
		return nil, err
	}
	keys := strings.Split(path, ".")
	var root *yaml.Node
	switch {
	case doc < 0 || (doc >= len(docs) && (doc != 0 || len(docs) != 0)): // doc 0 of an empty file is fine
		return nil, fmt.Errorf("document %d not in file (%d documents)", doc, len(docs))
	case len(docs) > 0:
		root = docRoot(docs[doc])
	}
	var out []byte
	if isEmptyNode(root) {
		if len(docs) > 1 {
			return nil, fmt.Errorf("empty document %d in a multi-document file: %w", doc, ErrUnsupported)
		}
		out, err = appendText(src, len(src), chainText(keys, 0, 2, EOL(src), prop))
	} else {
		out, err = insertIntoTree(src, root, keys, detectStep(root), prop)
	}
	if err != nil {
		return nil, err
	}
	if err := verifyInsert(src, out, doc, keys, prop); err != nil {
		return nil, err
	}
	return out, nil
}

// insertIntoTree walks keys from root and inserts what is missing after the deepest mapping.
func insertIntoTree(src []byte, root *yaml.Node, keys []string, step int, prop domain.Resources) ([]byte, error) {
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("document root is not a mapping: %w", ErrUnsupported)
	}
	cur := root
	for i, k := range keys {
		if err := checkPlain(cur); err != nil {
			return nil, err
		}
		v := Lookup(cur, k)
		if v == nil {
			if cur.Style&yaml.FlowStyle != 0 {
				return nil, fmt.Errorf("insert into flow mapping at line %d: %w", cur.Line, ErrUnsupported)
			}
			return appendToMapping(src, cur, keys[i:], step, prop)
		}
		if v.Kind == yaml.AliasNode || v.Anchor != "" {
			return nil, fmt.Errorf("%s at line %d uses a YAML anchor/alias: %w", strings.Join(keys[:i+1], "."), v.Line, ErrUnsupported)
		}
		if v.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%s at line %d is not a mapping: %w", strings.Join(keys[:i+1], "."), v.Line, ErrUnsupported)
		}
		if v.Style&yaml.FlowStyle != 0 {
			if len(v.Content) > 0 {
				return nil, fmt.Errorf("%s at line %d is a non-empty flow mapping: %w", strings.Join(keys[:i+1], "."), v.Line, ErrUnsupported)
			}
			return expandEmptyFlow(src, keyNode(cur, k), v, keys[i+1:], step, prop)
		}
		if i == len(keys)-1 {
			return nil, fmt.Errorf("%s is already set at line %d: edit it instead of inserting", strings.Join(keys, "."), v.Line)
		}
		cur = v
	}
	return nil, fmt.Errorf("%s is already set", strings.Join(keys, "."))
}

// checkPlain refuses a mapping that is anchored or uses a merge key: an edit would change, or
// be hidden by, another part of the file.
func checkPlain(m *yaml.Node) error {
	if m.Anchor != "" {
		return fmt.Errorf("mapping at line %d has a YAML anchor: %w", m.Line, ErrUnsupported)
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == "<<" {
			return fmt.Errorf("mapping at line %d uses a merge key (<<): %w", m.Line, ErrUnsupported)
		}
	}
	return nil
}

// appendToMapping adds the missing keys as the last keys of block mapping m.
func appendToMapping(src []byte, m *yaml.Node, missing []string, step int, prop domain.Resources) ([]byte, error) {
	first := m.Content[0]
	indent := first.Column - 1
	pos, needEOL := AfterBlock(src, first.Line, indent, false)
	text := chainText(missing, indent, step, EOL(src), prop)
	if needEOL {
		if endsInBlockScalar(src) {
			return nil, fmt.Errorf("file ends in a block scalar without a newline (adding one would change its value): %w", ErrUnsupported)
		}
		text = EOL(src) + text
	}
	return apply(src, []edit{{pos, pos, text}})
}

// expandEmptyFlow turns `key: {}` into `key:` followed by the new block on the next lines.
func expandEmptyFlow(src []byte, k, v *yaml.Node, missing []string, step int, prop domain.Resources) ([]byte, error) {
	if v.Line != k.Line {
		return nil, fmt.Errorf("{} at line %d is not on its key's line: %w", v.Line, ErrUnsupported)
	}
	lines := lineOffsets(src)
	open := offset(src, lines, v.Line, v.Column)
	if !bytes.HasPrefix(src[open:], []byte("{}")) {
		return nil, fmt.Errorf("unexpected flow mapping layout at line %d: %w", v.Line, ErrUnsupported)
	}
	start := open
	for start > 0 && src[start-1] == ' ' {
		start--
	}
	end := lineEnd(src, open)
	text := chainText(missing, k.Column-1+step, step, EOL(src), prop)
	edits := []edit{{start, open + 2, ""}}
	if end == len(src) && (len(src) == 0 || src[len(src)-1] != '\n') {
		text = EOL(src) + text
	}
	edits = append(edits, edit{end, end, text})
	return apply(src, edits)
}

// appendText inserts text at pos, adding a line ending first when the file does not end in one.
func appendText(src []byte, pos int, text string) ([]byte, error) {
	if len(src) > 0 && src[len(src)-1] != '\n' {
		text = EOL(src) + text
	}
	return apply(src, []edit{{pos, pos, text}})
}

// chainText renders the missing keys, then the resources groups, starting at indent.
func chainText(missing []string, indent, step int, eol string, prop domain.Resources) string {
	var b strings.Builder
	for _, k := range missing {
		fmt.Fprintf(&b, "%s%s:%s", strings.Repeat(" ", indent), k, eol)
		indent += step
	}
	for _, group := range []string{"requests", "limits"} {
		var fs []field
		for _, f := range fields(domain.Resources{}, prop) {
			if f.group == group && f.prop != 0 {
				fs = append(fs, f)
			}
		}
		if len(fs) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%s%s:%s", strings.Repeat(" ", indent), group, eol)
		for _, f := range fs {
			fmt.Fprintf(&b, "%s%s: %s%s", strings.Repeat(" ", indent+step), f.key, f.format(f.prop), eol)
		}
	}
	return b.String()
}

// detectStep returns the file's indentation step (the first nested block mapping's), or 2.
func detectStep(n *yaml.Node) int {
	if n.Kind == yaml.MappingNode && n.Style&yaml.FlowStyle == 0 {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if v.Kind == yaml.MappingNode && v.Style&yaml.FlowStyle == 0 && len(v.Content) > 0 && v.Content[0].Column > k.Column {
				return v.Content[0].Column - k.Column
			}
		}
		for i := 1; i < len(n.Content); i += 2 {
			if s := detectStep(n.Content[i]); s != 2 {
				return s
			}
		}
	}
	return 2
}

// IsEmptyValue reports whether n is an empty mapping (`{}`) or null: a placeholder, not a value.
func IsEmptyValue(n *yaml.Node) bool {
	return n != nil && (n.Kind == yaml.ScalarNode && n.Tag == "!!null" || n.Kind == yaml.MappingNode && len(n.Content) == 0)
}

func isEmptyNode(n *yaml.Node) bool {
	return n == nil || (n.Kind == yaml.ScalarNode && n.Tag == "!!null" && n.Value == "") ||
		(n.Kind == yaml.MappingNode && len(n.Content) == 0 && n.Style&yaml.FlowStyle == 0)
}

func hasValues(r domain.Resources) bool {
	return r.CPURequestMilli != 0 || r.MemRequestBytes != 0 || r.CPULimitMilli != 0 || r.MemLimitBytes != 0
}

// verifyInsert decodes both files and requires out == src plus exactly the new mapping at path.
func verifyInsert(src, out []byte, doc int, keys []string, prop domain.Resources) error {
	before, err := decodeAny(src)
	if err != nil {
		return fmt.Errorf("verify: before: %w", err)
	}
	after, err := decodeAny(out)
	if err != nil {
		return fmt.Errorf("verify: after: %w", err)
	}
	if len(before) == 0 {
		before = []any{nil}
	}
	want := map[string]any{}
	for _, f := range fields(domain.Resources{}, prop) {
		if f.prop == 0 {
			continue
		}
		g, _ := want[f.group].(map[string]any)
		if g == nil {
			g = map[string]any{}
			want[f.group] = g
		}
		g[f.key] = f.format(f.prop)
	}
	m, _ := before[doc].(map[string]any)
	if m == nil {
		m = map[string]any{}
		before[doc] = m
	}
	for _, k := range keys[:len(keys)-1] {
		next, _ := m[k].(map[string]any)
		if next == nil {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	m[keys[len(keys)-1]] = want
	if !reflect.DeepEqual(before, after) {
		return errors.New("verify: the insert changed something besides the new resources mapping")
	}
	return nil
}

func decodeAny(src []byte) ([]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(src))
	var docs []any
	for {
		var v any
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, err
		}
		docs = append(docs, v)
	}
}

// InsertContainerResources adds a resources mapping (prop's non-zero values) to a container of
// the workload document kind/name/namespace that has no resources key, or has `resources: {}`.
// The block becomes the container's last key; everything else is refused as in InsertResources.
func InsertContainerResources(src []byte, kind, name, namespace, container string, prop domain.Resources) ([]byte, error) {
	if err := CheckLineBreaks(src); err != nil {
		return nil, err
	}
	if !hasValues(prop) {
		return nil, errors.New("nothing to write: every proposed value is zero")
	}
	docs, err := ParseDocs(src)
	if err != nil {
		return nil, err
	}
	doc, c := -1, (*yaml.Node)(nil)
	for i, d := range docs {
		if !MatchesWorkload(d, kind, name, namespace) {
			continue
		}
		cs := Lookup(Lookup(Lookup(Lookup(docRoot(d), "spec"), "template"), "spec"), "containers")
		for _, item := range seqItems(cs) {
			if n := Lookup(item, "name"); n != nil && n.Value == container {
				doc, c = i, item
			}
		}
	}
	if c == nil {
		return nil, fmt.Errorf("container %q of %s %s not found", container, kind, name)
	}
	if c.Kind != yaml.MappingNode || c.Style&yaml.FlowStyle != 0 {
		return nil, fmt.Errorf("container %q is not a block mapping: %w", container, ErrUnsupported)
	}
	if err := checkPlain(c); err != nil {
		return nil, err
	}
	step := detectStep(docRoot(docs[doc]))
	var out []byte
	switch res := Lookup(c, "resources"); {
	case res == nil:
		out, err = appendToMapping(src, c, []string{"resources"}, step, prop)
	case res.Kind == yaml.MappingNode && res.Style&yaml.FlowStyle != 0 && len(res.Content) == 0:
		out, err = expandEmptyFlow(src, keyNode(c, "resources"), res, nil, step, prop)
	default:
		return nil, fmt.Errorf("container %q already has resources: edit them instead of inserting", container)
	}
	if err != nil {
		return nil, err
	}
	if err := verifyContainerInsert(src, out, doc, container, prop); err != nil {
		return nil, err
	}
	return out, nil
}

func seqItems(n *yaml.Node) []*yaml.Node {
	if n == nil || n.Kind != yaml.SequenceNode {
		return nil
	}
	return n.Content
}

// verifyContainerInsert: out must equal src with exactly the container's resources set to prop.
func verifyContainerInsert(src, out []byte, doc int, container string, prop domain.Resources) error {
	before, err := decodeAny(src)
	if err != nil {
		return fmt.Errorf("verify: before: %w", err)
	}
	after, err := decodeAny(out)
	if err != nil {
		return fmt.Errorf("verify: after: %w", err)
	}
	if len(before) != len(after) || doc >= len(before) {
		return errors.New("verify: document count changed")
	}
	want := map[string]any{}
	for _, f := range fields(domain.Resources{}, prop) {
		if f.prop == 0 {
			continue
		}
		g, _ := want[f.group].(map[string]any)
		if g == nil {
			g = map[string]any{}
			want[f.group] = g
		}
		g[f.key] = f.format(f.prop)
	}
	spec := func(d any, keys ...string) any {
		for _, k := range keys {
			m, _ := d.(map[string]any)
			d = m[k]
		}
		return d
	}
	cs, _ := spec(before[doc], "spec", "template", "spec", "containers").([]any)
	set := false
	for _, item := range cs {
		if m, ok := item.(map[string]any); ok && m["name"] == container {
			m["resources"] = want
			set = true
		}
	}
	if !set || !reflect.DeepEqual(before, after) {
		return errors.New("verify: the insert changed something besides the container's new resources")
	}
	return nil
}

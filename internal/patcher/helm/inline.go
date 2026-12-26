package helm

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
)

// InlinePatcher edits Helm values held in a literal block string inside a manifest (ArgoCD
// `helm.values: |`). The values are edited as their own YAML file, then re-indented and spliced
// back: lines the edit does not touch come out byte-for-byte the same.
type InlinePatcher struct{}

// Supports implements prflow.Patcher.
func (InlinePatcher) Supports(f domain.SourceFormat) bool { return f == domain.HelmValuesInline }

// Apply implements prflow.Patcher.
func (InlinePatcher) Apply(repoDir string, loc domain.SourceLocation, rec domain.Recommendation) ([]string, error) {
	if loc.Chart == nil || loc.Chart.Inline == nil {
		return nil, errors.New("inline values location without Chart.Inline")
	}
	path := filepath.Join(repoDir, loc.FilePath)
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", loc.FilePath, err)
	}
	out, err := EditInline(src, *loc.Chart.Inline, loc.YAMLPaths, rec)
	if err != nil {
		return nil, fmt.Errorf("patch %s: %w", loc.FilePath, err)
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.WriteFile(path, out, mode); err != nil {
		return nil, fmt.Errorf("write %s: %w", loc.FilePath, err)
	}
	return []string{loc.FilePath}, nil
}

// blockHeader is a literal block scalar header: `|`, `|-` or `|+`, optionally with a comment.
// An explicit indentation indicator (`|2`) is refused: re-indenting would have to honour it.
var blockHeader = regexp.MustCompile(`^\|[-+]?\s*(#.*)?$`)

// EditInline edits the values string at in.Path of document in.Document; paths are relative to
// the values string.
func EditInline(src []byte, in domain.InlineValues, paths map[string]string, rec domain.Recommendation) ([]byte, error) {
	if err := yamledit.CheckLineBreaks(src); err != nil {
		return nil, err
	}
	docs, err := yamledit.ParseDocs(src)
	if err != nil {
		return nil, err
	}
	if in.Document < 0 || in.Document >= len(docs) {
		return nil, fmt.Errorf("document %d not in file (%d documents)", in.Document, len(docs))
	}
	node := yamledit.LookupPath(docs[in.Document], in.Path)
	if node == nil {
		return nil, fmt.Errorf("no values at %s: %w", in.Path, yamledit.ErrUnsupported)
	}
	if node.Kind != yaml.ScalarNode || node.Style&yaml.LiteralStyle == 0 {
		return nil, fmt.Errorf("%s at line %d is not a literal block string (|): %w", in.Path, node.Line, yamledit.ErrUnsupported)
	}
	start, end, indent, err := blockLines(src, node)
	if err != nil {
		return nil, err
	}
	inner, err := dedent(src[start:end], indent)
	if err != nil {
		return nil, err
	}
	edited, err := Edit(inner, paths, rec)
	if err != nil {
		return nil, fmt.Errorf("values in %s: %w", in.Path, err)
	}
	out := append(append(append([]byte{}, src[:start]...), reindent(edited, indent)...), src[end:]...)
	if err := verifyInline(src, out, in, edited); err != nil {
		return nil, err
	}
	return out, nil
}

// blockLines returns the byte range of the block's content lines and their indentation.
func blockLines(src []byte, node *yaml.Node) (start, end, indent int, err error) {
	lines := bytes.SplitAfter(src, []byte("\n"))
	if node.Line < 1 || node.Line > len(lines) {
		return 0, 0, 0, fmt.Errorf("block at line %d out of range: %w", node.Line, yamledit.ErrUnsupported)
	}
	header := strings.TrimRight(string(lines[node.Line-1]), "\r\n")
	if i := strings.Index(header, "|"); i < 0 || !blockHeader.MatchString(strings.TrimSpace(header[i:])) {
		return 0, 0, 0, fmt.Errorf("values block at line %d has an indentation indicator or an unusual header: %w", node.Line, yamledit.ErrUnsupported)
	}
	keyIndent := len(header) - len(strings.TrimLeft(header, " "))
	for i := 0; i < node.Line; i++ {
		start += len(lines[i])
	}
	end = start
	indent = -1
	for _, l := range lines[node.Line:] {
		text := strings.TrimRight(string(l), "\r\n")
		if strings.TrimLeft(text, " ") == "" {
			if text != "" {
				return 0, 0, 0, fmt.Errorf("whitespace-only line in the values block after line %d (it cannot be kept byte-exact): %w", node.Line, yamledit.ErrUnsupported)
			}
			end += len(l)
			continue
		}
		ind := len(text) - len(strings.TrimLeft(text, " "))
		if strings.HasPrefix(strings.TrimLeft(text, " "), "\t") {
			return 0, 0, 0, fmt.Errorf("tab in the values block: %w", yamledit.ErrUnsupported)
		}
		if ind <= keyIndent {
			break
		}
		if indent < 0 {
			indent = ind
		}
		if ind < indent {
			return 0, 0, 0, fmt.Errorf("values block lines are less indented than its first line: %w", yamledit.ErrUnsupported)
		}
		end += len(l)
	}
	// Trailing empty lines belong to whatever follows (chomping), not to the values.
	for end > start && (bytes.HasSuffix(src[start:end], []byte("\n\n")) || bytes.HasSuffix(src[start:end], []byte("\r\n\r\n"))) {
		if bytes.HasSuffix(src[start:end], []byte("\r\n\r\n")) {
			end -= 2
		} else {
			end--
		}
	}
	if indent < 0 {
		indent = keyIndent + 2 // empty block: new lines go one step in
	}
	return start, end, indent, nil
}

func dedent(block []byte, indent int) ([]byte, error) {
	var b bytes.Buffer
	for _, l := range bytes.SplitAfter(block, []byte("\n")) {
		if len(bytes.TrimRight(l, "\r\n")) == 0 {
			b.Write(l)
			continue
		}
		if len(l) < indent || strings.TrimLeft(string(l[:indent]), " ") != "" {
			return nil, fmt.Errorf("values block line is not indented by %d: %w", indent, yamledit.ErrUnsupported)
		}
		b.Write(l[indent:])
	}
	return b.Bytes(), nil
}

func reindent(inner []byte, indent int) []byte {
	var b bytes.Buffer
	pad := strings.Repeat(" ", indent)
	for _, l := range bytes.SplitAfter(inner, []byte("\n")) {
		if len(l) == 0 {
			continue
		}
		if len(bytes.TrimRight(l, "\r\n")) > 0 {
			b.WriteString(pad)
		}
		b.Write(l)
	}
	return b.Bytes()
}

// verifyInline: the new string must parse to exactly the edited values, and everything outside
// the string must be unchanged.
func verifyInline(before, after []byte, in domain.InlineValues, edited []byte) error {
	b, err := decodeDocs(before)
	if err != nil {
		return fmt.Errorf("verify: before: %w", err)
	}
	a, err := decodeDocs(after)
	if err != nil {
		return fmt.Errorf("verify: after: %w", err)
	}
	if len(a) != len(b) {
		return errors.New("verify: document count changed")
	}
	newStr, ok := popString(a[in.Document], in.Path)
	if !ok {
		return errors.New("verify: the values string is gone")
	}
	popString(b[in.Document], in.Path)
	if !reflect.DeepEqual(a, b) {
		return errors.New("verify: the patch changed the manifest outside the values string")
	}
	var got, want any
	if err := yaml.Unmarshal([]byte(newStr), &got); err != nil {
		return fmt.Errorf("verify: new values: %w", err)
	}
	if err := yaml.Unmarshal(edited, &want); err != nil {
		return fmt.Errorf("verify: edited values: %w", err)
	}
	if !reflect.DeepEqual(got, want) {
		return errors.New("verify: the values string does not hold the edited values")
	}
	return nil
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
		out = append(out, v)
	}
}

// popString removes and returns the string at a dotted path.
func popString(doc any, path string) (string, bool) {
	keys := strings.Split(path, ".")
	m, _ := doc.(map[string]any)
	for _, k := range keys[:len(keys)-1] {
		m, _ = m[k].(map[string]any)
	}
	if m == nil {
		return "", false
	}
	s, ok := m[keys[len(keys)-1]].(string)
	delete(m, keys[len(keys)-1])
	return s, ok
}

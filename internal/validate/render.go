package validate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
)

// snapMagic starts a Helm snapshot that carries a render besides the values file. Snapshots are
// opaque to callers (prflow passes them back to Check unchanged).
const snapMagic = "# trikor-snapshot/v1\n"

type helmSnap struct {
	Values string `json:"values"`
	Render string `json:"render"`
	// Stable is false when two renders of the same input differed (random values in templates):
	// such a render cannot show what a patch changed.
	Stable bool `json:"stable"`
	// Inline is true when Values were taken from inside a manifest (ArgoCD inline values);
	// Outside is then the rest of that manifest, which a patch must leave unchanged.
	Inline  bool   `json:"inline,omitempty"`
	Outside string `json:"outside,omitempty"`
}

// helmSnapshot records the values (the file, or the inline values of a manifest) and, when the
// chart can be rendered, a render taken twice to detect templates whose output changes.
func (v Validator) helmSnapshot(ctx context.Context, repoDir string, c *domain.ChartRef, file []byte) ([]byte, error) {
	snap := helmSnap{Values: string(file)}
	var inlineValues string
	if c.Inline != nil {
		values, outside, err := splitInline(file, *c.Inline)
		if err != nil {
			return nil, err
		}
		snap.Values, snap.Outside, snap.Inline, inlineValues = values, outside, true, values
	}
	if v.HelmRender != nil {
		chartDir, err := v.chartDir(ctx, repoDir, c)
		if err != nil {
			return nil, err
		}
		if chartDir != "" {
			if snap.Render, snap.Stable, err = v.renderTwice(ctx, repoDir, chartDir, c, inlineValues); err != nil {
				return nil, err
			}
		}
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	return append([]byte(snapMagic), b...), nil
}

// chartDir is the chart in the repo, or a pulled copy of a remote one ("" = cannot render).
func (v Validator) chartDir(ctx context.Context, repoDir string, c *domain.ChartRef) (string, error) {
	switch {
	case c.Dir != "":
		return filepath.Join(repoDir, filepath.FromSlash(c.Dir)), nil
	case c.RepoURL != "" && v.ChartPull != nil:
		dir, err := v.ChartPull(ctx, c.RepoURL, c.Name, c.Version)
		if err != nil {
			return "", fmt.Errorf("pull chart %s@%s for validation: %w", c.Name, c.Version, err)
		}
		return dir, nil
	}
	return "", nil
}

// renderTwice renders with the repo's values files and, last (highest precedence, as ArgoCD
// passes them), the inline values.
func (v Validator) renderTwice(ctx context.Context, repoDir, chartDir string, c *domain.ChartRef, inline string) (string, bool, error) {
	files := make([]string, 0, len(c.ValueFiles)+1)
	for _, f := range c.ValueFiles {
		rel, err := filepath.Rel(chartDir, filepath.Join(repoDir, filepath.FromSlash(f)))
		if err != nil {
			return "", false, fmt.Errorf("values file %s: %w", f, err)
		}
		files = append(files, rel)
	}
	if c.Inline != nil {
		tmp, err := os.MkdirTemp("", "trikor-validate-*")
		if err != nil {
			return "", false, err
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		f := filepath.Join(tmp, "inline-values.yaml")
		if err := os.WriteFile(f, []byte(inline), 0o600); err != nil {
			return "", false, err
		}
		rel, err := filepath.Rel(chartDir, f)
		if err != nil {
			return "", false, err
		}
		files = append(files, rel)
	}
	first, err := v.HelmRender(ctx, c.Release, c.Namespace, chartDir, files)
	if err != nil {
		return "", false, fmt.Errorf("render chart %s: %w", cmp.Or(c.Dir, c.Name), err)
	}
	second, err := v.HelmRender(ctx, c.Release, c.Namespace, chartDir, files)
	if err != nil {
		return "", false, fmt.Errorf("render chart %s: %w", cmp.Or(c.Dir, c.Name), err)
	}
	return string(first), bytes.Equal(first, second), nil
}

// splitInline returns the inline values of document in.Document as a standalone values file,
// and the rest of the manifest (values removed, emptied parents pruned) as canonical JSON.
func splitInline(file []byte, in domain.InlineValues) (values, outside string, err error) {
	docs, err := decodeAll(file)
	if err != nil {
		return "", "", fmt.Errorf("inline values: %w", err)
	}
	if in.Document < 0 || in.Document >= len(docs) {
		return "", "", fmt.Errorf("inline values: document %d not in file (%d documents)", in.Document, len(docs))
	}
	switch v := lookupPath(docs[in.Document], in.Path).(type) {
	case nil:
		values = "{}\n" // no inline values yet: an empty values document
	case string:
		values = v
	case map[string]any:
		b, err := yaml.Marshal(v)
		if err != nil {
			return "", "", err
		}
		values = string(b)
	default:
		return "", "", fmt.Errorf("inline values at %s are neither a string nor a mapping", in.Path)
	}
	removePath(docs[in.Document], in.Path)
	prune(docs[in.Document], in.Path)
	b, err := json.Marshal(docs)
	if err != nil {
		return "", "", err
	}
	return values, string(b), nil
}

// removePath deletes the value at a dotted path.
func removePath(obj map[string]any, path string) {
	keys := strings.Split(path, ".")
	m := obj
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			return
		}
		m = next
	}
	delete(m, keys[len(keys)-1])
}

func parseSnap(b []byte) helmSnap {
	if s, ok := bytes.CutPrefix(b, []byte(snapMagic)); ok {
		var h helmSnap
		if json.Unmarshal(s, &h) == nil {
			return h
		}
	}
	return helmSnap{Values: string(b)} // values only, no render
}

// checkHelm validates a Helm values change. An existing key is checked at the values level as
// before; a newly added key (not set, or {}/null, before) can only be checked by rendering. A
// deterministic render, when available, must also show that nothing but the target containers'
// resources changed, in any rendered object. Inline values are checked on their own, with the
// rest of their manifest required to be unchanged.
func checkHelm(before, after []byte, loc domain.SourceLocation, rec domain.Recommendation) error {
	b, a := parseSnap(before), parseSnap(after)
	paths := loc.YAMLPaths
	if b.Inline || a.Inline {
		if b.Outside != a.Outside {
			return errors.New("patch changed the manifest outside the inline values")
		}
		paths = relativePaths(loc)
	}
	insert, err := addsKey([]byte(b.Values), paths, rec)
	if err != nil {
		return err
	}
	rendered := b.Render != "" && a.Render != ""
	stable := rendered && b.Stable && a.Stable
	if insert {
		if !stable {
			reason := "no chart render is available"
			if rendered {
				reason = "the chart render is not deterministic (random values in its templates)"
			}
			err := checkValues([]byte(b.Values), []byte(a.Values), paths, rec)
			if err == nil {
				err = errors.New("values check passed")
			}
			return fmt.Errorf("%w; the patch adds a new values key, which only a deterministic chart render can validate, but %s", err, reason)
		}
		if err := onlyPathsChanged([]byte(b.Values), []byte(a.Values), paths, rec); err != nil {
			return err
		}
	} else if err := checkValues([]byte(b.Values), []byte(a.Values), paths, rec); err != nil {
		return err
	}
	if stable {
		if err := checkObjects([]byte(b.Render), []byte(a.Render), rec); err != nil {
			return fmt.Errorf("rendered chart: %w", err)
		}
	}
	return nil
}

// addsKey reports whether some changed container's path is unset ({}/null/absent) in a
// single-document values file. Multi-document and empty files are left to checkValues (the
// patcher never inserts into them).
func addsKey(values []byte, paths map[string]string, rec domain.Recommendation) (bool, error) {
	docs, err := decodeValues(values)
	if err != nil || len(docs) != 1 {
		return false, nil //nolint:nilerr // checkValues reports the decode error itself
	}
	for _, c := range rec.Containers {
		if c.Current == c.Proposed {
			continue
		}
		p, ok := paths[c.Container]
		if !ok {
			return false, fmt.Errorf("no values path for container %s", c.Container)
		}
		if !hasPath(docs[0], p) || isEmpty(lookupPath(docs[0], p)) {
			return true, nil
		}
	}
	return false, nil
}

// onlyPathsChanged: with the target paths removed, the values files must be identical.
func onlyPathsChanged(before, after []byte, paths map[string]string, rec domain.Recommendation) error {
	b, err := decodeValues(before)
	if err != nil {
		return fmt.Errorf("before values: %w", err)
	}
	a, err := decodeValues(after)
	if err != nil {
		return fmt.Errorf("after values: %w", err)
	}
	if len(b) == 0 {
		b = []map[string]any{{}}
	}
	if len(a) != len(b) {
		return fmt.Errorf("document count changed: %d → %d", len(b), len(a))
	}
	for _, c := range rec.Containers {
		p := paths[c.Container]
		if err := matches(lookupPath(a[0], p), c.Proposed); err != nil && c.Current != c.Proposed {
			return fmt.Errorf("container %s at %s: %w", c.Container, p, err)
		}
		popPath(a[0], p)
		popPath(b[0], p)
		prune(a[0], p)
		prune(b[0], p)
	}
	if !reflect.DeepEqual(a, b) {
		return errors.New("patch changed values other than the target resources")
	}
	return nil
}

func isEmpty(v any) bool {
	if v == nil {
		return true
	}
	m, ok := v.(map[string]any)
	return ok && len(m) == 0
}

// lookupPath returns the value at a dotted path, or nil.
func lookupPath(obj map[string]any, path string) any {
	var cur any = obj
	for _, k := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[k]
	}
	return cur
}

// prune removes the mappings along path that are empty, deepest first: the parents an insert
// created, which would otherwise differ from the untouched file.
func prune(obj map[string]any, path string) {
	keys := strings.Split(path, ".")
	for depth := len(keys) - 1; depth >= 1; depth-- {
		parent := obj
		for _, k := range keys[:depth-1] {
			next, ok := parent[k].(map[string]any)
			if !ok {
				return
			}
			parent = next
		}
		key := keys[depth-1]
		if m, ok := parent[key].(map[string]any); ok && len(m) == 0 {
			delete(parent, key)
		}
	}
	if m, ok := obj[keys[0]].(map[string]any); ok && len(m) == 0 && len(keys) == 1 {
		delete(obj, keys[0])
	}
}

// relativePaths makes valuesObject paths relative to the inline values (a values string's
// paths already are).
func relativePaths(loc domain.SourceLocation) map[string]string {
	if loc.Chart == nil || loc.Chart.Inline == nil || loc.Format != domain.HelmValues {
		return loc.YAMLPaths
	}
	prefix := loc.Chart.Inline.Path + "."
	out := make(map[string]string, len(loc.YAMLPaths))
	for c, p := range loc.YAMLPaths {
		out[c] = strings.TrimPrefix(p, prefix)
	}
	return out
}

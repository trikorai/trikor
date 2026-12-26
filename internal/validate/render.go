package validate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"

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
}

// helmSnapshot renders the chart twice, to detect templates whose output changes per render.
func (v Validator) helmSnapshot(ctx context.Context, repoDir string, c *domain.ChartRef, values []byte) ([]byte, error) {
	chartDir := filepath.Join(repoDir, filepath.FromSlash(c.Dir))
	files := make([]string, 0, len(c.ValueFiles))
	for _, f := range c.ValueFiles {
		rel, err := filepath.Rel(chartDir, filepath.Join(repoDir, filepath.FromSlash(f)))
		if err != nil {
			return nil, fmt.Errorf("values file %s: %w", f, err)
		}
		files = append(files, rel)
	}
	first, err := v.HelmRender(ctx, c.Release, chartDir, files)
	if err != nil {
		return nil, fmt.Errorf("render chart %s: %w", c.Dir, err)
	}
	second, err := v.HelmRender(ctx, c.Release, chartDir, files)
	if err != nil {
		return nil, fmt.Errorf("render chart %s: %w", c.Dir, err)
	}
	b, err := json.Marshal(helmSnap{Values: string(values), Render: string(first), Stable: bytes.Equal(first, second)})
	if err != nil {
		return nil, err
	}
	return append([]byte(snapMagic), b...), nil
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
// resources changed, in any rendered object.
func checkHelm(before, after []byte, paths map[string]string, rec domain.Recommendation) error {
	b, a := parseSnap(before), parseSnap(after)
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

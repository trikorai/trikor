// Package helm patches container resources inside a Helm values file at a verified key path.
// The path itself is found by probe-render in internal/locator/helmprobe.
package helm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
)

// Patcher edits loc.FilePath (a values file) at loc.YAMLPaths[container].
type Patcher struct{}

// Supports implements the Patcher seam.
func (Patcher) Supports(f domain.SourceFormat) bool { return f == domain.HelmValues }

// Apply edits the values file for every changed container in rec.
func (Patcher) Apply(repoDir string, loc domain.SourceLocation, rec domain.Recommendation) ([]string, error) {
	path := filepath.Join(repoDir, loc.FilePath)
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", loc.FilePath, err)
	}
	doc := -1 // values files: find the document that has the path
	if loc.Chart != nil && loc.Chart.Inline != nil {
		doc = loc.Chart.Inline.Document // an Application in a multi-document file
	}
	out, err := editDoc(src, doc, loc.YAMLPaths, rec)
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

// Edit applies rec to src using paths (container → "a.b.resources").
func Edit(src []byte, paths map[string]string, rec domain.Recommendation) ([]byte, error) {
	return editDoc(src, -1, paths, rec)
}

// editDoc is Edit within document doc only; doc < 0 picks the one document that has the path.
func editDoc(src []byte, doc int, paths map[string]string, rec domain.Recommendation) ([]byte, error) {
	for _, c := range rec.Containers {
		if c.Current == c.Proposed {
			continue
		}
		p, ok := paths[c.Container]
		if !ok {
			return nil, fmt.Errorf("no values path known for container %q", c.Container)
		}
		docs, err := yamledit.ParseDocs(src)
		if err != nil {
			return nil, err
		}
		if len(docs) == 0 {
			return nil, fmt.Errorf("values file is empty")
		}
		var res *yaml.Node
		if doc >= 0 {
			if doc >= len(docs) {
				return nil, fmt.Errorf("document %d not in file (%d documents)", doc, len(docs))
			}
			if res = yamledit.LookupPath(docs[doc], p); res == nil {
				err = fmt.Errorf("values path %q: %w", p, yamledit.ErrPathNotFound)
			}
		} else {
			res, err = yamledit.PathNode(docs, p)
		}
		missing := errors.Is(err, yamledit.ErrPathNotFound) || (err == nil && res.Kind == yaml.MappingNode && yamledit.IsEmptyValue(res))
		switch {
		case missing:
			// No values file sets this key yet: add it (validation renders the chart to confirm).
			target := max(doc, 0)
			if doc < 0 && len(docs) > 1 {
				return nil, fmt.Errorf("container %s: %s is in no document of this %d-document file, and which one should get it is ambiguous: %w", c.Container, p, len(docs), yamledit.ErrUnsupported)
			}
			if src, err = yamledit.InsertResources(src, target, p, c.Proposed); err != nil {
				return nil, fmt.Errorf("container %s at %s: %w", c.Container, p, err)
			}
		case err != nil:
			return nil, err
		default:
			if src, err = yamledit.SetResources(src, res, c.Current, c.Proposed); err != nil {
				return nil, fmt.Errorf("container %s at %s: %w", c.Container, p, err)
			}
		}
	}
	return src, nil
}

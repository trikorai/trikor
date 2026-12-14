// Package helm patches container resources inside a Helm values file at a verified key path.
// The path itself is found by probe-render in internal/locator/helmprobe.
package helm

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/gitsize/gitsize/internal/domain"
	"github.com/gitsize/gitsize/internal/patcher/yamledit"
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
	out, err := Edit(src, loc.YAMLPaths, rec)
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
		res := yamledit.LookupPath(docs[0], p)
		if res == nil {
			return nil, fmt.Errorf("values path %q not present in file", p)
		}
		if src, err = yamledit.SetResources(src, res, c.Current, c.Proposed); err != nil {
			return nil, fmt.Errorf("container %s at %s: %w", c.Container, p, err)
		}
	}
	return src, nil
}

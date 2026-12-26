// Package manifest patches container resources in raw Kubernetes YAML files in place.
package manifest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
)

// Patcher edits the workload's own manifest.
type Patcher struct{}

// Supports implements the Patcher seam.
func (Patcher) Supports(f domain.SourceFormat) bool { return f == domain.Manifest }

// Apply edits loc.FilePath (relative to repoDir) for every changed container in rec.
func (Patcher) Apply(repoDir string, loc domain.SourceLocation, rec domain.Recommendation) ([]string, error) {
	path := filepath.Join(repoDir, loc.FilePath)
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", loc.FilePath, err)
	}
	out, err := Edit(src, rec)
	if err != nil {
		return nil, fmt.Errorf("patch %s: %w", loc.FilePath, err)
	}
	if err := writeKeepMode(path, out); err != nil {
		return nil, err
	}
	return []string{loc.FilePath}, nil
}

// Edit returns src with rec applied to the matching workload document.
func Edit(src []byte, rec domain.Recommendation) ([]byte, error) {
	w := rec.Workload
	for _, c := range rec.Containers {
		if c.Current == c.Proposed {
			continue
		}
		docs, err := yamledit.ParseDocs(src) // re-parse: earlier edits shift positions
		if err != nil {
			return nil, err
		}
		res, err := yamledit.WorkloadContainerResources(docs, string(w.Kind), w.Name, w.Namespace, c.Container)
		if errors.Is(err, yamledit.ErrNoResources) || (err == nil && res.Kind == yaml.MappingNode && yamledit.IsEmptyValue(res)) {
			// No resources yet (policy.missingRequests: propose): add the block.
			if src, err = yamledit.InsertContainerResources(src, string(w.Kind), w.Name, w.Namespace, c.Container, c.Proposed); err != nil {
				return nil, fmt.Errorf("container %s: %w", c.Container, err)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if src, err = yamledit.SetResources(src, res, c.Current, c.Proposed); err != nil {
			return nil, fmt.Errorf("container %s: %w", c.Container, err)
		}
	}
	return src, nil
}

func writeKeepMode(path string, b []byte) error {
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.WriteFile(path, b, mode); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

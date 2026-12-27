// Package search finds a workload's manifest by walking a repository's YAML files.
package search

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/kustomize"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/repofs"
)

// Locator searches RepoDir/Scope for a document with the workload's kind and name.
type Locator struct {
	RepoDir  string
	Scope    string // sub-directory to search, relative to RepoDir ("" = whole repo)
	Strategy string // recorded on the location; defaults to "search"
}

// Name implements locator.Locator.
func (l Locator) Name() string { return "search" }

// refused is an unsupported case (errors.Is ErrUnsupported) with its own short reason: the
// files are valid YAML, the search just cannot pick one safely.
type refused string

func (r refused) Error() string { return string(r) }
func (refused) Unwrap() error   { return yamledit.ErrUnsupported }

type match struct {
	rel        string
	namespaced bool // document sets metadata.namespace equal to the workload's
}

// Locate returns the single manifest defining w. Several candidates that cannot be told
// apart by namespace is an error (trikor never guesses which environment to edit).
func (l Locator) Locate(_ context.Context, w domain.Workload) (*domain.SourceLocation, error) {
	root := filepath.Join(l.RepoDir, l.Scope)
	var matches []match
	err := Walk(root, func(path string) error {
		m, ok := matchFile(path, w)
		if ok {
			rel, _ := filepath.Rel(l.RepoDir, path)
			matches = append(matches, match{rel: filepath.ToSlash(rel), namespaced: m})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("search %s: %w", root, err)
	}
	if len(matches) == 0 {
		return nil, nil
	}
	if len(matches) > 1 {
		var exact []match
		for _, m := range matches {
			if m.namespaced {
				exact = append(exact, m)
			}
		}
		if len(exact) != 1 {
			names := make([]string, 0, len(matches))
			for _, m := range matches {
				names = append(names, m.rel)
			}
			return nil, fmt.Errorf("%s found in %d files %v; cannot tell which one owns it (with --repo-url, or --repo as a URL, ArgoCD/Flux can say which file is deployed): %w", w.Ref, len(matches), names, refused("ambiguous source"))
		}
		matches = exact
	}
	file := matches[0].rel
	// Overlays anywhere in the repo count, not only inside Scope (ArgoCD/Flux scope to one app).
	kustomizations, err := findKustomizations(l.RepoDir)
	if err != nil {
		return nil, err
	}
	if overlay := sharedBaseOverlay(l.RepoDir, file, kustomizations); overlay != "" {
		return nil, fmt.Errorf("%s is defined in a kustomize base used by %s; patch the overlay instead: %w", w.Ref, overlay, refused("shared base"))
	}
	paths := map[string]string{}
	for _, c := range w.Containers {
		paths[c.Name] = fmt.Sprintf("spec.template.spec.containers[name=%s].resources", c.Name)
	}
	strategy := l.Strategy
	if strategy == "" {
		strategy = "search"
	}
	return &domain.SourceLocation{FilePath: file, Format: domain.Manifest, YAMLPaths: paths, Strategy: strategy}, nil
}

// Walk calls fn for every file under root that may be a plain manifest (see IsManifest);
// hidden directories and Helm templates/charts directories are skipped. root may be a file.
func Walk(root string, fn func(path string) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if repofs.IsSymlink(d) || !IsManifest(d.Name()) {
			return nil // a symlink is not a file of this repository (it may point anywhere)
		}
		return fn(path)
	})
}

// IsManifest reports whether a file name is a YAML file that is not a kustomization.
func IsManifest(name string) bool {
	if slices.Contains(kustomize.KustomizationNames, name) {
		return false // kustomizations are build inputs, not workloads
	}
	ext := filepath.Ext(name)
	return ext == ".yaml" || ext == ".yml"
}

// InManifestDir reports whether a slash-separated relative path avoids every directory Walk
// skips, so a file listed by git is judged the same way as one found by walking.
func InManifestDir(rel string) bool {
	dirs := strings.Split(filepath.ToSlash(rel), "/")
	for _, d := range dirs[:len(dirs)-1] {
		if skipDir(d) {
			return false
		}
	}
	return true
}

// skipDir: hidden dirs and Helm templates are not plain manifests.
func skipDir(name string) bool {
	return (strings.HasPrefix(name, ".") && name != "." && name != "..") || name == "templates" || name == "charts"
}

// findKustomizations lists every kustomization file in the repo (hidden dirs skipped).
func findKustomizations(repoDir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(repoDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && path != repoDir && strings.HasPrefix(d.Name(), ".") {
			return filepath.SkipDir
		}
		if !d.IsDir() && !repofs.IsSymlink(d) && slices.Contains(kustomize.KustomizationNames, d.Name()) {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("find kustomizations in %s: %w", repoDir, err)
	}
	return out, nil
}

// matchFile reports whether path defines w, and whether it also matched the namespace exactly.
func matchFile(path string, w domain.Workload) (namespaced, ok bool) {
	src, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(src), w.Ref.Name) {
		return false, false // cheap pre-filter before parsing
	}
	docs, err := yamledit.ParseDocs(src)
	if err != nil {
		return false, false // templated or invalid YAML is not a plain manifest
	}
	for _, d := range docs {
		if yamledit.MatchesWorkload(d, string(w.Ref.Kind), w.Ref.Name, w.Ref.Namespace) {
			ns := yamledit.LookupPath(d, "metadata.namespace")
			return ns != nil && ns.Value == w.Ref.Namespace, true
		}
	}
	return false, false
}

// sharedBaseOverlay returns a kustomization in another directory that includes file's
// directory (or file) as a resource, i.e. file lives in a base that overlays build on.
func sharedBaseOverlay(repoDir, file string, kustomizations []string) string {
	fileAbs := filepath.Join(repoDir, file)
	fileDir := filepath.Dir(fileAbs)
	for _, k := range kustomizations {
		kDir := filepath.Dir(k)
		if kDir == fileDir {
			continue
		}
		src, err := os.ReadFile(k)
		if err != nil {
			continue
		}
		docs, err := yamledit.ParseDocs(src)
		if err != nil || len(docs) == 0 {
			continue
		}
		// `bases:` is the deprecated spelling of a directory in `resources:`; components are shared too.
		for _, field := range []string{"resources", "bases", "components"} {
			list := yamledit.LookupPath(docs[0], field)
			if list == nil {
				continue
			}
			for _, r := range list.Content {
				target := filepath.Clean(filepath.Join(kDir, r.Value))
				if target == fileDir || target == fileAbs {
					rel, _ := filepath.Rel(repoDir, kDir)
					return filepath.ToSlash(rel)
				}
			}
		}
	}
	return ""
}

// Package kustomize patches resources through an overlay: it edits an existing strategic-merge
// patch for the workload, or adds a new patch file and registers it in kustomization.yaml.
// It never edits a base, which other overlays may share (docs/architecture.md §9.2).
package kustomize

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/manifest"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/repofs"
)

// KustomizationNames are the file names kustomize accepts, in lookup order.
var KustomizationNames = []string{"kustomization.yaml", "kustomization.yml", "Kustomization"}

// Patcher works on loc.FilePath = the overlay directory.
type Patcher struct{}

// Supports implements the Patcher seam.
func (Patcher) Supports(f domain.SourceFormat) bool { return f == domain.Kustomize }

// Apply edits an existing patch or creates one, returning changed files (repo-relative).
func (Patcher) Apply(repoDir string, loc domain.SourceLocation, rec domain.Recommendation) ([]string, error) {
	kName, kSrc, err := readKustomizationIn(repoDir, loc.FilePath)
	if err != nil {
		return nil, err
	}
	patchFiles, err := listPatchFiles(kSrc)
	if err != nil {
		return nil, fmt.Errorf("%s/%s: %w", loc.FilePath, kName, err)
	}
	// Patches in this overlay see the name before its own namePrefix/nameSuffix.
	rec.Workload.Name = incomingName(kSrc, rec.Workload.Name)

	// 1. An existing patch for this workload that already sets resources for every changed container.
	for _, pf := range patchFiles {
		if !filepath.IsLocal(pf) {
			continue // ../shared patches are used by other overlays: never edit them
		}
		src, err := repofs.ReadFile(repoDir, filepath.Join(loc.FilePath, pf))
		if err != nil {
			continue // remote or generated paths are not ours to edit
		}
		if !coversAll(src, rec) {
			continue
		}
		out, err := manifest.Edit(src, rec)
		if err != nil {
			return nil, fmt.Errorf("edit patch %s: %w", pf, err)
		}
		if err := repofs.WriteFile(repoDir, filepath.Join(loc.FilePath, pf), out); err != nil {
			return nil, fmt.Errorf("write %s: %w", pf, err)
		}
		return []string{filepath.Join(loc.FilePath, pf)}, nil
	}

	// 2. Otherwise add a new strategic-merge patch file.
	name := PatchFileName(rec.Workload)
	if ok, _ := repofs.Exists(repoDir, filepath.Join(loc.FilePath, name)); ok {
		return nil, fmt.Errorf("%s exists but does not cover all containers: %w", name, yamledit.ErrUnsupported)
	}
	kOut, err := AddPatch(kSrc, name, string(rec.Workload.Kind), rec.Workload.Name) // before any write: a failure leaves no stray file
	if err != nil {
		return nil, fmt.Errorf("%s: %w", kName, err)
	}
	if err := repofs.WriteFile(repoDir, filepath.Join(loc.FilePath, name), NewPatch(rec)); err != nil {
		return nil, fmt.Errorf("write %s: %w", name, err)
	}
	if err := repofs.WriteFile(repoDir, filepath.Join(loc.FilePath, kName), kOut); err != nil {
		return nil, fmt.Errorf("write %s: %w", kName, err)
	}
	return []string{filepath.Join(loc.FilePath, name), filepath.Join(loc.FilePath, kName)}, nil
}

// IsOverlayDir reports whether dir has a kustomization file.
func IsOverlayDir(dir string) bool {
	_, _, err := readKustomization(dir)
	return err == nil
}

// readKustomizationIn reads the overlay's kustomization file inside the repository only.
func readKustomizationIn(repoDir, rel string) (string, []byte, error) {
	for _, n := range KustomizationNames {
		b, err := repofs.ReadFile(repoDir, filepath.Join(rel, n))
		if err == nil {
			return n, b, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", nil, fmt.Errorf("read %s: %w", n, err)
		}
	}
	return "", nil, fmt.Errorf("no kustomization file in %s", rel)
}

func readKustomization(dir string) (string, []byte, error) {
	for _, n := range KustomizationNames {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err == nil {
			return n, b, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", nil, fmt.Errorf("read %s: %w", n, err)
		}
	}
	return "", nil, fmt.Errorf("no kustomization file in %s", dir)
}

// incomingName strips the overlay's own namePrefix/nameSuffix from a rendered name: kustomize
// applies them after the overlay's patches, which must use the name the resource arrives with.
func incomingName(kSrc []byte, rendered string) string {
	docs, err := yamledit.ParseDocs(kSrc)
	if err != nil || len(docs) == 0 {
		return rendered
	}
	name := rendered
	if p := yamledit.LookupPath(docs[0], "namePrefix"); p != nil && p.Value != "" && strings.HasPrefix(name, p.Value) {
		name = strings.TrimPrefix(name, p.Value)
	}
	if s := yamledit.LookupPath(docs[0], "nameSuffix"); s != nil && s.Value != "" && strings.HasSuffix(name, s.Value) {
		name = strings.TrimSuffix(name, s.Value)
	}
	if name == "" {
		return rendered
	}
	return name
}

// listPatchFiles returns local file paths from `patches[].path` and `patchesStrategicMerge`.
// Entries with a `target:` are included (trikor registers its own patches that way); coversAll
// later keeps only files that are strategic-merge patches for the workload.
func listPatchFiles(kSrc []byte) ([]string, error) {
	docs, err := yamledit.ParseDocs(kSrc)
	if err != nil || len(docs) == 0 {
		return nil, err
	}
	var out []string
	if p := yamledit.LookupPath(docs[0], "patches"); p != nil && p.Kind == yaml.SequenceNode {
		for _, item := range p.Content {
			if path := yamledit.Lookup(item, "path"); path != nil {
				out = append(out, path.Value)
			}
		}
	}
	if p := yamledit.LookupPath(docs[0], "patchesStrategicMerge"); p != nil && p.Kind == yaml.SequenceNode {
		for _, item := range p.Content {
			if item.Kind == yaml.ScalarNode && !strings.Contains(item.Value, "\n") {
				out = append(out, item.Value)
			}
		}
	}
	return out, nil
}

// coversAll reports whether src patches this workload with a resources block for every changed container.
func coversAll(src []byte, rec domain.Recommendation) bool {
	docs, err := yamledit.ParseDocs(src)
	if err != nil {
		return false
	}
	for _, c := range rec.Containers {
		if c.Current == c.Proposed {
			continue
		}
		if _, err := yamledit.WorkloadContainerResources(docs, string(rec.Workload.Kind), rec.Workload.Name, rec.Workload.Namespace, c.Container); err != nil {
			return false
		}
	}
	return true
}

// PatchFileName is the file trikor creates in an overlay for a workload.
func PatchFileName(w domain.WorkloadRef) string {
	return fmt.Sprintf("trikor-%s-%s.yaml", strings.ToLower(string(w.Kind)), w.Name)
}

// NewPatch renders a strategic-merge patch with the changed values. A removed value is
// written as null, which deletes the key in a strategic merge.
func NewPatch(rec domain.Recommendation) []byte {
	var b strings.Builder
	w := rec.Workload
	fmt.Fprintf(&b, "# Managed by trikor: resource rightsizing for %s/%s.\napiVersion: apps/v1\nkind: %s\nmetadata:\n  name: %s\nspec:\n  template:\n    spec:\n      containers:\n", w.Namespace, w.Name, w.Kind, w.Name)
	for _, c := range rec.Containers {
		if c.Current == c.Proposed {
			continue
		}
		fmt.Fprintf(&b, "      - name: %s\n        resources:\n", c.Container)
		writeGroup(&b, "requests", [][3]string{
			field("cpu", c.Current.CPURequestMilli, c.Proposed.CPURequestMilli, yamledit.FormatCPU),
			field("memory", c.Current.MemRequestBytes, c.Proposed.MemRequestBytes, yamledit.FormatMem),
		})
		writeGroup(&b, "limits", [][3]string{
			field("cpu", c.Current.CPULimitMilli, c.Proposed.CPULimitMilli, yamledit.FormatCPU),
			field("memory", c.Current.MemLimitBytes, c.Proposed.MemLimitBytes, yamledit.FormatMem),
		})
	}
	return []byte(b.String())
}

// field returns {key, value, "changed"} or zero if unchanged.
func field(key string, cur, prop int64, format func(int64) string) [3]string {
	switch {
	case cur == prop:
		return [3]string{}
	case prop == 0:
		return [3]string{key, "null", "y"}
	default:
		return [3]string{key, format(prop), "y"}
	}
}

func writeGroup(b *strings.Builder, group string, fs [][3]string) {
	header := false
	for _, f := range fs {
		if f[2] == "" {
			continue
		}
		if !header {
			fmt.Fprintf(b, "          %s:\n", group)
			header = true
		}
		fmt.Fprintf(b, "            %s: %s\n", f[0], f[1])
	}
}

// AddPatch registers file under `patches:` in a kustomization, editing text minimally. The entry
// carries a `target:` (kind + name, no namespace) so the patch applies however the resource got
// its namespace: declared in the base, set by this overlay, or left for the deploy tool.
func AddPatch(kSrc []byte, file, kind, name string) ([]byte, error) {
	if err := yamledit.CheckLineBreaks(kSrc); err != nil {
		return nil, err
	}
	docs, err := yamledit.ParseDocs(kSrc)
	if err != nil {
		return nil, err
	}
	eol := yamledit.EOL(kSrc)
	entry := func(indent string) string {
		in := indent + "  "
		return indent + "- path: " + file + eol + in + "target:" + eol +
			in + "  kind: " + kind + eol + in + "  name: " + name + eol
	}
	var p *yaml.Node
	if len(docs) > 0 {
		p = yamledit.LookupPath(docs[0], "patches")
	}
	if p == nil {
		text := "patches:" + eol + entry("")
		pos, needEOL := len(kSrc), len(kSrc) > 0 && kSrc[len(kSrc)-1] != '\n'
		if root := firstKey(docs); root != nil {
			// end of the first document, not of the file (a trailing `---` starts another one)
			pos, needEOL = yamledit.AfterBlock(kSrc, root.Line, root.Column-1, false)
		}
		if needEOL {
			text = eol + text
		}
		return slices.Concat(kSrc[:pos], []byte(text), kSrc[pos:]), nil
	}
	if p.Kind != yaml.SequenceNode || p.Style&yaml.FlowStyle != 0 || len(p.Content) == 0 {
		return nil, fmt.Errorf("patches is not a non-empty block list: %w", yamledit.ErrUnsupported)
	}
	line := p.Content[0].Line
	first := strings.SplitAfter(string(kSrc), "\n")[line-1]
	dash := strings.Index(first, "-")
	if dash < 0 || strings.TrimSpace(first[:dash]) != "" {
		return nil, fmt.Errorf("cannot find list indentation for patches: %w", yamledit.ErrUnsupported)
	}
	text := entry(first[:dash])
	// AfterBlock reads text, so an inline `patch: |-` block is skipped to its last line.
	pos, needEOL := yamledit.AfterBlock(kSrc, line, dash, true)
	if needEOL {
		text = eol + text
	}
	return slices.Concat(kSrc[:pos], []byte(text), kSrc[pos:]), nil
}

// firstKey is the first key of the first document's top-level mapping, or nil.
func firstKey(docs []*yaml.Node) *yaml.Node {
	if len(docs) == 0 {
		return nil
	}
	root := docs[0]
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode || len(root.Content) == 0 {
		return nil
	}
	return root.Content[0]
}

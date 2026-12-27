package flux

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/quantity"
	"github.com/trikorai/trikor/internal/repofs"
)

// locateInline handles a HelmRelease whose chart cannot be rendered from this repo (OCI, Helm
// repository, chartRef) or whose inline spec.values override the chart's key. The resources then
// live in the HelmRelease's own file, found through the Flux Kustomization that applied it.
// Without rendering the chart, a block is trusted only when its key is the container's name and
// its values equal what the cluster runs, and exactly one block in the release qualifies.
// why says why the chart path was not used, for error messages.
func (l *Locator) locateInline(ctx context.Context, hr *unstructured.Unstructured, w domain.Workload, why string) (*domain.SourceLocation, error) {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%s: %s, so resources must come from inline spec.values: %s: %w", describe(hr), why, fmt.Sprintf(format, args...), yamledit.ErrUnsupported)
	}
	name := hr.GetLabels()[KustomizeNameLabel]
	if name == "" {
		return nil, fail("the HelmRelease was not applied by a Flux Kustomization, so its file in Git is unknown")
	}
	ns := hr.GetLabels()[KustomizeNamespaceLabel]
	k, err := l.find(ctx, KustomizationGVR, name, ns)
	if err != nil {
		return nil, err
	}
	if k == nil {
		return nil, fail("Kustomization %s/%s not found", ns, name)
	}
	src, _, _ := unstructured.NestedMap(k.Object, "spec", "sourceRef")
	gr, ours, err := l.gitSource(ctx, k, src)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", describe(k), err)
	}
	if !ours {
		return nil, nil
	}
	specPath, _, _ := unstructured.NestedString(k.Object, "spec", "path")
	scope := repoPath(specPath)

	hits, err := findHelmRelease(filepath.Join(l.RepoDir, scope), hr.GetName(), hr.GetNamespace())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", describe(hr), err)
	}
	switch len(hits) {
	case 0:
		return nil, fail("HelmRelease %s not found under %s", hr.GetName(), scope)
	case 1:
	default:
		return nil, fail("%d HelmRelease documents named %s under %s", len(hits), hr.GetName(), scope)
	}
	hit := hits[0]
	rel, err := filepath.Rel(l.RepoDir, hit.file)
	if err != nil {
		return nil, err
	}
	loc := domain.SourceLocation{
		RepoURL: l.RepoURL, Revision: revision(gr), Strategy: "flux",
		FilePath: filepath.ToSlash(rel), Format: domain.HelmValues, YAMLPaths: map[string]string{},
	}
	values, _ := hit.doc["spec"].(map[string]any)["values"].(map[string]any)
	for _, c := range w.Containers {
		paths := matchBlocks(values, "spec.values", c)
		if len(paths) > 1 {
			return nil, fail("%d blocks for container %s match what the cluster runs (%s)", len(paths), c.Name, strings.Join(paths, ", "))
		}
		if len(paths) == 1 {
			// The patcher and validator pick the document by path; it must be this one.
			if n, err := yamledit.PathNode(hit.docs, paths[0]); err != nil || n != yamledit.LookupPath(hit.docs[hit.index], paths[0]) {
				return nil, fail("%s is also set in another document of %s", paths[0], loc.FilePath)
			}
			loc.YAMLPaths[c.Name] = paths[0]
		}
	}
	if n := len(loc.YAMLPaths); n > 0 && n < len(w.Containers) && l.Pull != nil {
		// Some containers have a keyed block and some do not: render the chart for all of them.
		if c, err := l.chartOf(ctx, hr); err == nil && c != nil {
			loc.YAMLPaths = map[string]string{}
			return l.probeRemote(ctx, hr, c, hit, loc, w, fail)
		}
	}
	if len(loc.YAMLPaths) == 0 {
		// No block is keyed by a container's name. With the chart itself (pulled when
		// helm.pullRemoteCharts is on), rendering proves which key controls each container.
		if l.Pull == nil {
			hint := ""
			if remoteSource(hr) {
				hint = "; enable helm.pullRemoteCharts to let trikor download the chart and prove which key controls each container (off by default)"
			}
			return nil, fail("no block in %s is keyed by a container name and matches what the cluster runs%s", loc.FilePath, hint)
		}
		c, err := l.chartOf(ctx, hr)
		if err != nil {
			return nil, fail("%v", err)
		}
		if c != nil {
			return l.probeRemote(ctx, hr, c, hit, loc, w, fail)
		}
		return nil, fail("no block in %s is keyed by a container name and matches what the cluster runs", loc.FilePath)
	}
	return &loc, nil
}

type releaseDoc struct {
	file  string
	docs  []*yaml.Node
	index int
	doc   map[string]any
}

// findHelmRelease returns every HelmRelease document named name under dir. A document without a
// namespace matches (kustomize or Flux sets it); one with another namespace does not.
func findHelmRelease(dir, name, ns string) ([]releaseDoc, error) {
	var out []releaseDoc
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil // the Kustomization path is not in this checkout
	}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != dir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if ext := filepath.Ext(path); repofs.IsSymlink(d) || (ext != ".yaml" && ext != ".yml") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		docs, err := yamledit.ParseDocs(src)
		if err != nil {
			return nil // templated or not YAML: cannot be the release's file
		}
		for i, n := range docs {
			var m map[string]any
			if n.Decode(&m) != nil || !isHelmRelease(m, name, ns) {
				continue
			}
			out = append(out, releaseDoc{file: path, docs: docs, index: i, doc: m})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("search %s: %w", dir, err)
	}
	return out, nil
}

func isHelmRelease(m map[string]any, name, ns string) bool {
	api, _ := m["apiVersion"].(string)
	meta, _ := m["metadata"].(map[string]any)
	docNS, _ := meta["namespace"].(string)
	return m["kind"] == "HelmRelease" && strings.HasPrefix(api, "helm.toolkit.fluxcd.io/") &&
		meta["name"] == name && (docNS == "" || docNS == ns)
}

// matchBlocks returns the paths of every "<container>.resources" map under m whose cpu/memory
// values equal c.Current. Keys containing "." cannot be written as a path and are skipped.
func matchBlocks(m map[string]any, prefix string, c domain.Container) []string {
	var out []string
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		child, ok := m[k].(map[string]any)
		if !ok || strings.Contains(k, ".") {
			continue
		}
		p := prefix + "." + k
		if k == c.Name {
			if res, ok := child["resources"].(map[string]any); ok && resourcesEqual(res, c.Current) {
				out = append(out, p+".resources")
			}
		}
		out = append(out, matchBlocks(child, p, c)...)
	}
	return out
}

// resourcesEqual reports whether a resources map sets at least one cpu/memory value and all four
// equal cur (absent = 0). Unparseable values (e.g. ${VAR} substitutions) never match.
func resourcesEqual(res map[string]any, cur domain.Resources) bool {
	var got domain.Resources
	set := false
	for _, f := range []struct {
		group, key string
		milli      bool
		dst        *int64
	}{
		{"requests", "cpu", true, &got.CPURequestMilli},
		{"limits", "cpu", true, &got.CPULimitMilli},
		{"requests", "memory", false, &got.MemRequestBytes},
		{"limits", "memory", false, &got.MemLimitBytes},
	} {
		g, _ := res[f.group].(map[string]any)
		v, ok := g[f.key]
		if !ok || v == nil {
			continue
		}
		q, err := quantity.Parse(fmt.Sprint(v))
		if err != nil {
			return false
		}
		set = true
		if f.milli {
			*f.dst = q.MilliValue()
		} else {
			*f.dst = q.Value()
		}
	}
	return set && got == cur
}

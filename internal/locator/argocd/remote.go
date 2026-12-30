package argocd

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/locator/helmprobe"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/repofs"
)

// maxManifestBytes bounds the files read while looking for an Application manifest.
const maxManifestBytes = 1 << 20

// remoteChart is a source that installs a chart from a Helm or OCI repository.
type remoteChart struct {
	repoURL, name, version, release string
	helm                            map[string]any // the source's helm section
}

func chartSource(app *unstructured.Unstructured, src map[string]any) *remoteChart {
	name, _ := src["chart"].(string)
	if name == "" {
		return nil
	}
	c := &remoteChart{name: name}
	c.repoURL, _ = src["repoURL"].(string)
	c.version, _ = src["targetRevision"].(string)
	c.helm, _ = src["helm"].(map[string]any)
	c.release, _ = c.helm["releaseName"].(string)
	if c.release == "" {
		c.release = app.GetName()
	}
	return c
}

// unsupported wraps a refusal so callers can tell it from a failure.
func unsupported(app, format string, args ...any) error {
	return fmt.Errorf("argocd app %s: %s: %w", app, fmt.Sprintf(format, args...), yamledit.ErrUnsupported)
}

// pull checks the chart reference itself, then downloads the chart (only when enabled).
func (l *Locator) pull(ctx context.Context, app string, c *remoteChart) (string, error) {
	if l.Pull == nil {
		return "", unsupported(app, "uses remote Helm chart %s from %s; enable helm.pullRemoteCharts to let trikor download it (it is off by default)", c.name, c.repoURL)
	}
	if err := helmprobe.ValidateChartRef(c.repoURL, c.name, c.version); err != nil {
		return "", unsupported(app, "%v", err)
	}
	dir, err := l.Pull.Pull(ctx, c.repoURL, c.name, c.version)
	if err != nil {
		return "", fmt.Errorf("argocd app %s: %w", app, err)
	}
	return dir, nil
}

// remoteInline handles a single-source Application with a remote chart: the values live inline
// in the Application manifest committed in this repo, which is the file trikor edits.
func (l *Locator) remoteInline(ctx context.Context, live *unstructured.Unstructured, w domain.Workload) (*domain.SourceLocation, error) {
	name := live.GetName()
	file, doc, appDoc, err := l.findManifest(name, live.GetNamespace())
	if err != nil || appDoc == nil {
		return nil, err // not committed here (UI, CLI or ApplicationSet): other locators may know
	}
	srcNode := yamledit.LookupPath(appDoc, "spec.source")
	var src map[string]any
	if srcNode == nil || srcNode.Decode(&src) != nil {
		return nil, unsupported(name, "the committed manifest %s has no spec.source", file)
	}
	c := chartSource(live, src)
	if c == nil {
		return nil, unsupported(name, "the committed manifest %s does not install a chart", file)
	}
	if vf, _ := c.helm["valueFiles"].([]any); len(vf) > 0 {
		return nil, unsupported(name, "value files inside the remote chart %s are not supported", c.name)
	}
	str, hasStr := c.helm["values"].(string)
	obj, hasObj := c.helm["valuesObject"].(map[string]any)
	if hasStr && hasObj {
		return nil, unsupported(name, "sets both helm.values and helm.valuesObject; which one wins for resources is unclear")
	}
	inline := "" // the values ArgoCD passes last (highest precedence)
	switch {
	case hasStr:
		inline = str
	case hasObj:
		b, err := yaml.Marshal(obj)
		if err != nil {
			return nil, fmt.Errorf("argocd app %s: encode valuesObject: %w", name, err)
		}
		inline = string(b)
	}
	chartDir, err := l.pull(ctx, name, c)
	if err != nil {
		return nil, err
	}
	valuesPath, format := "spec.source.helm.valuesObject", domain.HelmValues
	if hasStr {
		valuesPath, format = "spec.source.helm.values", domain.HelmValuesInline
	}
	loc := &domain.SourceLocation{
		RepoURL: l.RepoURL, FilePath: file, Format: format, Strategy: "argocd", YAMLPaths: map[string]string{},
		Chart: &domain.ChartRef{RepoURL: c.repoURL, Name: c.name, Version: c.version, Release: c.release,
			Namespace: releaseNamespace(live, w), Inline: &domain.InlineValues{Document: doc, Path: valuesPath}},
	}
	var paramErr error // checkParameters' refusal is returned as is, not wrapped
	err = helmprobe.FindInline(ctx, l.Helm, c.release, chartDir, []byte(inline), w.Ref, containerNames(w), func(ct, path string) error {
		if paramErr = checkParameters(name, c.helm, path); paramErr != nil {
			return paramErr
		}
		if format == domain.HelmValues {
			loc.YAMLPaths[ct] = valuesPath + "." + path
		} else {
			loc.YAMLPaths[ct] = path
		}
		return nil
	})
	if paramErr != nil {
		return nil, paramErr
	}
	if err != nil {
		return nil, fmt.Errorf("argocd app %s: %w", name, err)
	}
	return loc, nil
}

// remoteMultiSource handles an Application whose chart comes from a Helm or OCI repository and
// whose values files come from this repo through a `ref` source ($<ref>/path).
func (l *Locator) remoteMultiSource(ctx context.Context, live *unstructured.Unstructured, ref, revision string, w domain.Workload) (*domain.SourceLocation, error) {
	name := live.GetName()
	sources, _, _ := unstructured.NestedSlice(live.Object, "spec", "sources")
	var c *remoteChart
	for _, s := range sources {
		m, _ := s.(map[string]any)
		cs := chartSource(live, m)
		if cs == nil {
			continue
		}
		if files, _ := cs.helm["valueFiles"].([]any); len(files) > 0 {
			if c != nil {
				return nil, unsupported(name, "several chart sources use values from this repo")
			}
			c = cs
		}
	}
	if c == nil {
		return nil, nil // the ref is not used for chart values
	}
	var repoFiles, rels []string
	prefix := "$" + ref + "/"
	for _, f := range c.helm["valueFiles"].([]any) {
		s, _ := f.(string)
		switch {
		case strings.HasPrefix(s, prefix):
			repoFiles = append(repoFiles, filepath.ToSlash(filepath.Clean(strings.TrimPrefix(s, prefix))))
		case strings.HasPrefix(s, "$"):
			return nil, unsupported(name, "values file %s comes from another source's ref", s)
		default:
			return nil, unsupported(name, "value files inside the remote chart %s are not supported (%s)", c.name, s)
		}
	}
	for _, f := range repoFiles {
		if filepath.IsAbs(f) || !filepath.IsLocal(filepath.FromSlash(f)) { // also "..", "" and "."
			return nil, unsupported(name, "values file %s is outside the repo", f)
		}
	}
	if err := checkInlineDoesNotSet(name, c.helm); err != nil {
		return nil, err
	}
	chartDir, err := l.pull(ctx, name, c)
	if err != nil {
		return nil, err
	}
	editable := map[string]string{} // chart-relative → repo-relative
	for _, f := range repoFiles {
		rel, err := filepath.Rel(chartDir, filepath.Join(l.RepoDir, filepath.FromSlash(f)))
		if err != nil {
			return nil, fmt.Errorf("argocd app %s: %w", name, err)
		}
		rels = append(rels, rel)
		editable[rel] = f
	}
	loc := &domain.SourceLocation{
		RepoURL: l.RepoURL, Revision: revision, Format: domain.HelmValues, Strategy: "argocd", YAMLPaths: map[string]string{},
		Chart: &domain.ChartRef{RepoURL: c.repoURL, Name: c.name, Version: c.version, Release: c.release, Namespace: releaseNamespace(live, w), ValueFiles: repoFiles},
	}
	for _, ct := range w.Containers {
		res, err := helmprobe.FindIn(ctx, l.Helm, c.release, chartDir, rels, func(f string) bool { _, ok := editable[f]; return ok }, w.Ref, ct.Name)
		if err != nil {
			return nil, fmt.Errorf("argocd app %s: %w", name, err)
		}
		if err := checkParameters(name, c.helm, res.Path); err != nil {
			return nil, err
		}
		file := editable[res.ValuesFile]
		if loc.FilePath != "" && loc.FilePath != file {
			return nil, unsupported(name, "containers set in different values files (%s, %s)", loc.FilePath, file)
		}
		loc.FilePath = file
		loc.YAMLPaths[ct.Name] = res.Path
	}
	return loc, nil
}

// checkParameters refuses helm.parameters that touch the resources key: they override values.
func checkParameters(app string, helm map[string]any, path string) error {
	params, _ := helm["parameters"].([]any)
	for _, p := range params {
		m, _ := p.(map[string]any)
		n, _ := m["name"].(string)
		if n == path || strings.HasPrefix(n, path+".") || strings.HasPrefix(path, n+".") {
			return unsupported(app, "helm parameter %s overrides %s", n, path)
		}
	}
	return nil
}

// checkInlineDoesNotSet: in a multi-source app, inline values would override the repo's files.
func checkInlineDoesNotSet(app string, helm map[string]any) error {
	if s, _ := helm["values"].(string); strings.TrimSpace(s) != "" {
		return unsupported(app, "the chart source also sets inline helm.values, which override the repo's values files")
	}
	if o, _ := helm["valuesObject"].(map[string]any); len(o) > 0 {
		return unsupported(app, "the chart source also sets helm.valuesObject, which overrides the repo's values files")
	}
	return nil
}

// findManifest finds the committed Application manifest: kind Application, this name, and this
// namespace (or none). It returns the repo-relative file, the document index and its node.
// Several matches are refused rather than guessed at.
// manifestDocs reads path's YAML documents (their root nodes), or nothing for a file that is not
// a readable, non-symlinked .yaml/.yml under maxManifestBytes.
func manifestDocs(path string, d fs.DirEntry) []*yaml.Node {
	ext := filepath.Ext(path)
	if repofs.IsSymlink(d) || (ext != ".yaml" && ext != ".yml") {
		return nil
	}
	info, err := d.Info()
	if err != nil || info.Size() > maxManifestBytes {
		return nil
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	docs, err := yamledit.ParseDocs(src)
	if err != nil {
		return nil // not YAML trikor can read: not an Application either
	}
	roots := make([]*yaml.Node, 0, len(docs))
	for _, dn := range docs {
		if dn.Kind == yaml.DocumentNode && len(dn.Content) == 1 {
			dn = dn.Content[0]
		}
		roots = append(roots, dn)
	}
	return roots
}

// isApplication: root is the ArgoCD Application name (in namespace, when the manifest sets one).
func isApplication(root *yaml.Node, name, namespace string) bool {
	api := yamledit.Lookup(root, "apiVersion")
	if v := yamledit.Lookup(root, "kind"); v == nil || v.Value != "Application" || api == nil || !strings.HasPrefix(api.Value, "argoproj.io/") {
		return false
	}
	if n := yamledit.LookupPath(root, "metadata.name"); n == nil || n.Value != name {
		return false
	}
	ns := yamledit.LookupPath(root, "metadata.namespace")
	return ns == nil || ns.Value == namespace
}

func (l *Locator) findManifest(name, namespace string) (file string, doc int, node *yaml.Node, err error) {
	type match struct {
		file string
		doc  int
		node *yaml.Node
	}
	var found []match
	walkErr := filepath.WalkDir(l.RepoDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // unreadable entries are skipped, not fatal
		}
		if d.IsDir() {
			if path != l.RepoDir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		for i, root := range manifestDocs(path, d) {
			if !isApplication(root, name, namespace) {
				continue
			}
			rel, _ := filepath.Rel(l.RepoDir, path)
			found = append(found, match{filepath.ToSlash(rel), i, root})
		}
		return nil
	})
	switch {
	case walkErr != nil:
		return "", 0, nil, fmt.Errorf("search the repo for Application %s: %w", name, walkErr)
	case len(found) == 0:
		return "", 0, nil, nil
	case len(found) > 1:
		files := make([]string, 0, len(found))
		for _, f := range found {
			files = append(files, f.file)
		}
		return "", 0, nil, unsupported(name, "the Application manifest is ambiguous: committed in %v", files)
	}
	return found[0].file, found[0].doc, found[0].node, nil
}

func containerNames(w domain.Workload) []string {
	out := make([]string, 0, len(w.Containers))
	for _, c := range w.Containers {
		out = append(out, c.Name)
	}
	return out
}

// Package flux locates a workload's source through Flux Kustomization / HelmRelease and
// GitRepository CRs (read-only; docs/architecture.md §9).
package flux

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/trikorai/trikor/internal/kubelist"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/locator/helmprobe"
	"github.com/trikorai/trikor/internal/locator/search"
	"github.com/trikorai/trikor/internal/patcher/kustomize"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/repofs"
	"github.com/trikorai/trikor/internal/repourl"
)

// Current Flux API versions. Older versions are tried when these are not served (see versions).
var (
	KustomizationGVR = schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	HelmReleaseGVR   = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
	GitRepositoryGVR = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"}
)

// Labels Flux's controllers put on the objects they apply.
const (
	KustomizeNameLabel      = "kustomize.toolkit.fluxcd.io/name"
	KustomizeNamespaceLabel = "kustomize.toolkit.fluxcd.io/namespace"
	HelmNameLabel           = "helm.toolkit.fluxcd.io/name"
	HelmNamespaceLabel      = "helm.toolkit.fluxcd.io/namespace"
)

const gitRepositoryKind = "GitRepository"

// versions lists the API versions to try for g, newest first.
func versions(g schema.GroupVersionResource) []schema.GroupVersionResource {
	older := map[schema.GroupVersionResource][]string{
		KustomizationGVR:  {"v1beta2"},
		HelmReleaseGVR:    {"v2beta2", "v2beta1"},
		GitRepositoryGVR:  {"v1beta2"},
		HelmRepositoryGVR: {"v1beta2"},
		OCIRepositoryGVR:  {"v1beta2"},
	}[g]
	out := []schema.GroupVersionResource{g}
	for _, v := range older {
		out = append(out, schema.GroupVersionResource{Group: g.Group, Version: v, Resource: g.Resource})
	}
	return out
}

// Locator maps workloads to {repo, path} via Flux CRs, then resolves the exact file in RepoDir.
type Locator struct {
	Client  dynamic.Interface
	RepoDir string // local clone of RepoURL
	RepoURL string // only GitRepositories pointing at this repo are handled
	Helm    helmprobe.Renderer
	// Pull downloads remote charts (OCIRepository, HelmRepository) so the probe can render them;
	// nil = helm.pullRemoteCharts is off and such releases are refused unless a block is keyed by
	// the container's name.
	Pull helmprobe.Puller
	// Search is the clone's shared manifest index (nil = each search walks the repo).
	Search *search.Index

	lists     map[schema.GroupVersionResource][]unstructured.Unstructured // cached per run
	forbidden map[schema.GroupVersionResource]bool                        // lists refused by RBAC
}

// Name implements locator.Locator.
func (l *Locator) Name() string { return "flux" }

// Locate implements locator.Locator.
func (l *Locator) Locate(ctx context.Context, w domain.Workload) (*domain.SourceLocation, error) {
	if name := w.Labels[KustomizeNameLabel]; name != "" {
		k, err := l.find(ctx, KustomizationGVR, name, w.Labels[KustomizeNamespaceLabel])
		if err != nil {
			return nil, err
		}
		if k != nil {
			return l.locateKustomization(ctx, k, w)
		}
	}
	if name := w.Labels[HelmNameLabel]; name != "" {
		hr, err := l.find(ctx, HelmReleaseGVR, name, w.Labels[HelmNamespaceLabel])
		if err != nil {
			return nil, err
		}
		if hr != nil {
			return l.locateHelmRelease(ctx, hr, w)
		}
	}
	k, err := l.inInventory(ctx, w.Ref)
	if err != nil || k == nil {
		return nil, err
	}
	return l.locateKustomization(ctx, k, w)
}

// list returns every object of g, trying older API versions when the current one is not served.
// A missing CRD or no permission is "Flux not here", not an error.
func (l *Locator) list(ctx context.Context, g schema.GroupVersionResource) ([]unstructured.Unstructured, error) {
	if items, ok := l.lists[g]; ok {
		return items, nil
	}
	var items []unstructured.Unstructured
	for _, v := range versions(g) {
		all, err := kubelist.All(ctx, metav1.ListOptions{}, l.Client.Resource(v).Namespace(metav1.NamespaceAll).List, func(l *unstructured.UnstructuredList) []unstructured.Unstructured { return l.Items })
		if apierrors.IsNotFound(err) {
			continue
		}
		if apierrors.IsForbidden(err) {
			if l.forbidden == nil {
				l.forbidden = map[schema.GroupVersionResource]bool{}
			}
			l.forbidden[g] = true
			break
		}
		if err != nil {
			return nil, fmt.Errorf("list flux %s: %w", g.Resource, err)
		}
		items = all
		break
	}
	if l.lists == nil {
		l.lists = map[schema.GroupVersionResource][]unstructured.Unstructured{}
	}
	l.lists[g] = items
	return items, nil
}

// find returns the object named name (in namespace ns when given), nil when absent,
// and an error when several namespaces hold that name and the labels cannot tell them apart.
func (l *Locator) find(ctx context.Context, g schema.GroupVersionResource, name, ns string) (*unstructured.Unstructured, error) {
	items, err := l.list(ctx, g)
	if err != nil {
		return nil, err
	}
	var found []*unstructured.Unstructured
	for i := range items {
		if items[i].GetName() == name && (ns == "" || items[i].GetNamespace() == ns) {
			found = append(found, &items[i])
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return found[0], nil
	default:
		return nil, fmt.Errorf("flux %s %q is ambiguous: it exists in %d namespaces and the workload carries no namespace label", g.Resource, name, len(found))
	}
}

// inInventory finds the Kustomization whose status.inventory lists the workload
// (entry ids look like "<namespace>_<name>_apps_Deployment").
func (l *Locator) inInventory(ctx context.Context, ref domain.WorkloadRef) (*unstructured.Unstructured, error) {
	items, err := l.list(ctx, KustomizationGVR)
	if err != nil {
		return nil, err
	}
	id := fmt.Sprintf("%s_%s_apps_%s", ref.Namespace, ref.Name, ref.Kind)
	for i := range items {
		entries, _, _ := unstructured.NestedSlice(items[i].Object, "status", "inventory", "entries")
		for _, e := range entries {
			if m, ok := e.(map[string]any); ok && m["id"] == id {
				return &items[i], nil
			}
		}
	}
	return nil, nil
}

// gitSource resolves owner's sourceRef to a GitRepository. ours is false when it points at another repo.
func (l *Locator) gitSource(ctx context.Context, owner *unstructured.Unstructured, src map[string]any) (gr *unstructured.Unstructured, ours bool, err error) {
	kind, _ := src["kind"].(string)
	name, _ := src["name"].(string)
	if kind != gitRepositoryKind {
		return nil, false, fmt.Errorf("source is %s %q, not a GitRepository (only Git sources map to a repo): %w", kind, name, yamledit.ErrUnsupported)
	}
	ns, _ := src["namespace"].(string)
	if ns == "" {
		ns = owner.GetNamespace()
	}
	items, err := l.list(ctx, GitRepositoryGVR)
	if err != nil {
		return nil, false, err
	}
	for i := range items {
		if items[i].GetName() == name && items[i].GetNamespace() == ns {
			url, _, _ := unstructured.NestedString(items[i].Object, "spec", "url")
			return &items[i], repourl.Same(url, l.RepoURL), nil
		}
	}
	return nil, false, fmt.Errorf("GitRepository %s/%s not found", ns, name)
}

// revision returns the pinned ref of a GitRepository: commit, then tag, then branch.
func revision(gr *unstructured.Unstructured) string {
	for _, f := range []string{"commit", "tag", "branch"} {
		if v, _, _ := unstructured.NestedString(gr.Object, "spec", "ref", f); v != "" {
			return v
		}
	}
	return ""
}

func describe(o *unstructured.Unstructured) string {
	return fmt.Sprintf("flux %s %s/%s", strings.ToLower(o.GetKind()), o.GetNamespace(), o.GetName())
}

// repoPath turns a CR path ("./apps/prod", "apps/prod", "") into a clean repo-relative path
// that cannot escape the repo ("." for the root).
func repoPath(p string) string {
	rel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+p)), "/")
	if rel == "" {
		return "."
	}
	return rel
}

func (l *Locator) locateKustomization(ctx context.Context, k *unstructured.Unstructured, w domain.Workload) (*domain.SourceLocation, error) {
	src, _, _ := unstructured.NestedMap(k.Object, "spec", "sourceRef")
	gr, ours, err := l.gitSource(ctx, k, src)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", describe(k), err)
	}
	if !ours {
		return nil, nil // managed from another repo; let other locators try
	}
	specPath, _, _ := unstructured.NestedString(k.Object, "spec", "path")
	path := repoPath(specPath)
	if err := repofs.Check(l.RepoDir, filepath.FromSlash(path)); err != nil {
		return nil, fmt.Errorf("%s: path %q is outside the repo: %w", describe(k), specPath, yamledit.ErrUnsupported)
	}
	base := domain.SourceLocation{RepoURL: l.RepoURL, Revision: revision(gr), Strategy: "flux"}

	if kustomize.IsOverlayIn(l.RepoDir, filepath.FromSlash(path)) {
		base.FilePath, base.Format = path, domain.Kustomize
		return &base, nil
	}
	loc, err := search.Locator{RepoDir: l.RepoDir, Scope: path, Strategy: "flux", Index: l.Search}.Locate(ctx, w)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", describe(k), err)
	}
	if loc == nil {
		return nil, fmt.Errorf("%s: %s not found under %s", describe(k), w.Ref, path)
	}
	loc.RepoURL, loc.Revision = l.RepoURL, base.Revision
	return loc, nil
}

func (l *Locator) locateHelmRelease(ctx context.Context, hr *unstructured.Unstructured, w domain.Workload) (*domain.SourceLocation, error) {
	if pr, _, _ := unstructured.NestedSlice(hr.Object, "spec", "postRenderers"); len(pr) > 0 {
		return nil, fmt.Errorf("%s: spec.postRenderers can change the rendered resources, which trikor does not model: %w", describe(hr), yamledit.ErrUnsupported)
	}
	chart, _, _ := unstructured.NestedMap(hr.Object, "spec", "chart", "spec")
	if chart == nil {
		return l.locateInline(ctx, hr, w, "the chart comes from spec.chartRef, not this repo")
	}
	src, _, _ := unstructured.NestedMap(chart, "sourceRef")
	if kind, _ := src["kind"].(string); kind != gitRepositoryKind {
		from := fmt.Sprintf("%s %v", kind, src["name"])
		if src == nil { // chart.spec.url (OCI by URL), no sourceRef
			from, _ = chart["url"].(string)
		}
		return l.locateInline(ctx, hr, w, fmt.Sprintf("the chart comes from %s, not this repo", from))
	}
	gr, ours, err := l.gitSource(ctx, hr, src)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", describe(hr), err)
	}
	if !ours {
		if hr.GetLabels()[KustomizeNameLabel] == "" {
			return nil, nil // chart and release both managed elsewhere: let other locators try
		}
		return l.locateInline(ctx, hr, w, "the chart comes from another repository")
	}
	chartRel, _ := chart["chart"].(string)
	chartPath := repoPath(chartRel)
	chartDir := filepath.Join(l.RepoDir, chartPath)
	if _, err := os.Stat(filepath.Join(chartDir, "Chart.yaml")); err != nil {
		return nil, fmt.Errorf("%s: no Chart.yaml at %s in the repo: %w", describe(hr), chartPath, yamledit.ErrUnsupported)
	}
	valueFiles, _, _ := unstructured.NestedStringSlice(chart, "valuesFiles")
	for _, f := range valueFiles {
		// Flux resolves valuesFiles against the source root: they must stay inside the repo.
		if filepath.IsAbs(f) || !filepath.IsLocal(filepath.Clean(filepath.FromSlash(f))) {
			return nil, fmt.Errorf("%s: helm values file %q is outside the repo: %w", describe(hr), f, yamledit.ErrUnsupported)
		}
	}
	inline, _, _ := unstructured.NestedMap(hr.Object, "spec", "values")

	loc := domain.SourceLocation{
		RepoURL: l.RepoURL, Revision: revision(gr), Strategy: "flux",
		Format: domain.HelmValues, YAMLPaths: map[string]string{},
	}
	release := releaseName(hr)
	for _, c := range w.Containers {
		res, err := helmprobe.Find(ctx, l.Helm, release, chartDir, valueFiles, w.Ref, c.Name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", describe(hr), err)
		}
		if _, set, _ := unstructured.NestedFieldNoCopy(inline, strings.Split(res.Path, ".")...); set {
			return l.locateInline(ctx, hr, w, fmt.Sprintf("inline spec.values sets %s, overriding the values files", res.Path))
		}
		file := filepath.ToSlash(filepath.Join(chartPath, res.ValuesFile))
		if loc.FilePath != "" && loc.FilePath != file {
			return nil, fmt.Errorf("%s: containers set in different values files (%s, %s): %w", describe(hr), loc.FilePath, file, yamledit.ErrUnsupported)
		}
		loc.FilePath = file
		loc.YAMLPaths[c.Name] = res.Path
	}
	return &loc, nil
}

// releaseName mirrors Flux: spec.releaseName, else "<targetNamespace>-<name>", else the object name.
func releaseName(hr *unstructured.Unstructured) string {
	if r, _, _ := unstructured.NestedString(hr.Object, "spec", "releaseName"); r != "" {
		return r
	}
	if ns, _, _ := unstructured.NestedString(hr.Object, "spec", "targetNamespace"); ns != "" {
		return ns + "-" + hr.GetName()
	}
	return hr.GetName()
}

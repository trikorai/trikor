// Package argocd locates a workload's source through ArgoCD Application CRs (read-only).
package argocd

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

// ApplicationGVR is argoproj.io/v1alpha1 applications.
var ApplicationGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}

// InstanceLabel is the label ArgoCD sets on the resources it manages (default tracking).
const InstanceLabel = "argocd.argoproj.io/instance"

// Locator maps workloads to {repo, path} via Applications, then resolves the exact file in RepoDir.
type Locator struct {
	Client  dynamic.Interface
	RepoDir string // local clone of RepoURL
	RepoURL string // only Applications sourcing from this repo are handled
	Helm    helmprobe.Renderer
	// Pull downloads remote charts (spec.source.chart); nil = helm.pullRemoteCharts is off and
	// such Applications are refused with a hint.
	Pull helmprobe.Puller
	// Search is the clone's shared manifest index (nil = each search walks the repo).
	Search *search.Index

	apps []unstructured.Unstructured // cached per run
	read bool
}

// Name implements locator.Locator.
func (l *Locator) Name() string { return "argocd" }

// Locate implements locator.Locator.
func (l *Locator) Locate(ctx context.Context, w domain.Workload) (*domain.SourceLocation, error) {
	apps, err := l.applications(ctx)
	if err != nil {
		return nil, err
	}
	app := findApp(apps, w)
	if app == nil {
		return nil, nil
	}
	appName := app.GetName()
	src, err := l.pickSource(app)
	if err != nil {
		return nil, fmt.Errorf("argocd app %s: %w", appName, err)
	}
	if src == nil {
		if s, ok, _ := unstructured.NestedMap(app.Object, "spec", "source"); ok && chartSource(app, s) != nil {
			return l.remoteInline(ctx, app, w) // remote chart, values inline in a committed manifest
		}
		return nil, nil // managed from another repo; let other locators try
	}

	path, _, _ := unstructured.NestedString(src, "path")
	if path == "" {
		if ref, _ := src["ref"].(string); ref != "" {
			revision, _ := src["targetRevision"].(string)
			return l.remoteMultiSource(ctx, app, ref, revision, w) // remote chart, values files from here
		}
		return nil, fmt.Errorf("argocd app %s: source has no path or ref: %w", appName, yamledit.ErrUnsupported)
	}
	// spec.source.path comes from the cluster: it must stay inside this repo, symlinks included.
	if filepath.IsAbs(path) || !filepath.IsLocal(filepath.Clean(filepath.FromSlash(path))) || repofs.Check(l.RepoDir, filepath.FromSlash(path)) != nil {
		return nil, fmt.Errorf("argocd app %s: source path %q is outside the repo: %w", appName, path, yamledit.ErrUnsupported)
	}
	revision, _, _ := unstructured.NestedString(src, "targetRevision")
	dir := filepath.Join(l.RepoDir, path)
	base := domain.SourceLocation{RepoURL: l.RepoURL, Revision: revision, Strategy: "argocd"}

	switch {
	case kustomize.IsOverlayIn(l.RepoDir, filepath.FromSlash(path)):
		base.FilePath, base.Format = filepath.ToSlash(path), domain.Kustomize
		return &base, nil
	case fileExists(filepath.Join(dir, "Chart.yaml")):
		return l.helmLocation(ctx, app, src, path, w, base)
	default:
		loc, err := search.Locator{RepoDir: l.RepoDir, Scope: path, Strategy: "argocd", Index: l.Search}.Locate(ctx, w)
		if err != nil || loc != nil {
			if loc != nil {
				loc.RepoURL, loc.Revision = l.RepoURL, revision
			}
			return loc, err
		}
		return nil, fmt.Errorf("argocd app %s: %s not found under %s", appName, w.Ref, path)
	}
}

func (l *Locator) applications(ctx context.Context) ([]unstructured.Unstructured, error) {
	if l.read {
		return l.apps, nil
	}
	apps, err := kubelist.All(ctx, metav1.ListOptions{}, l.Client.Resource(ApplicationGVR).Namespace(metav1.NamespaceAll).List, func(l *unstructured.UnstructuredList) []unstructured.Unstructured { return l.Items })
	switch {
	case apierrors.IsNotFound(err) || apierrors.IsForbidden(err):
		l.apps = nil // ArgoCD not installed or not readable: not an error, just no matches
	case err != nil:
		return nil, fmt.Errorf("list argocd applications: %w", err)
	default:
		l.apps = apps
	}
	l.read = true
	return l.apps, nil
}

// findApp matches by the instance label, else by the app's status.resources list.
func findApp(apps []unstructured.Unstructured, w domain.Workload) *unstructured.Unstructured {
	if inst := w.Labels[InstanceLabel]; inst != "" {
		for i := range apps {
			if apps[i].GetName() == inst {
				return &apps[i]
			}
		}
	}
	for i := range apps {
		res, _, _ := unstructured.NestedSlice(apps[i].Object, "status", "resources")
		for _, r := range res {
			m, ok := r.(map[string]any)
			if ok && m["kind"] == string(w.Ref.Kind) && m["name"] == w.Ref.Name && m["namespace"] == w.Ref.Namespace {
				return &apps[i]
			}
		}
	}
	return nil
}

// pickSource returns the source pointing at RepoURL (spec.source or one of spec.sources).
func (l *Locator) pickSource(app *unstructured.Unstructured) (map[string]any, error) {
	var sources []any
	if s, ok, _ := unstructured.NestedMap(app.Object, "spec", "source"); ok {
		sources = append(sources, s)
	}
	if ss, ok, _ := unstructured.NestedSlice(app.Object, "spec", "sources"); ok {
		sources = append(sources, ss...)
	}
	for _, s := range sources {
		m, ok := s.(map[string]any)
		if !ok {
			continue
		}
		if url, _ := m["repoURL"].(string); repourl.Same(url, l.RepoURL) {
			return m, nil
		}
	}
	return nil, nil
}

func (l *Locator) helmLocation(ctx context.Context, app *unstructured.Unstructured, src map[string]any, path string, w domain.Workload, loc domain.SourceLocation) (*domain.SourceLocation, error) {
	valueFiles, _, _ := unstructured.NestedStringSlice(src, "helm", "valueFiles")
	for _, f := range valueFiles {
		if strings.HasPrefix(f, "$") {
			return nil, fmt.Errorf("argocd app %s: multi-source value file %q is not supported: %w", app.GetName(), f, yamledit.ErrUnsupported)
		}
		// ArgoCD resolves valueFiles against the source path, so ../ is fine as long as the result
		// stays inside the repo (as ArgoCD itself requires); anything else is never read.
		if filepath.IsAbs(f) || !filepath.IsLocal(filepath.Join(filepath.FromSlash(path), filepath.FromSlash(f))) {
			return nil, fmt.Errorf("argocd app %s: helm values file %q is outside the repo: %w", app.GetName(), f, yamledit.ErrUnsupported)
		}
	}
	release, _, _ := unstructured.NestedString(src, "helm", "releaseName")
	if release == "" {
		release = app.GetName()
	}
	chartDir := filepath.Join(l.RepoDir, path)
	loc.Format = domain.HelmValues
	loc.YAMLPaths = map[string]string{}
	loc.Chart = &domain.ChartRef{Dir: filepath.ToSlash(path), Release: release, Namespace: releaseNamespace(app, w), ValueFiles: repoRelative(path, valueFiles)}
	for _, c := range w.Containers {
		res, err := helmprobe.Find(ctx, l.Helm, release, chartDir, valueFiles, w.Ref, c.Name)
		if err != nil {
			return nil, fmt.Errorf("argocd app %s: %w", app.GetName(), err)
		}
		file := filepath.ToSlash(filepath.Join(path, res.ValuesFile))
		if loc.FilePath != "" && loc.FilePath != file {
			return nil, fmt.Errorf("argocd app %s: containers set in different values files (%s, %s): %w", app.GetName(), loc.FilePath, file, yamledit.ErrUnsupported)
		}
		loc.FilePath = file
		loc.YAMLPaths[c.Name] = res.Path
	}
	return &loc, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// repoRelative turns chart-relative values file paths into repo-relative ones.
func repoRelative(chartPath string, files []string) []string {
	if len(files) == 0 {
		return nil
	}
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, filepath.ToSlash(filepath.Join(chartPath, f)))
	}
	return out
}

// releaseNamespace is the namespace ArgoCD renders the chart in: spec.destination.namespace,
// else the namespace the workload runs in.
func releaseNamespace(app *unstructured.Unstructured, w domain.Workload) string {
	if ns, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "namespace"); ns != "" {
		return ns
	}
	return w.Ref.Namespace
}

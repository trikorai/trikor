package flux

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/locator/helmprobe"
)

// Flux source objects for charts outside Git.
var (
	HelmRepositoryGVR = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "helmrepositories"}
	OCIRepositoryGVR  = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "ocirepositories"}
)

// remoteChart is a chart a HelmRelease installs from a Helm or OCI repository, at an exact version.
type remoteChart struct{ repoURL, name, version string }

// chartOf resolves the remote chart of hr through its Flux source object: spec.chartRef to an
// OCIRepository, or spec.chart.spec with a HelmRepository source. nil, nil: the chart is not
// from such a repository (Git, Bucket). The version is the pinned one, else the version Flux
// reports as deployed (a range cannot be rendered reproducibly).
func (l *Locator) chartOf(ctx context.Context, hr *unstructured.Unstructured) (*remoteChart, error) {
	if ref, _, _ := unstructured.NestedMap(hr.Object, "spec", "chartRef"); ref != nil {
		return l.ociChart(ctx, hr, ref)
	}
	spec, _, _ := unstructured.NestedMap(hr.Object, "spec", "chart", "spec")
	src, _ := spec["sourceRef"].(map[string]any)
	if kind, _ := src["kind"].(string); kind != "HelmRepository" {
		return nil, nil
	}
	if vf, _ := spec["valuesFiles"].([]any); len(vf) > 0 {
		return nil, fmt.Errorf("values files inside the chart (spec.chart.spec.valuesFiles) are not supported")
	}
	name, _ := src["name"].(string)
	ns := cmp.Or(str(src, "namespace"), hr.GetNamespace())
	repo, err := l.find(ctx, HelmRepositoryGVR, name, ns)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return nil, fmt.Errorf("HelmRepository %s/%s not found", ns, name)
	}
	url, _, _ := unstructured.NestedString(repo.Object, "spec", "url")
	c := &remoteChart{repoURL: url, name: str(spec, "chart"), version: str(spec, "version")}
	if helmprobe.ValidateChartRef(c.repoURL, c.name, c.version) != nil {
		deployed, _, _ := unstructured.NestedString(hr.Object, "status", "lastAttemptedRevision")
		c.version = cmp.Or(deployed, c.version)
	}
	return c, nil
}

func (l *Locator) ociChart(ctx context.Context, hr *unstructured.Unstructured, ref map[string]any) (*remoteChart, error) {
	if kind := str(ref, "kind"); kind != "OCIRepository" {
		return nil, fmt.Errorf("chartRef kind %s is not supported (only OCIRepository)", kind)
	}
	name := str(ref, "name")
	ns := cmp.Or(str(ref, "namespace"), hr.GetNamespace())
	repo, err := l.find(ctx, OCIRepositoryGVR, name, ns)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return nil, fmt.Errorf("OCIRepository %s/%s not found", ns, name)
	}
	url, _, _ := unstructured.NestedString(repo.Object, "spec", "url")
	i := strings.LastIndex(url, "/")
	if i < 0 {
		return nil, fmt.Errorf("OCIRepository %s/%s: url %q has no chart name", ns, name, url)
	}
	c := &remoteChart{repoURL: url[:i], name: url[i+1:]}
	c.version, _, _ = unstructured.NestedString(repo.Object, "spec", "ref", "tag")
	if helmprobe.ValidateChartRef(c.repoURL, c.name, c.version) != nil {
		// A semver range or digest: the artifact revision is "<tag>@sha256:…" (or a bare digest).
		rev, _, _ := unstructured.NestedString(repo.Object, "status", "artifact", "revision")
		if tag, _, ok := strings.Cut(rev, "@"); ok {
			rev = tag
		}
		c.version = cmp.Or(rev, c.version)
	}
	return c, nil
}

// remoteSource reports whether hr's chart comes from an OCI or Helm repository (no lookups).
func remoteSource(hr *unstructured.Unstructured) bool {
	if ref, _, _ := unstructured.NestedMap(hr.Object, "spec", "chartRef"); ref != nil {
		return true
	}
	kind, _, _ := unstructured.NestedString(hr.Object, "spec", "chart", "spec", "sourceRef", "kind")
	return kind == "HelmRepository"
}

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// probeRemote finds which inline spec.values key controls each container by rendering the pulled
// chart with the release's inline values (the same probe as charts in Git). Only with
// helm.pullRemoteCharts; the full render validation then confirms the PR.
func (l *Locator) probeRemote(ctx context.Context, hr *unstructured.Unstructured, c *remoteChart, hit releaseDoc,
	loc domain.SourceLocation, w domain.Workload, fail func(string, ...any) error) (*domain.SourceLocation, error) {
	if from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom"); len(from) > 0 {
		return nil, fail("spec.valuesFrom adds values from ConfigMaps or Secrets that trikor does not read")
	}
	spec, _ := hit.doc["spec"].(map[string]any)
	values, ok := spec["values"].(map[string]any)
	if !ok {
		return nil, fail("%s has no inline spec.values to edit", loc.FilePath)
	}
	b, err := yaml.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("%s: encode spec.values: %w", describe(hr), err)
	}
	if strings.Contains(string(b), "${") {
		return nil, fail("spec.values uses Flux variable substitution (${...}), so the file is not what the chart renders")
	}
	if err := helmprobe.ValidateChartRef(c.repoURL, c.name, c.version); err != nil {
		return nil, fail("%v", err)
	}
	chartDir, err := l.Pull.Pull(ctx, c.repoURL, c.name, c.version)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", describe(hr), err)
	}
	tmp, err := os.MkdirTemp("", "trikor-flux-values-*")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", describe(hr), err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	file := filepath.Join(tmp, "values.yaml")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		return nil, fmt.Errorf("%s: %w", describe(hr), err)
	}
	rel, err := filepath.Rel(chartDir, file)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", describe(hr), err)
	}
	release := releaseName(hr)
	for _, ct := range w.Containers {
		res, err := helmprobe.FindIn(ctx, l.Helm, release, chartDir, []string{rel}, func(f string) bool { return f == rel }, w.Ref, ct.Name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", describe(hr), err)
		}
		loc.YAMLPaths[ct.Name] = "spec.values." + res.Path
	}
	ns, _, _ := unstructured.NestedString(hr.Object, "spec", "targetNamespace")
	loc.Chart = &domain.ChartRef{RepoURL: c.repoURL, Name: c.name, Version: c.version, Release: release,
		Namespace: cmp.Or(ns, hr.GetNamespace()), Inline: &domain.InlineValues{Document: hit.index, Path: "spec.values"}}
	return &loc, nil
}

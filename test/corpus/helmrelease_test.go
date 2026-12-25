//go:build corpus

package corpus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/locator/flux"
	"github.com/trikorai/trikor/internal/patcher/helm"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/validate"
)

// --- Flux HelmReleases whose resources are set in inline spec.values ---
//
// For every HelmRelease in the repo whose chart is not in Git, every "<key>.resources" block in
// spec.values becomes one case: a workload with container <key> running exactly those values.
// A fake cluster holds the repo's own Flux Kustomization for that file (or, when the repo has
// none, one pointing at the file's directory), its GitRepository and the HelmRelease. The flux
// locator must find the file and block; then the helm patcher and validator run as in prflow.

const corpusURL = "https://example.invalid/corpus.git"

type fluxKs struct{ name, ns, path string }

func (c *corpusRepo) helmReleases() {
	kss := c.fluxKustomizations()
	_ = filepath.WalkDir(c.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "templates" {
				return filepath.SkipDir
			}
			return nil
		}
		if ext := filepath.Ext(path); ext != ".yaml" && ext != ".yml" {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		docs, err := yamledit.ParseDocs(src)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(c.dir, path)
		for _, n := range docs {
			m, ok := jsonDoc(n)
			if !ok || m["kind"] != "HelmRelease" || !strings.HasPrefix(fmt.Sprint(m["apiVersion"]), "helm.toolkit.fluxcd.io/") {
				continue
			}
			if kind, _, _ := unstructured.NestedString(m, "spec", "chart", "spec", "sourceRef", "kind"); kind == "GitRepository" {
				continue // chart in Git: the render path, covered by charts()
			}
			values, _, _ := unstructured.NestedMap(m, "spec", "values")
			// Top-level spec.values.resources is keyed by no container: the locator must refuse it.
			// Counted with the release name as the container so the refusal shows in the report.
			if res, ok := values["resources"].(map[string]any); ok {
				if cur, ok := parseResources(res); ok {
					name, _, _ := unstructured.NestedString(m, "metadata", "name")
					target := fmt.Sprintf("%s spec.values.resources (top level)", filepath.ToSlash(rel))
					c.record("helmrelease", target, c.helmRelease(filepath.ToSlash(rel), m, block{container: name, path: "-", cur: cur}, ksFor(kss, filepath.ToSlash(filepath.Dir(rel)))))
				}
			}
			for _, b := range blocks(values, "spec.values") {
				target := fmt.Sprintf("%s %s (%s)", filepath.ToSlash(rel), b.path, b.container)
				c.record("helmrelease", target, c.helmRelease(filepath.ToSlash(rel), m, b, ksFor(kss, filepath.ToSlash(filepath.Dir(rel)))))
			}
		}
		return nil
	})
}

// fluxKustomizations lists the repo's Flux Kustomization CRs (name, namespace, spec.path).
func (c *corpusRepo) fluxKustomizations() []fluxKs {
	var out []fluxKs
	_ = filepath.WalkDir(c.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || (filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml") {
			if d != nil && d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		docs, err := yamledit.ParseDocs(src)
		if err != nil {
			return nil
		}
		for _, n := range docs {
			var m map[string]any
			if n.Decode(&m) != nil || m["kind"] != "Kustomization" || !strings.HasPrefix(fmt.Sprint(m["apiVersion"]), "kustomize.toolkit.fluxcd.io/") {
				continue
			}
			name, _, _ := unstructured.NestedString(m, "metadata", "name")
			ns, _, _ := unstructured.NestedString(m, "metadata", "namespace")
			p, _, _ := unstructured.NestedString(m, "spec", "path")
			if ns == "" {
				ns = "flux-system"
			}
			out = append(out, fluxKs{name: name, ns: ns, path: strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+p)), "/")})
		}
		return nil
	})
	return out
}

// ksFor returns the repo's Kustomization whose path is dir or its closest ancestor; else a
// synthetic one for dir itself.
func ksFor(kss []fluxKs, dir string) fluxKs {
	best := fluxKs{name: "corpus-synthetic", ns: "flux-system", path: dir}
	bestLen := -1
	for _, k := range kss {
		if (k.path == dir || strings.HasPrefix(dir+"/", k.path+"/") || k.path == "") && len(k.path) > bestLen && !strings.Contains(k.path, "${") {
			best, bestLen = k, len(k.path)
		}
	}
	return best
}

type block struct {
	container, path string
	cur             domain.Resources
}

// blocks returns every "<key>.resources" map under m with parseable cpu/memory values.
func blocks(m map[string]any, prefix string) []block {
	var out []block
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
		if res, ok := child["resources"].(map[string]any); ok {
			if cur, ok := parseResources(res); ok {
				out = append(out, block{container: k, path: p + ".resources", cur: cur})
			}
		}
		out = append(out, blocks(child, p)...)
	}
	return out
}

func parseResources(res map[string]any) (domain.Resources, bool) {
	b, err := yaml.Marshal(res)
	if err != nil {
		return domain.Resources{}, false
	}
	docs, err := yamledit.ParseDocs(b)
	if err != nil || len(docs) == 0 {
		return domain.Resources{}, false
	}
	cur, ok := resources(docs[0])
	return cur, ok && cur != (domain.Resources{})
}

func (c *corpusRepo) helmRelease(file string, doc map[string]any, b block, ks fluxKs) error {
	name, _, _ := unstructured.NestedString(doc, "metadata", "name")
	ns, _, _ := unstructured.NestedString(doc, "metadata", "namespace")
	if ns == "" {
		ns = "default"
	}
	spec, _ := doc["spec"].(map[string]any)
	hr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": map[string]any{
			flux.KustomizeNameLabel: ks.name, flux.KustomizeNamespaceLabel: ks.ns,
		}},
		"spec": spec,
	}}
	kso := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": ks.name, "namespace": ks.ns},
		"spec":     map[string]any{"path": "./" + ks.path, "sourceRef": map[string]any{"kind": "GitRepository", "name": "corpus", "namespace": "flux-system"}},
	}}
	gr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"name": "corpus", "namespace": "flux-system"},
		"spec":     map[string]any{"url": corpusURL, "ref": map[string]any{"branch": "main"}},
	}}
	w := domain.Workload{
		Ref:        domain.WorkloadRef{Namespace: ns, Kind: domain.Deployment, Name: name},
		Labels:     map[string]string{flux.HelmNameLabel: name, flux.HelmNamespaceLabel: ns},
		Containers: []domain.Container{{Name: b.container, Current: b.cur}},
	}
	l := &flux.Locator{Client: fluxClient(hr, kso, gr), RepoDir: c.dir, RepoURL: corpusURL}
	loc, err := l.Locate(context.Background(), w)
	if err != nil {
		return fmt.Errorf("locate: %w", err)
	}
	if loc == nil {
		return errors.New("locate: no location although the HelmRelease is in the repo")
	}
	if loc.FilePath != file || loc.YAMLPaths[b.container] != b.path {
		return fmt.Errorf("locate: got %s %v, want %s %s", loc.FilePath, loc.YAMLPaths, file, b.path)
	}
	f := found{ref: w.Ref, containers: w.Containers}
	return c.apply(helm.Patcher{}, validate.Validator{}, *loc, synth(f))
}

func fluxClient(objs ...runtime.Object) *dynfake.FakeDynamicClient {
	kinds := map[schema.GroupVersionResource]string{}
	for g, kind := range map[schema.GroupVersionResource]string{
		flux.KustomizationGVR: "KustomizationList", flux.HelmReleaseGVR: "HelmReleaseList", flux.GitRepositoryGVR: "GitRepositoryList",
	} {
		for _, v := range []string{g.Version, "v1beta2", "v2beta2", "v2beta1"} {
			kinds[schema.GroupVersionResource{Group: g.Group, Version: v, Resource: g.Resource}] = kind
		}
	}
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds, objs...)
}

// jsonDoc decodes a YAML document into JSON-typed values (float64 numbers, string keys), which
// unstructured helpers and the fake client require; YAML alone yields Go ints.
func jsonDoc(n *yaml.Node) (map[string]any, bool) {
	var raw any
	if n.Decode(&raw) != nil {
		return nil, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, false // non-string keys: not a Kubernetes object
	}
	var m map[string]any
	return m, json.Unmarshal(b, &m) == nil && m != nil
}

// Package helmlabels locates a Helm-managed workload's values file from the release labels
// Helm leaves on it, by searching the Git repo for that release (docs/architecture.md §9).
package helmlabels

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/locator/helmprobe"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/repofs"
)

// Keys Helm (and the app.kubernetes.io convention) put on the objects of a release.
// Helm 3 sets the meta.helm.sh keys as annotations; labels are accepted too.
const (
	ReleaseNameKey      = "meta.helm.sh/release-name"
	ReleaseNamespaceKey = "meta.helm.sh/release-namespace"
	InstanceLabel       = "app.kubernetes.io/instance"
	managedByLabel      = "app.kubernetes.io/managed-by"
	chartLabel          = "helm.sh/chart"
)

// Locator searches RepoDir for the values file that configures a workload's Helm release.
type Locator struct {
	RepoDir  string
	RepoURL  string // recorded on the location (optional)
	Revision string // recorded on the location (optional)
	// Helm verifies the values key by probe-rendering the chart. Without it (or when the values
	// file has no chart next to it) only an existing "<container>.resources" key, or a plain
	// "resources" key for a single-container workload, is accepted.
	Helm helmprobe.Renderer

	// The repo index is read once per locator (one clone; planning happens before patching).
	once   sync.Once
	idx    *repoIndex
	idxErr error
}

// Name implements locator.Locator.
func (l *Locator) Name() string { return "helm-labels" }

// Locate implements locator.Locator. nil, nil: not a Helm release, or nothing in the repo matches.
// Several equally good files are an error: trikor never guesses which environment to edit.
func (l *Locator) Locate(ctx context.Context, w domain.Workload) (*domain.SourceLocation, error) {
	rel, ns := releaseOf(w)
	if rel == "" {
		return nil, nil
	}
	l.once.Do(func() { l.idx, l.idxErr = indexRepo(l.RepoDir) })
	idx, err := l.idx, l.idxErr
	if err != nil {
		return nil, fmt.Errorf("helm release %s: %w", rel, err)
	}
	file, err := idx.pick(rel, ns)
	if err != nil || file == "" {
		return nil, err
	}
	loc, err := l.resolve(ctx, rel, file, w)
	if err != nil {
		return nil, fmt.Errorf("helm release %s (%s): %w", rel, file, err)
	}
	loc.RepoURL, loc.Revision = l.RepoURL, l.Revision
	return loc, nil
}

// releaseOf returns the Helm release name and namespace of a workload. The instance label is
// only trusted when something else says the workload is Helm-managed, because Kustomize and
// other tools set it too.
func releaseOf(w domain.Workload) (name, namespace string) {
	get := func(key string) string {
		if v := w.Labels[key]; v != "" {
			return v
		}
		return w.Annotations[key]
	}
	if name = get(ReleaseNameKey); name != "" {
		return name, get(ReleaseNamespaceKey)
	}
	if inst := w.Labels[InstanceLabel]; inst != "" && (strings.EqualFold(w.Labels[managedByLabel], "Helm") || w.Labels[chartLabel] != "") {
		return inst, get(ReleaseNamespaceKey)
	}
	return "", ""
}

type chart struct {
	dir  string   // repo-relative, slash-separated ("." for the root)
	name string   // Chart.yaml name
	vals []string // values*.yaml files directly in dir (repo-relative)
}

type repoIndex struct {
	root   string
	charts []chart
	values []string // every values*.yaml/yml outside vendored subcharts (repo-relative)
}

var skipDirs = map[string]bool{"templates": true, "node_modules": true, "vendor": true}

// indexRepo lists charts and values files, skipping hidden dirs, templates and vendored subcharts.
func indexRepo(root string) (*repoIndex, error) {
	idx := &repoIndex{root: root}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if p == root {
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") || skipDirs[d.Name()] || (d.Name() == "charts" && isChartDir(filepath.Dir(p))) {
				return filepath.SkipDir
			}
			return nil
		}
		if repofs.IsSymlink(d) {
			return nil // not a file of this repository (it may point anywhere)
		}
		if isValuesFile(d.Name()) {
			idx.values = append(idx.values, rel)
		}
		if d.Name() == "Chart.yaml" {
			dir := path.Dir(rel)
			idx.charts = append(idx.charts, chart{dir: dir, name: chartName(p)})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("index %s: %w", root, err)
	}
	for i := range idx.charts {
		for _, v := range idx.values {
			if path.Dir(v) == idx.charts[i].dir {
				idx.charts[i].vals = append(idx.charts[i].vals, v)
			}
		}
	}
	return idx, nil
}

func isChartDir(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "Chart.yaml"))
	return err == nil
}

func isValuesFile(name string) bool {
	ext := filepath.Ext(name)
	return (ext == ".yaml" || ext == ".yml") && strings.HasPrefix(name, "values")
}

func chartName(chartYAML string) string {
	src, err := os.ReadFile(chartYAML)
	if err != nil {
		return ""
	}
	docs, err := yamledit.ParseDocs(src)
	if err != nil || len(docs) == 0 {
		return ""
	}
	if n := yamledit.LookupPath(docs[0], "name"); n != nil {
		return n.Value
	}
	return ""
}

// pick returns the single values file for a release, trying (1) a chart named like the release,
// (2) values files whose path names the release, (3) values files that mention it.
func (idx *repoIndex) pick(release, namespace string) (string, error) {
	tiers := []func() []string{
		func() []string {
			var out []string
			for _, c := range idx.charts {
				if c.name == release || path.Base(c.dir) == release {
					out = append(out, c.vals...)
				}
			}
			return out
		},
		func() []string {
			var out []string
			for _, v := range idx.values {
				if slices.ContainsFunc(strings.Split(v, "/"), func(e string) bool { return elemMatches(e, release) }) {
					out = append(out, v)
				}
			}
			return out
		},
		func() []string {
			word := regexp.MustCompile(`(?m)(?:^|[^A-Za-z0-9-])` + regexp.QuoteMeta(release) + `(?:$|[^A-Za-z0-9-])`)
			var out []string
			for _, v := range idx.values {
				if b, err := os.ReadFile(filepath.Join(idx.root, v)); err == nil && word.Match(b) {
					out = append(out, v)
				}
			}
			return out
		},
	}
	for _, tier := range tiers {
		cands := tier()
		if len(cands) > 1 && namespace != "" {
			if byNS := filterNamespace(cands, namespace); len(byNS) > 0 {
				cands = byNS
			}
		}
		switch len(cands) {
		case 0:
			continue
		case 1:
			return cands[0], nil
		default:
			return "", fmt.Errorf("helm release %q matches %d values files %v; cannot tell which one to edit", release, len(cands), cands)
		}
	}
	return "", nil
}

func filterNamespace(files []string, ns string) []string {
	var out []string
	for _, f := range files {
		if slices.ContainsFunc(strings.Split(f, "/"), func(e string) bool { return elemMatches(e, ns) }) {
			out = append(out, f)
		}
	}
	return out
}

var separators = strings.NewReplacer("_", "-", ".", "-")

// elemMatches reports whether a path element names release as a whole "-"-separated token run:
// "values-shop.yaml" and "shop" match "shop"; "shopping" and "workshop" do not.
func elemMatches(elem, release string) bool {
	e := "-" + separators.Replace(strings.ToLower(elem)) + "-"
	return strings.Contains(e, "-"+separators.Replace(strings.ToLower(release))+"-")
}

// resolve finds the values key of each container in file.
func (l *Locator) resolve(ctx context.Context, release, file string, w domain.Workload) (*domain.SourceLocation, error) {
	loc := &domain.SourceLocation{Format: domain.HelmValues, YAMLPaths: map[string]string{}, Strategy: "helm-labels"}
	dir := path.Dir(file)
	if l.Helm != nil && isChartDir(filepath.Join(l.RepoDir, filepath.FromSlash(dir))) {
		return l.probe(ctx, release, file, w, loc)
	}
	src, err := os.ReadFile(filepath.Join(l.RepoDir, filepath.FromSlash(file)))
	if err != nil {
		return nil, fmt.Errorf("read values: %w", err)
	}
	docs, err := yamledit.ParseDocs(src)
	if err != nil || len(docs) == 0 {
		return nil, fmt.Errorf("parse values: %w", yamledit.ErrUnsupported)
	}
	loc.FilePath = file
	for _, c := range w.Containers {
		switch {
		case yamledit.LookupPath(docs[0], c.Name+".resources") != nil:
			loc.YAMLPaths[c.Name] = c.Name + ".resources"
		case len(w.Containers) == 1 && yamledit.LookupPath(docs[0], "resources") != nil:
			loc.YAMLPaths[c.Name] = "resources"
		default:
			return nil, fmt.Errorf("values file has no resources key for container %q (no chart to probe): %w", c.Name, yamledit.ErrUnsupported)
		}
	}
	return loc, nil
}

// probe verifies each container's key by rendering the chart next to file.
func (l *Locator) probe(ctx context.Context, release, file string, w domain.Workload, loc *domain.SourceLocation) (*domain.SourceLocation, error) {
	dir := path.Dir(file)
	chartDir := filepath.Join(l.RepoDir, filepath.FromSlash(dir))
	var valueFiles, repoFiles []string
	if base := path.Base(file); base != "values.yaml" {
		valueFiles, repoFiles = []string{base}, []string{file}
	}
	ns := w.Annotations["meta.helm.sh/release-namespace"] // set by Helm on what it installs
	if ns == "" {
		ns = w.Ref.Namespace
	}
	loc.Chart = &domain.ChartRef{Dir: dir, Release: release, Namespace: ns, ValueFiles: repoFiles}
	for _, c := range w.Containers {
		res, err := helmprobe.Find(ctx, l.Helm, release, chartDir, valueFiles, w.Ref, c.Name)
		if err != nil {
			return nil, err
		}
		f := path.Join(dir, filepath.ToSlash(res.ValuesFile))
		if loc.FilePath != "" && loc.FilePath != f {
			return nil, fmt.Errorf("containers set in different values files (%s, %s): %w", loc.FilePath, f, yamledit.ErrUnsupported)
		}
		loc.FilePath = f
		loc.YAMLPaths[c.Name] = res.Path
	}
	return loc, nil
}

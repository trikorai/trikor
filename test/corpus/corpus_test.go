//go:build corpus

// Package corpus runs locator → patcher → validate against real-world GitOps repos
// (docs/architecture.md §15). It only runs with `-tags corpus` (see `make corpus`), because it
// needs the cloned repos, helm and kubectl. Nothing here talks to a cluster: kustomize builds
// and helm renders are local.
package corpus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/locator/helmprobe"
	"github.com/trikorai/trikor/internal/locator/search"
	"github.com/trikorai/trikor/internal/patcher/helm"
	"github.com/trikorai/trikor/internal/patcher/kustomize"
	"github.com/trikorai/trikor/internal/patcher/manifest"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/prflow"
	"github.com/trikorai/trikor/internal/quantity"
	"github.com/trikorai/trikor/internal/testutil"
	"github.com/trikorai/trikor/internal/validate"
)

type status string

const (
	pass        status = "pass"
	unsupported status = "unsupported"
	broken      status = "broken"
)

type result struct {
	repo, mode, target string
	st                 status
	msg                string
}

// tally per repo; notBuilt counts kustomize dirs / charts that do not render on their own
// (remote bases, unvendored chart dependencies, components): out of scope, not failures.
type tally struct {
	pass, unsupported, broken, notBuilt int
}

func TestCorpus(t *testing.T) {
	root := filepath.Join(testutil.RepoRoot(t), "test", "corpus")
	entries, _ := os.ReadDir(filepath.Join(root, "repos"))
	if len(entries) == 0 {
		t.Skip("no repos: run `make corpus`, which clones them first")
	}
	var all []result
	tallies := map[string]*tally{}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, "repos", e.Name())
		c := &corpusRepo{t: t, name: e.Name(), dir: dir, tally: &tally{}}
		c.reset()
		c.manifests()
		c.kustomizations()
		c.charts()
		c.helmReleases()
		c.reset()
		all = append(all, c.results...)
		tallies[e.Name()] = c.tally
		names = append(names, e.Name())
	}
	writeReport(t, root, names, tallies, all)
	for _, r := range all {
		if r.st == broken {
			t.Errorf("BROKEN %s %s %s: %s", r.repo, r.mode, r.target, r.msg)
		}
	}
}

type corpusRepo struct {
	t       *testing.T
	name    string
	dir     string
	tally   *tally
	results []result
	index   *search.Index // one per repo, as trikor shares one per clone
}

func (c *corpusRepo) record(mode, target string, err error) {
	r := result{repo: c.name, mode: mode, target: target, st: pass}
	switch {
	case err == nil:
		c.tally.pass++
	case errors.Is(err, yamledit.ErrUnsupported):
		r.st, r.msg = unsupported, err.Error()
		c.tally.unsupported++
	default:
		r.st, r.msg = broken, err.Error()
		c.tally.broken++
	}
	c.results = append(c.results, r)
}

// reset discards every change in the corpus clone (it is ours, under the gitignored repos dir),
// including files under paths the repo itself gitignores.
func (c *corpusRepo) reset() {
	for _, args := range [][]string{{"checkout", "-q", "--", "."}, {"clean", "-qfdx"}} {
		cmd := exec.Command("git", append([]string{"-C", c.dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			c.t.Fatalf("reset %s: %v: %s", c.name, err, out)
		}
	}
}

// --- workloads and synthetic recommendations ---

type found struct {
	ref        domain.WorkloadRef
	containers []domain.Container
}

var workloadKinds = []string{"Deployment", "StatefulSet", "DaemonSet"}

// workloadsIn returns workloads whose containers declare parseable cpu/memory requests.
func workloadsIn(src []byte, defaultNS string) []found {
	docs, err := yamledit.ParseDocs(src)
	if err != nil {
		return nil
	}
	var out []found
	for _, d := range docs {
		root := d
		if d.Kind == yaml.DocumentNode && len(d.Content) == 1 {
			root = d.Content[0]
		}
		kind := yamledit.Lookup(root, "kind")
		name := yamledit.LookupPath(d, "metadata.name")
		if kind == nil || name == nil || !slices.Contains(workloadKinds, kind.Value) {
			continue
		}
		ns := defaultNS
		if n := yamledit.LookupPath(d, "metadata.namespace"); n != nil && n.Value != "" {
			ns = n.Value
		}
		f := found{ref: domain.WorkloadRef{Namespace: ns, Kind: domain.WorkloadKind(kind.Value), Name: name.Value}}
		cs := yamledit.LookupPath(d, "spec.template.spec.containers")
		if cs == nil {
			continue
		}
		for _, cn := range cs.Content {
			n := yamledit.Lookup(cn, "name")
			res := yamledit.Lookup(cn, "resources")
			if n == nil || res == nil {
				continue
			}
			cur, ok := resources(res)
			// The API server defaults a missing request to its limit, so that is what the
			// cluster (and trikor) sees; the patcher then has to insert the request key.
			if cur.CPURequestMilli == 0 {
				cur.CPURequestMilli = cur.CPULimitMilli
			}
			if cur.MemRequestBytes == 0 {
				cur.MemRequestBytes = cur.MemLimitBytes
			}
			if ok && (cur.CPURequestMilli > 0 || cur.MemRequestBytes > 0) {
				f.containers = append(f.containers, domain.Container{Name: n.Value, Current: cur})
			}
		}
		if len(f.containers) > 0 {
			out = append(out, f)
		}
	}
	return out
}

func resources(res *yaml.Node) (domain.Resources, bool) {
	var r domain.Resources
	for _, f := range []struct {
		path  string
		milli bool
		dst   *int64
	}{
		{"requests.cpu", true, &r.CPURequestMilli},
		{"requests.memory", false, &r.MemRequestBytes},
		{"limits.cpu", true, &r.CPULimitMilli},
		{"limits.memory", false, &r.MemLimitBytes},
	} {
		v := yamledit.LookupPath(res, f.path)
		if v == nil || v.Kind != yaml.ScalarNode || v.Tag == "!!null" {
			continue
		}
		q, err := quantity.Parse(v.Value)
		if err != nil {
			return r, false // templated or invalid: not a real value
		}
		if f.milli {
			*f.dst = q.MilliValue()
		} else {
			*f.dst = q.Value()
		}
	}
	return r, true
}

func roundUp(v, step int64) int64 { return (v + step - 1) / step * step }

// synth is a deterministic stand-in for the recommender: cpu × 0.6, memory × 0.75, limits follow.
// These are test inputs only; product numbers come from internal/recommender.
func synth(f found) domain.Recommendation {
	rec := domain.Recommendation{Workload: f.ref}
	for _, c := range f.containers {
		cur, p := c.Current, c.Current
		if cur.CPURequestMilli > 0 {
			p.CPURequestMilli = max(10, roundUp(cur.CPURequestMilli*6/10, 5))
		}
		if cur.MemRequestBytes > 0 {
			p.MemRequestBytes = max(32<<20, roundUp(cur.MemRequestBytes*3/4, 8<<20))
		}
		if cur.CPULimitMilli > 0 {
			p.CPULimitMilli = max(p.CPURequestMilli, roundUp(cur.CPULimitMilli*6/10, 5))
		}
		if cur.MemLimitBytes > 0 {
			p.MemLimitBytes = max(p.MemRequestBytes, roundUp(cur.MemLimitBytes*3/4, 8<<20))
		}
		rec.Containers = append(rec.Containers, domain.ContainerRec{Container: c.Name, Current: cur, Proposed: p})
	}
	return rec
}

// apply runs the same patch → validate step as prflow.Runner, then resets the clone.
func (c *corpusRepo) apply(p prflow.Patcher, v prflow.Validator, loc domain.SourceLocation, rec domain.Recommendation) error {
	defer c.reset()
	ctx := context.Background()
	before, err := v.Snapshot(ctx, c.dir, loc)
	if err != nil {
		return fmt.Errorf("render before: %w", err)
	}
	if _, err := p.Apply(c.dir, loc, rec); err != nil {
		return fmt.Errorf("patch: %w", err)
	}
	after, err := v.Snapshot(ctx, c.dir, loc)
	if err != nil {
		return fmt.Errorf("render after: %w", err)
	}
	if err := v.Check(before, after, loc, rec); err != nil {
		return fmt.Errorf("validate: %w", err)
	}
	return nil
}

// --- plain manifests, found by the search locator over the whole repo ---

func (c *corpusRepo) manifests() {
	_ = filepath.WalkDir(c.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "templates" || d.Name() == "charts" {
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
		for _, f := range workloadsIn(src, "default") {
			c.record("manifest", f.ref.String(), c.manifest(f))
		}
		return nil
	})
}

func (c *corpusRepo) manifest(f found) error {
	w := domain.Workload{Ref: f.ref, Containers: f.containers}
	if c.index == nil {
		c.index = search.NewIndex(c.dir)
	}
	loc, err := search.Locator{RepoDir: c.dir, Index: c.index}.Locate(context.Background(), w)
	if err != nil {
		return fmt.Errorf("locate: %w", err)
	}
	if loc == nil {
		return errors.New("locate: workload not found although it is in the repo")
	}
	return c.apply(manifest.Patcher{}, validate.Validator{}, *loc, synth(f))
}

// --- kustomize: every leaf overlay (no other kustomization pulls it in) that builds locally ---

func (c *corpusRepo) kustomizations() {
	var dirs []string
	referenced := map[string]bool{}
	_ = filepath.WalkDir(c.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if d.IsDir() || !slices.Contains(kustomize.KustomizationNames, d.Name()) {
			return nil
		}
		kDir := filepath.Dir(path)
		dirs = append(dirs, kDir)
		src, _ := os.ReadFile(path)
		docs, err := yamledit.ParseDocs(src)
		if err != nil || len(docs) == 0 {
			return nil
		}
		for _, field := range []string{"resources", "bases", "components"} {
			if list := yamledit.LookupPath(docs[0], field); list != nil {
				for _, item := range list.Content {
					referenced[filepath.Clean(filepath.Join(kDir, item.Value))] = true
				}
			}
		}
		return nil
	})
	for _, dir := range dirs {
		if referenced[dir] {
			continue // a base or component: trikor never patches those
		}
		rendered, err := build(dir)
		if err != nil {
			c.tally.notBuilt++
			continue
		}
		rel, _ := filepath.Rel(c.dir, dir)
		loc := domain.SourceLocation{FilePath: filepath.ToSlash(rel), Format: domain.Kustomize}
		for _, f := range workloadsIn(rendered, "default") {
			c.record("kustomize", rel+" "+f.ref.String(), c.apply(kustomize.Patcher{}, validate.Validator{KustomizeBuild: buildCtx}, loc, synth(f)))
		}
	}
}

func build(dir string) ([]byte, error) { return buildCtx(context.Background(), dir) }

func buildCtx(ctx context.Context, dir string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	return validate.KubectlKustomize(ctx, dir)
}

// --- helm: every local chart that renders; probe the values key, patch, and prove it on the render ---

func (c *corpusRepo) charts() {
	var charts []string
	_ = filepath.WalkDir(c.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "charts" && path != c.dir) {
			return filepath.SkipDir // vendored subcharts are rendered through their parent
		}
		if !d.IsDir() && d.Name() == "Chart.yaml" {
			charts = append(charts, filepath.Dir(path))
		}
		return nil
	})
	for _, chartDir := range charts {
		rendered, err := render(chartDir)
		if err != nil {
			c.tally.notBuilt++
			continue
		}
		for _, f := range workloadsIn(rendered, "") {
			rel, _ := filepath.Rel(c.dir, chartDir)
			c.record("helm", rel+" "+f.ref.String(), c.chart(chartDir, rendered, f))
		}
	}
}

func render(chartDir string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	return helmprobe.ExecRenderer{}.Render(ctx, "rel", chartDir, nil, nil)
}

func (c *corpusRepo) chart(chartDir string, before []byte, f found) error {
	ctx := context.Background()
	rel, _ := filepath.Rel(c.dir, chartDir)
	loc := domain.SourceLocation{Format: domain.HelmValues, YAMLPaths: map[string]string{}}
	for _, ct := range f.containers {
		res, err := helmprobe.Find(ctx, helmprobe.ExecRenderer{}, "rel", chartDir, nil, f.ref, ct.Name)
		if err != nil {
			return fmt.Errorf("probe: %w", err)
		}
		file := filepath.ToSlash(filepath.Join(rel, res.ValuesFile))
		if loc.FilePath != "" && loc.FilePath != file {
			return fmt.Errorf("containers set in different values files: %w", yamledit.ErrUnsupported)
		}
		loc.FilePath = file
		loc.YAMLPaths[ct.Name] = res.Path
	}
	rec := synth(f)
	defer c.reset()
	if _, err := (helm.Patcher{}).Apply(c.dir, loc, rec); err != nil {
		return fmt.Errorf("patch: %w", err)
	}
	if err := checkValuesFile(c.dir, loc, rec); err != nil {
		return err
	}
	// The product only compares values files; here the full render proves nothing else moved.
	after, err := render(chartDir)
	if err != nil {
		return fmt.Errorf("render after: %w", err)
	}
	if err := (validate.Validator{}).Check(before, after, domain.SourceLocation{Format: domain.Manifest}, rec); err != nil {
		return fmt.Errorf("full render check (values check passed): %w", err)
	}
	return nil
}

// checkValuesFile runs the product's values validation against the file's committed version.
func checkValuesFile(repoDir string, loc domain.SourceLocation, rec domain.Recommendation) error {
	after, err := os.ReadFile(filepath.Join(repoDir, loc.FilePath))
	if err != nil {
		return err
	}
	before, err := exec.Command("git", "-C", repoDir, "show", "HEAD:"+loc.FilePath).Output()
	if err != nil {
		return fmt.Errorf("git show %s: %w", loc.FilePath, err)
	}
	if err := (validate.Validator{}).Check(before, after, loc, rec); err != nil {
		return fmt.Errorf("validate: %w", err)
	}
	return nil
}

// --- report ---

func writeReport(t *testing.T, root string, names []string, tallies map[string]*tally, all []result) {
	var b bytes.Buffer
	b.WriteString("| repo | pass | unsupported | broken | not built (out of scope) |\n|---|---:|---:|---:|---:|\n")
	var total tally
	for _, n := range names {
		x := tallies[n]
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d |\n", strings.Replace(n, "_", "/", 1), x.pass, x.unsupported, x.broken, x.notBuilt)
		total.pass += x.pass
		total.unsupported += x.unsupported
		total.broken += x.broken
		total.notBuilt += x.notBuilt
	}
	fmt.Fprintf(&b, "| **total** | **%d** | **%d** | **%d** | **%d** |\n", total.pass, total.unsupported, total.broken, total.notBuilt)

	reasons := map[string]int{}
	for _, r := range all {
		if r.st == unsupported {
			reasons[normalize(r.msg)]++
		}
	}
	keys := make([]string, 0, len(reasons))
	for k := range reasons {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return reasons[keys[i]] > reasons[keys[j]] || reasons[keys[i]] == reasons[keys[j]] && keys[i] < keys[j]
	})
	b.WriteString("\n### Unsupported, by reason\n\n| count | reason |\n|---:|---|\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "| %d | %s |\n", reasons[k], k)
	}
	if err := os.WriteFile(filepath.Join(root, "results.md"), b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	var d bytes.Buffer
	for _, r := range all {
		if r.st != pass {
			fmt.Fprintf(&d, "- %s **%s** %s `%s`: %s\n", r.st, r.repo, r.mode, r.target, r.msg)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "details.md"), d.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// normalize strips names and paths from an error so similar reasons group together.
func normalize(msg string) string {
	for _, marker := range []string{
		"is defined in a kustomize base", "cannot tell which one owns it", "no values key controls",
		"no values file sets it yet", "has no resources block", "shared through a YAML anchor",
		"flow mapping", "different values files", "exists but does not cover",
		"match what the cluster runs", "matches what the cluster runs", "not applied by a Flux Kustomization",
		"is also set in another document", "HelmRelease documents named",
	} {
		if strings.Contains(msg, marker) {
			return marker
		}
	}
	if len(msg) > 120 {
		msg = msg[:120] + "…"
	}
	return msg
}

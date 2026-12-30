// Package helmprobe finds which Helm values key controls a container's resources by
// rendering the chart with a sentinel value at each candidate key (docs/architecture.md §9.1).
package helmprobe

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/repofs"
)

// Sentinel is the CPU request value written at a candidate key during probing.
const Sentinel = "777m"

// Renderer renders a chart to plain manifests.
type Renderer interface {
	Render(ctx context.Context, release, chartDir string, valueFiles []string, extraValues []byte) ([]byte, error)
}

// ExecRenderer shells out to `helm template` (no cluster access).
type ExecRenderer struct {
	Bin string
	// Trees caches chart symlink checks for one clone; nil checks on every render.
	Trees *TreeCache
}

// Render implements Renderer (Helm's default namespace).
func (r ExecRenderer) Render(ctx context.Context, release, chartDir string, valueFiles []string, extra []byte) ([]byte, error) {
	return r.RenderIn(ctx, release, "", chartDir, valueFiles, extra)
}

// RenderIn renders with namespace as .Release.Namespace ("" = Helm's default), so charts that
// put objects in the release namespace render them where the workload really runs.
func (r ExecRenderer) RenderIn(ctx context.Context, release, namespace, chartDir string, valueFiles []string, extra []byte) ([]byte, error) {
	if err := validRelease(release); err != nil {
		return nil, err
	}
	if namespace != "" && !namespaceName.MatchString(namespace) {
		return nil, fmt.Errorf("helm release namespace %q is not a valid namespace name", namespace)
	}
	if strings.HasPrefix(chartDir, "-") {
		return nil, fmt.Errorf("helm chart dir %q must not start with '-'", chartDir)
	}
	for _, f := range valueFiles {
		// Reject flags and absolute paths. ".." is checked by callers reading cluster CRs
		// (argocd, flux), because argocd/remote.go passes filepath.Rel paths from the repo to
		// the cached chart directory.
		if strings.HasPrefix(f, "-") || strings.HasPrefix(filepath.Join(chartDir, f), "-") || filepath.IsAbs(f) {
			return nil, fmt.Errorf("helm values file %q must be relative and not start with '-'", f)
		}
	}
	// helm follows symlinks inside the chart: none may lead outside it.
	if err := r.Trees.check(chartDir); err != nil {
		return nil, fmt.Errorf("helm chart %s: %w", chartDir, err)
	}
	tmp, err := os.CreateTemp("", "trikor-probe-*.yaml")
	if err != nil {
		return nil, fmt.Errorf("probe values file: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(extra); err != nil {
		return nil, fmt.Errorf("write probe values: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("close probe values: %w", err)
	}
	// --skip-tests: test hooks are never deployed, and many charts name them randomly.
	args := []string{"template", release, chartDir, "--skip-tests"}
	if namespace != "" {
		args = append(args, "--namespace", namespace)
	}
	for _, f := range valueFiles {
		args = append(args, "-f", filepath.Join(chartDir, f))
	}
	args = append(args, "-f", tmp.Name())
	bin := r.Bin
	if bin == "" {
		bin = "helm"
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("helm template %s: %w: %s", chartDir, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// namespaceName is Kubernetes' namespace rule (a DNS-1123 label): it cannot start with "-",
// so a cluster-supplied value can never reach helm as a flag.
var namespaceName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// releaseName is Helm's own rule for release names (lowercase DNS-1123 labels, ≤ 53 chars).
var releaseName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// validRelease refuses anything Helm would not accept as a release name. The name comes from
// cluster objects, and a value starting with "-" would be parsed by helm as a flag (for example
// --post-renderer, which runs a program).
func validRelease(name string) error {
	if len(name) > 53 || !releaseName.MatchString(name) {
		return fmt.Errorf("invalid helm release name %q (lowercase letters, digits, '-' and '.', at most 53 characters)", name)
	}
	return nil
}

var valuesRef = regexp.MustCompile(`\.Values\.([A-Za-z0-9_.]+?)\.resources\b`)

// Candidates lists keys to probe: conventions first, then keys referenced by the chart's templates.
func Candidates(chartDir, container string) []string {
	out := []string{container + ".resources", "resources"}
	_ = filepath.WalkDir(filepath.Join(chartDir, "templates"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || repofs.IsSymlink(d) {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		for _, m := range valuesRef.FindAllStringSubmatch(string(b), -1) {
			out = append(out, m[1]+".resources")
		}
		return nil
	})
	slices.Sort(out[2:])
	return slices.Compact(out)
}

// Result is where a container's resources live in the values files.
type Result struct {
	ValuesFile string // relative to the chart dir: the most specific file that sets Path
	Path       string // e.g. "api.resources"
	// Insert is true when no values file sets Path yet: the patcher adds it to ValuesFile, the
	// highest-precedence file, and validation must confirm it by rendering.
	Insert bool
}

// Find probes each candidate and returns the verified key and the values file to edit.
// valueFiles are relative to chartDir, in Helm order (later files win).
func Find(ctx context.Context, r Renderer, release, chartDir string, valueFiles []string, w domain.WorkloadRef, container string) (Result, error) {
	return FindIn(ctx, r, release, chartDir, valueFiles, nil, w, container)
}

// FindIn is Find where only files for which editable returns true may be edited (nil = all).
// A remote chart's own values files are read for precedence only.
func FindIn(ctx context.Context, r Renderer, release, chartDir string, valueFiles []string, editable func(file string) bool, w domain.WorkloadRef, container string) (Result, error) {
	if editable == nil {
		editable = func(string) bool { return true }
	}
	for _, path := range Candidates(chartDir, container) {
		out, err := r.Render(ctx, release, chartDir, valueFiles, sentinelValues(path))
		if err != nil {
			return Result{}, err
		}
		if !hasSentinel(out, w, container) {
			continue
		}
		file, insert, err := owningFile(chartDir, valueFiles, path, editable)
		if err != nil {
			return Result{}, err
		}
		return Result{ValuesFile: file, Path: path, Insert: insert}, nil
	}
	return Result{}, fmt.Errorf("no values key controls %s container %q (probed %v): %w",
		w, container, Candidates(chartDir, container), yamledit.ErrUnsupported)
}

// FindInline probes chartDir with inline values (a release's values that live inside a manifest,
// written to a temp file that is the only editable values file) and calls each with every
// container's key, relative to those inline values, in container order. Used for remote charts
// (ArgoCD inline values, Flux spec.values).
func FindInline(ctx context.Context, r Renderer, release, chartDir string, inline []byte, w domain.WorkloadRef,
	containers []string, each func(container, path string) error) error {
	tmp, err := os.MkdirTemp("", "trikor-inline-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	file := filepath.Join(tmp, "inline-values.yaml")
	if err := os.WriteFile(file, inline, 0o600); err != nil {
		return err
	}
	rel, err := filepath.Rel(chartDir, file)
	if err != nil {
		return err
	}
	for _, c := range containers {
		res, err := FindIn(ctx, r, release, chartDir, []string{rel}, func(f string) bool { return f == rel }, w, c)
		if err != nil {
			return err
		}
		if err := each(c, res.Path); err != nil {
			return err
		}
	}
	return nil
}

// sentinelValues builds YAML setting <path>.requests.cpu = Sentinel.
func sentinelValues(path string) []byte {
	var b strings.Builder
	keys := append(strings.Split(path, "."), "requests")
	for i, k := range keys {
		fmt.Fprintf(&b, "%s%s:\n", strings.Repeat("  ", i), k)
	}
	fmt.Fprintf(&b, "%scpu: %s\n", strings.Repeat("  ", len(keys)), Sentinel)
	return []byte(b.String())
}

// hasSentinel reports whether the rendered workload's container got the sentinel CPU request.
// The rendered name may carry a release prefix, so when no document has the exact name, a
// kind + container match is used, but only if exactly one workload has that container
// (otherwise the sentinel could sit in a sibling workload and the wrong key would be chosen).
func hasSentinel(rendered []byte, w domain.WorkloadRef, container string) bool {
	docs, err := yamledit.ParseDocs(rendered)
	if err != nil {
		return false
	}
	var exact, loose []*yaml.Node // resources nodes (may be nil)
	for _, d := range docs {
		root := d
		if len(d.Content) == 1 {
			root = d.Content[0]
		}
		if k := yamledit.Lookup(root, "kind"); k == nil || k.Value != string(w.Kind) || !hasContainer(root, container) {
			continue
		}
		res := yamledit.ContainerResources(root, container)
		if yamledit.MatchesWorkload(d, string(w.Kind), w.Name, "") {
			exact = append(exact, res)
		}
		loose = append(loose, res)
	}
	set := func(res *yaml.Node) bool {
		v := yamledit.LookupPath(res, "requests.cpu")
		return v != nil && v.Value == Sentinel
	}
	if len(exact) > 0 {
		return slices.ContainsFunc(exact, set)
	}
	return len(loose) == 1 && set(loose[0])
}

func hasContainer(obj *yaml.Node, name string) bool {
	cs := yamledit.LookupPath(obj, "spec.template.spec.containers")
	if cs == nil {
		return false
	}
	return slices.ContainsFunc(cs.Content, func(c *yaml.Node) bool {
		n := yamledit.Lookup(c, "name")
		return n != nil && n.Value == name
	})
}

// owningFile returns the most specific values file that already sets path (later valueFiles
// first, then the chart's values.yaml); `{}` and null are placeholders and do not count. When no
// editable file sets it, the target is the highest-precedence editable file (insert=true), which
// overrides any lower read-only setting. A read-only file that outranks every editable file is
// refused: an edit would be overridden.
func owningFile(chartDir string, valueFiles []string, path string, editable func(string) bool) (file string, insert bool, err error) {
	files := slices.Clone(valueFiles)
	slices.Reverse(files)
	files = append(files, "values.yaml")
	target := -1 // highest-precedence editable file
	for i, f := range files {
		if editable(f) {
			target = i
			break
		}
	}
	if target < 0 {
		return "", false, fmt.Errorf("key %q: no values file in the GitOps repo to put it in: %w", path, yamledit.ErrUnsupported)
	}
	for i, f := range files {
		if !setsPath(filepath.Join(chartDir, f), path) {
			continue
		}
		switch {
		case editable(f):
			return f, false, nil
		case i < target:
			return "", false, fmt.Errorf("key %q is set in %s, outside the GitOps repo, which takes precedence over every values file trikor can edit: %w", path, f, yamledit.ErrUnsupported)
		default:
			return files[target], true, nil
		}
	}
	return files[target], true, nil
}

// setsPath reports whether the values file sets path to something other than {} or null.
func setsPath(file, path string) bool {
	src, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	docs, err := yamledit.ParseDocs(src)
	if err != nil || len(docs) == 0 {
		return false
	}
	n := yamledit.LookupPath(docs[0], path)
	return n != nil && !yamledit.IsEmptyValue(n)
}

// checkTree is repofs.CheckTree; a variable so tests can count calls.
var checkTree = repofs.CheckTree

// TreeCache remembers chart directories whose symlink check passed, for one clone: a probe
// renders the same chart several times per container, and the clone does not gain symlinks while
// trikor plans. Failures are not cached (always refused again). Safe for concurrent use.
type TreeCache struct{ ok sync.Map }

// check runs checkTree(dir) unless c (nil = no cache) already saw it pass.
func (c *TreeCache) check(dir string) error {
	dir = filepath.Clean(dir) // "chart/" and "chart" are one entry
	if c != nil {
		if _, ok := c.ok.Load(dir); ok {
			return nil
		}
	}
	if err := checkTree(dir); err != nil {
		return err
	}
	if c != nil {
		c.ok.Store(dir, struct{}{})
	}
	return nil
}

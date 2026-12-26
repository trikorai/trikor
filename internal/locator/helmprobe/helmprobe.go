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

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
)

// Sentinel is the CPU request value written at a candidate key during probing.
const Sentinel = "777m"

// Renderer renders a chart to plain manifests.
type Renderer interface {
	Render(ctx context.Context, release, chartDir string, valueFiles []string, extraValues []byte) ([]byte, error)
}

// ExecRenderer shells out to `helm template` (no cluster access).
type ExecRenderer struct{ Bin string }

// Render implements Renderer.
func (r ExecRenderer) Render(ctx context.Context, release, chartDir string, valueFiles []string, extra []byte) ([]byte, error) {
	if err := validRelease(release); err != nil {
		return nil, err
	}
	if strings.HasPrefix(chartDir, "-") {
		return nil, fmt.Errorf("helm chart dir %q must not start with '-'", chartDir)
	}
	for _, f := range valueFiles {
		if strings.HasPrefix(f, "-") || strings.HasPrefix(filepath.Join(chartDir, f), "-") {
			return nil, fmt.Errorf("helm values file %q must not start with '-'", f)
		}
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
	args := []string{"template", release, chartDir}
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
		if err != nil || d.IsDir() {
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
	for _, path := range Candidates(chartDir, container) {
		out, err := r.Render(ctx, release, chartDir, valueFiles, sentinelValues(path))
		if err != nil {
			return Result{}, err
		}
		if !hasSentinel(out, w, container) {
			continue
		}
		file, insert := owningFile(chartDir, valueFiles, path)
		return Result{ValuesFile: file, Path: path, Insert: insert}, nil
	}
	return Result{}, fmt.Errorf("no values key controls %s container %q (probed %v): %w",
		w, container, Candidates(chartDir, container), yamledit.ErrUnsupported)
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
// first, then the chart's values.yaml); `{}` and null are placeholders and do not count. When none does, it returns the highest-precedence file
// (the last valueFiles entry, else values.yaml) with insert=true.
func owningFile(chartDir string, valueFiles []string, path string) (file string, insert bool) {
	files := slices.Clone(valueFiles)
	slices.Reverse(files)
	files = append(files, "values.yaml")
	for _, f := range files {
		src, err := os.ReadFile(filepath.Join(chartDir, f))
		if err != nil {
			continue
		}
		docs, err := yamledit.ParseDocs(src)
		if err != nil || len(docs) == 0 {
			continue
		}
		if n := yamledit.LookupPath(docs[0], path); n != nil && !yamledit.IsEmptyValue(n) {
			return f, false
		}
	}
	return files[0], true
}

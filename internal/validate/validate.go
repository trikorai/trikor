// Package validate proves a patch changed only the target containers' resources, and to the
// proposed values. It is mandatory before any PR (docs/architecture.md §9.3).
package validate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	qty "github.com/trikorai/trikor/internal/quantity"
	"github.com/trikorai/trikor/internal/repofs"
)

// Validator snapshots the rendered state of a location before and after patching.
type Validator struct {
	// KustomizeBuild renders an overlay dir; defaults to `kubectl kustomize` (local only, no cluster).
	KustomizeBuild func(ctx context.Context, dir string) ([]byte, error)
	// HelmRender renders a chart dir with values files relative to it (`helm template`, local
	// only). Wired in main; nil = Helm values are checked as values only.
	HelmRender func(ctx context.Context, release, namespace, chartDir string, valueFiles []string) ([]byte, error)
	// ChartPull returns a local copy of a remote chart (shared with the locator's cache); nil =
	// remote charts are not rendered, so adding a key to their values is refused.
	ChartPull func(ctx context.Context, repoURL, name, version string) (string, error)
}

// Snapshot returns what Check compares: the manifest file, the rendered overlay, or the values file.
func (v Validator) Snapshot(ctx context.Context, repoDir string, loc domain.SourceLocation) ([]byte, error) {
	path := filepath.Join(repoDir, loc.FilePath)
	switch loc.Format {
	case domain.Kustomize:
		build := v.KustomizeBuild
		if build == nil {
			build = KubectlKustomize
		}
		return build(ctx, path)
	case domain.Manifest, domain.HelmValues, domain.HelmValuesInline:
		b, err := repofs.ReadFile(repoDir, loc.FilePath)
		if err != nil {
			return nil, fmt.Errorf("snapshot %s: %w", loc.FilePath, err)
		}
		if loc.Format == domain.Manifest {
			return b, nil
		}
		if loc.Format == domain.HelmValuesInline && (loc.Chart == nil || loc.Chart.Inline == nil) {
			return nil, fmt.Errorf("snapshot %s: inline values without Chart.Inline", loc.FilePath)
		}
		if loc.Chart == nil || (loc.Chart.Dir == "" && loc.Chart.Inline == nil && loc.Chart.RepoURL == "") {
			return b, nil
		}
		return v.helmSnapshot(ctx, repoDir, loc.Chart, b)
	default:
		return nil, fmt.Errorf("unknown source format %q", loc.Format)
	}
}

// KubectlKustomize renders dir with `kubectl kustomize` (pure local build).
func KubectlKustomize(ctx context.Context, dir string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "kubectl", "kustomize", dir)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl kustomize %s: %w: %s", dir, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// Check fails unless after == before except for the target containers' resources,
// which must equal the proposed values.
func (Validator) Check(before, after []byte, loc domain.SourceLocation, rec domain.Recommendation) error {
	if loc.Format == domain.HelmValues || loc.Format == domain.HelmValuesInline {
		return checkHelm(before, after, loc, rec)
	}
	return checkObjects(before, after, rec)
}

func checkObjects(before, after []byte, rec domain.Recommendation) error {
	b, err := decodeAll(before)
	if err != nil {
		return fmt.Errorf("before: %w", err)
	}
	a, err := decodeAll(after)
	if err != nil {
		return fmt.Errorf("after: %w", err)
	}
	if len(a) != len(b) {
		return fmt.Errorf("document count changed: %d → %d", len(b), len(a))
	}
	found := false
	for i := range a {
		if !isWorkload(a[i], rec.Workload) {
			continue
		}
		found = true
		for _, c := range rec.Containers {
			ra := popContainerResources(a[i], c.Container)
			if err := notDrifted(popContainerResources(b[i], c.Container), c.Current); err != nil {
				return fmt.Errorf("container %s: %w", c.Container, err)
			}
			if err := matches(ra, c.Proposed); err != nil {
				return fmt.Errorf("container %s: %w", c.Container, err)
			}
		}
	}
	if !found {
		return fmt.Errorf("%s not present in rendered output", rec.Workload)
	}
	if !reflect.DeepEqual(a, b) {
		return errors.New("patch changed something other than the target resources")
	}
	return nil
}

func checkValues(before, after []byte, paths map[string]string, rec domain.Recommendation) error {
	b, err := decodeValues(before)
	if err != nil {
		return fmt.Errorf("before values: %w", err)
	}
	a, err := decodeValues(after)
	if err != nil {
		return fmt.Errorf("after values: %w", err)
	}
	if len(a) != len(b) {
		return fmt.Errorf("document count changed: %d → %d", len(b), len(a))
	}
	for _, c := range rec.Containers {
		p, ok := paths[c.Container]
		if !ok {
			return fmt.Errorf("no values path for container %s", c.Container)
		}
		i, err := valuesDoc(b, p)
		if err != nil {
			return fmt.Errorf("container %s: %w", c.Container, err)
		}
		ra := popPath(a[i], p)
		if err := notDrifted(popPath(b[i], p), c.Current); err != nil {
			return fmt.Errorf("container %s at %s: %w", c.Container, p, err)
		}
		if err := matches(ra, c.Proposed); err != nil {
			return fmt.Errorf("container %s at %s: %w", c.Container, p, err)
		}
	}
	if !reflect.DeepEqual(a, b) {
		return errors.New("patch changed values other than the target resources")
	}
	return nil
}

// matches compares a decoded resources map with the proposed values (0 = key absent).
func matches(res any, want domain.Resources) error {
	m, _ := res.(map[string]any)
	got := domain.Resources{}
	var err error
	if got.CPURequestMilli, err = quantity(m, "requests", "cpu", true); err != nil {
		return err
	}
	if got.CPULimitMilli, err = quantity(m, "limits", "cpu", true); err != nil {
		return err
	}
	if got.MemRequestBytes, err = quantity(m, "requests", "memory", false); err != nil {
		return err
	}
	if got.MemLimitBytes, err = quantity(m, "limits", "memory", false); err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("resources are %+v, want %+v", got, want)
	}
	return nil
}

// notDrifted checks that every target value the file declares before the patch equals what the
// cluster runs. Keys the file leaves out (LimitRange or chart defaults) are not checked.
func notDrifted(res any, cur domain.Resources) error {
	m, _ := res.(map[string]any)
	for _, f := range []struct {
		group, key string
		milli      bool
		want       int64
	}{
		{"requests", "cpu", true, cur.CPURequestMilli},
		{"limits", "cpu", true, cur.CPULimitMilli},
		{"requests", "memory", false, cur.MemRequestBytes},
		{"limits", "memory", false, cur.MemLimitBytes},
	} {
		g, _ := m[f.group].(map[string]any)
		if v, ok := g[f.key]; !ok || v == nil {
			continue
		}
		got, err := quantity(m, f.group, f.key, f.milli)
		if err != nil {
			return err
		}
		if got != f.want {
			running := fmt.Sprintf("%d bytes", f.want)
			if f.milli {
				running = fmt.Sprintf("%dm", f.want)
			}
			return fmt.Errorf("drift: file declares %s.%s = %v but the cluster runs %s; sync the cluster or the file first", f.group, f.key, g[f.key], running)
		}
	}
	return nil
}

func quantity(m map[string]any, group, key string, milli bool) (int64, error) {
	g, _ := m[group].(map[string]any)
	v, ok := g[key]
	if !ok || v == nil {
		return 0, nil
	}
	q, err := qty.Parse(fmt.Sprint(v))
	if err != nil {
		return 0, fmt.Errorf("%s.%s: %w", group, key, err)
	}
	if milli {
		return q.MilliValue(), nil
	}
	return q.Value(), nil
}

func decodeValues(src []byte) ([]map[string]any, error) {
	docs, err := decodeAll(src)
	if err == nil && len(docs) == 0 {
		err = errors.New("file is empty")
	}
	return docs, err
}

func decodeAll(src []byte) ([]map[string]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(src))
	var out []map[string]any
	for {
		var m map[string]any
		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if m != nil {
			out = append(out, m)
		}
	}
}

func isWorkload(obj map[string]any, w domain.WorkloadRef) bool {
	meta, _ := obj["metadata"].(map[string]any)
	ns, _ := meta["namespace"].(string)
	return obj["kind"] == string(w.Kind) && meta["name"] == w.Name && (ns == "" || ns == w.Namespace)
}

// popContainerResources takes the target values out of spec.template.spec.containers[name].resources.
func popContainerResources(obj map[string]any, container string) any {
	spec, _ := obj["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	pod, _ := tmpl["spec"].(map[string]any)
	cs, _ := pod["containers"].([]any)
	for _, c := range cs {
		cm, _ := c.(map[string]any)
		if cm["name"] == container {
			return takeTarget(cm, "resources")
		}
	}
	return nil
}

// popPath takes the target values out of the resources block at a dot path.
// valuesDoc mirrors yamledit.PathNode: the first document when it has path (a plain values
// file), otherwise the one later document that has it (a Flux HelmRelease file).
func valuesDoc(docs []map[string]any, path string) (int, error) {
	if hasPath(docs[0], path) {
		return 0, nil
	}
	found := -1
	for i := 1; i < len(docs); i++ {
		if hasPath(docs[i], path) {
			if found >= 0 {
				return 0, fmt.Errorf("path %q is set in several documents", path)
			}
			found = i
		}
	}
	if found < 0 {
		return 0, fmt.Errorf("values path %q not present in file", path)
	}
	return found, nil
}

func hasPath(obj map[string]any, path string) bool {
	keys := strings.Split(path, ".")
	m := obj
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			return false
		}
		m = next
	}
	_, ok := m[keys[len(keys)-1]]
	return ok
}

func popPath(obj map[string]any, path string) any {
	keys := strings.Split(path, ".")
	m := obj
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			return nil
		}
		m = next
	}
	return takeTarget(m, keys[len(keys)-1])
}

// takeTarget returns the cpu/memory requests/limits of the resources block m[key] and removes
// only those keys from it (then any group or block they leave empty). Every other key, such as
// nvidia.com/gpu, ephemeral-storage or claims, stays in place for the whole-object comparison.
func takeTarget(m map[string]any, key string) any {
	res, _ := m[key].(map[string]any)
	target := map[string]any{}
	for _, group := range []string{"requests", "limits"} {
		g, _ := res[group].(map[string]any)
		picked := map[string]any{}
		for _, k := range []string{"cpu", "memory"} {
			if v, ok := g[k]; ok {
				picked[k] = v
				delete(g, k)
			}
		}
		target[group] = picked
		if v, ok := res[group]; ok && (v == nil || len(g) == 0) {
			delete(res, group)
		}
	}
	if v, ok := m[key]; ok && (v == nil || (res != nil && len(res) == 0)) {
		delete(m, key)
	}
	return target
}

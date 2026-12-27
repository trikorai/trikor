package guard

import (
	"fmt"
	"strconv"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/quantity"
)

// File is one manifest file's content; Path is how it is reported (repo-relative).
type File struct {
	Path string
	Src  []byte
}

// workload is one workload document as declared.
type workload struct {
	ref        domain.WorkloadRef
	file       string
	line       int
	replicas   int32 // the count it is priced at
	perNode    bool  // DaemonSet: replicas = the configured node count
	transient  bool  // CronJob/Job: no cost estimate
	notes      []string
	containers []container
}

type container struct {
	name    string
	line    int
	res     domain.Resources // 0 = not set
	invalid []string         // quantities that do not parse
}

// hpa is a HorizontalPodAutoscaler's target and bounds.
type hpa struct {
	name, namespace, kind, target string
	min, max                      int32
}

// podSpecPath is where each supported kind keeps its pod spec.
var podSpecPath = map[string][]string{
	string(domain.Deployment):  {"spec", "template", "spec"},
	string(domain.StatefulSet): {"spec", "template", "spec"},
	string(domain.DaemonSet):   {"spec", "template", "spec"},
	"ReplicaSet":               {"spec", "template", "spec"},
	string(domain.Job):         {"spec", "template", "spec"},
	string(domain.CronJob):     {"spec", "jobTemplate", "spec", "template", "spec"},
	"Pod":                      {"spec"},
}

// parseSide reads every file of one side of the change. Files that are not plain YAML and
// documents that cannot be priced are returned as skipped, never guessed at.
func parseSide(files []File, daemonSetNodes int) ([]workload, []skipped) {
	var ws []workload
	var hpas []hpa
	var skips []skipped
	for _, f := range files {
		docs, err := yamledit.ParseDocs(f.Src)
		if err != nil {
			skips = append(skips, skipped{f.Path, "not plain YAML (a template? render it and compare with --before): " + err.Error()})
			continue
		}
		for _, d := range docs {
			root := d
			if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
				root = root.Content[0]
			}
			kind := value(yamledit.Lookup(root, "kind"))
			if kind == "HorizontalPodAutoscaler" {
				hpas = append(hpas, parseHPA(root))
				continue
			}
			if _, ok := podSpecPath[kind]; !ok {
				continue
			}
			w, reason := parseWorkload(f.Path, kind, root, daemonSetNodes)
			if reason != "" {
				skips = append(skips, skipped{f.Path, reason})
				continue
			}
			ws = append(ws, w)
		}
	}
	applyHPAs(ws, hpas)
	return ws, skips
}

type skipped struct{ file, reason string }

func parseWorkload(file, kind string, root *yaml.Node, daemonSetNodes int) (workload, string) {
	meta := yamledit.Lookup(root, "metadata")
	w := workload{
		ref: domain.WorkloadRef{
			Namespace: value(yamledit.Lookup(meta, "namespace")),
			Kind:      domain.WorkloadKind(kind),
			Name:      value(yamledit.Lookup(meta, "name")),
		},
		file: file, line: root.Line, replicas: 1,
	}
	id := kind + "/" + w.ref.Name
	if w.ref.Name == "" {
		return w, kind + " without metadata.name"
	}
	spec := root
	for _, k := range podSpecPath[kind] {
		spec = yamledit.Lookup(spec, k)
	}
	cs := yamledit.Lookup(spec, "containers")
	if cs == nil || cs.Kind != yaml.SequenceNode || len(cs.Content) == 0 {
		return w, id + ": no containers (a kustomize patch? render it and compare with --before)"
	}
	images := 0
	for _, c := range cs.Content {
		if value(yamledit.Lookup(c, "image")) != "" {
			images++
		}
		w.containers = append(w.containers, parseContainer(c))
	}
	if images == 0 {
		return w, id + ": no container image (a kustomize patch? render it and compare with --before)"
	}
	switch domain.WorkloadKind(kind) {
	case domain.DaemonSet:
		w.perNode, w.replicas = true, int32(daemonSetNodes) // #nosec G115 -- config bounds it to int32
		w.notes = append(w.notes, fmt.Sprintf("DaemonSet: priced on %d node(s) (check.daemonSetNodes)", daemonSetNodes))
	case domain.CronJob, domain.Job:
		w.transient = true
		w.notes = append(w.notes, "cost: not estimated for CronJobs/Jobs (pods are short-lived)")
	default:
		if n := yamledit.Lookup(yamledit.Lookup(root, "spec"), "replicas"); n != nil {
			r, err := strconv.ParseInt(n.Value, 10, 32)
			if err != nil || r < 0 {
				return w, fmt.Sprintf("%s: replicas %q is not a number", id, n.Value)
			}
			w.replicas = int32(r)
		}
	}
	return w, ""
}

func parseContainer(c *yaml.Node) container {
	name := yamledit.Lookup(c, "name")
	out := container{name: value(name), line: c.Line}
	if name != nil {
		out.line = name.Line
	}
	res := yamledit.Lookup(c, "resources")
	q := func(group, key string, milli bool) int64 {
		n := yamledit.Lookup(yamledit.Lookup(res, group), key)
		if n == nil || n.Value == "" {
			return 0
		}
		v, err := quantity.Parse(n.Value)
		if err != nil {
			out.invalid = append(out.invalid, fmt.Sprintf("%s.%s %q", group, key, n.Value))
			return 0
		}
		if milli {
			return v.MilliValue()
		}
		return v.Value()
	}
	out.res = domain.Resources{
		CPURequestMilli: q("requests", "cpu", true), CPULimitMilli: q("limits", "cpu", true),
		MemRequestBytes: q("requests", "memory", false), MemLimitBytes: q("limits", "memory", false),
	}
	// Kubernetes defaults an unset request to the limit.
	if out.res.CPURequestMilli == 0 {
		out.res.CPURequestMilli = out.res.CPULimitMilli
	}
	if out.res.MemRequestBytes == 0 {
		out.res.MemRequestBytes = out.res.MemLimitBytes
	}
	return out
}

func parseHPA(root *yaml.Node) hpa {
	spec := yamledit.Lookup(root, "spec")
	ref := yamledit.Lookup(spec, "scaleTargetRef")
	meta := yamledit.Lookup(root, "metadata")
	h := hpa{
		name: value(yamledit.Lookup(meta, "name")), namespace: value(yamledit.Lookup(meta, "namespace")),
		kind: value(yamledit.Lookup(ref, "kind")), target: value(yamledit.Lookup(ref, "name")), min: 1,
	}
	if v, err := strconv.ParseInt(value(yamledit.Lookup(spec, "minReplicas")), 10, 32); err == nil && v > 0 {
		h.min = int32(v)
	}
	if v, err := strconv.ParseInt(value(yamledit.Lookup(spec, "maxReplicas")), 10, 32); err == nil {
		h.max = int32(v)
	}
	return h
}

// applyHPAs prices an HPA-scaled workload at minReplicas: the HPA owns the replica count, and
// the minimum is the one count the manifests guarantee.
func applyHPAs(ws []workload, hpas []hpa) {
	for _, h := range hpas {
		for i := range ws {
			w := &ws[i]
			if string(w.ref.Kind) != h.kind || w.ref.Name != h.target || w.ref.Namespace != h.namespace || w.perNode || w.transient {
				continue
			}
			w.replicas = h.min
			w.notes = append(w.notes, fmt.Sprintf("HPA %s: priced at minReplicas %d (scales up to %d)", h.name, h.min, h.max))
		}
	}
}

func value(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	return n.Value
}

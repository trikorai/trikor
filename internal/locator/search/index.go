package search

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
)

// Index caches what Locate reads from one clone: the plain-manifest documents under each scope
// and the repo's kustomization files. A clone does not change while trikor locates workloads
// (patching starts after planning), so each is read once, not once per workload. It is safe for
// concurrent use. The zero value is not usable; call NewIndex.
type Index struct {
	repoDir string
	mu      sync.Mutex
	scopes  map[string]*scopeScan
	kust    struct {
		once  sync.Once
		files []string
		err   error
	}
}

type scopeScan struct {
	once sync.Once
	docs []manifestDoc
	err  error
}

// manifestDoc is one document of a plain manifest: enough to match a workload.
type manifestDoc struct {
	rel          string // slash-separated, relative to the repo
	kind, name   string
	namespace    string
	hasNamespace bool
}

// NewIndex returns an empty index for the clone at repoDir.
func NewIndex(repoDir string) *Index {
	return &Index{repoDir: repoDir, scopes: map[string]*scopeScan{}}
}

// manifests returns the documents of every plain manifest under scope, in walk order.
func (x *Index) manifests(scope string) ([]manifestDoc, error) {
	scope = filepath.Clean(scope) // "apps/", "./apps" and "apps" are one scan ("" becomes ".")
	x.mu.Lock()
	s := x.scopes[scope]
	if s == nil {
		s = &scopeScan{}
		x.scopes[scope] = s
	}
	x.mu.Unlock()
	s.once.Do(func() { s.docs, s.err = scanManifests(x.repoDir, scope) })
	return s.docs, s.err
}

func (x *Index) kustomizations() ([]string, error) {
	x.kust.once.Do(func() { x.kust.files, x.kust.err = findKustomizations(x.repoDir) })
	return x.kust.files, x.kust.err
}

// scanManifests parses every plain manifest under scope once (templated or invalid YAML is not a
// plain manifest and is skipped, as before).
func scanManifests(repoDir, scope string) ([]manifestDoc, error) {
	root := filepath.Join(repoDir, scope)
	var out []manifestDoc
	err := Walk(root, func(path string) error {
		src, err := os.ReadFile(path)
		if err != nil {
			return nil //nolint:nilerr // unreadable: not a manifest trikor can patch
		}
		if !mayHoldWorkload(src) {
			return nil // no workload kind in the text: skip parsing (CRDs, test data, ...)
		}
		docs, err := yamledit.ParseDocs(src)
		if err != nil {
			return nil //nolint:nilerr // templated or invalid YAML
		}
		rel, _ := filepath.Rel(repoDir, path)
		for _, d := range docs {
			out = append(out, docOf(filepath.ToSlash(rel), d))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("search %s: %w", root, err)
	}
	return out, nil
}

func docOf(rel string, d *yaml.Node) manifestDoc {
	root := d
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	m := manifestDoc{rel: rel}
	if v := yamledit.Lookup(root, "kind"); v != nil {
		m.kind = v.Value
	}
	meta := yamledit.Lookup(root, "metadata")
	if v := yamledit.Lookup(meta, "name"); v != nil {
		m.name = v.Value
	}
	if v := yamledit.Lookup(meta, "namespace"); v != nil {
		m.namespace, m.hasNamespace = v.Value, true
	}
	return m
}

// matches mirrors yamledit.MatchesWorkload: same kind and name, and a namespace that is unset,
// empty, or equal (an empty workload namespace matches any). namespaced: it was set and equal.
func (m manifestDoc) matches(kind, name, namespace string) (namespaced, ok bool) {
	if m.kind != kind || m.name != name {
		return false, false
	}
	if m.hasNamespace && m.namespace != "" && namespace != "" && m.namespace != namespace {
		return false, false
	}
	return m.hasNamespace && m.namespace == namespace, true
}

// workloadKinds are the kinds Locate looks for ("Job" also covers "CronJob").
var workloadKinds = [][]byte{[]byte(domain.Deployment), []byte(domain.StatefulSet), []byte(domain.DaemonSet), []byte(domain.Job)}

// mayHoldWorkload is a cheap, safe pre-filter: a document's kind is literal text in the file,
// unless it is written with a YAML escape ("\u0044eployment"), so such files are always parsed.
func mayHoldWorkload(src []byte) bool {
	if bytes.Contains(src, []byte(`\u`)) || bytes.Contains(src, []byte(`\U`)) || bytes.Contains(src, []byte(`\x`)) {
		return true
	}
	return slices.ContainsFunc(workloadKinds, func(k []byte) bool { return bytes.Contains(src, k) })
}

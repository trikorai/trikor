package yamledit

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/quantity"
)

// FuzzSetResources checks the editor's core promise on arbitrary YAML: the document's `r` mapping
// is the resources block; after an edit, the decoded YAML differs from the original only in
// r.requests/limits.cpu/memory, and those hold exactly the proposed values. Refusing is fine,
// but only with ErrUnsupported.
//
//	go test ./internal/patcher/yamledit -fuzz FuzzSetResources -fuzztime 60s
func FuzzSetResources(f *testing.F) {
	seeds := []string{
		"r:\n  requests:\n    cpu: 500m\n    memory: 256Mi\n  limits:\n    cpu: 1\n    memory: 256Mi\n",
		"r:\n  requests:\n    cpu: \"500m\" # c\n    memory: '256Mi'\n",
		"r:\n  requests: {cpu: 500m, memory: 256Mi}\n  limits: {memory: 1Gi}\n",
		"r: {requests: {cpu: 1}}\n",
		"a: 1\nr:\n  limits:\n    cpu: 2\n    nvidia.com/gpu: 1\n  requests:\n    cpu: 1\nz: [1, 2]\n",
		"r:\n  requests:\n    cpu: 500m\n    note: |\n      x\n\n      y\n# trailing\nnext: 1\n",
		"r: &x\n  requests:\n    cpu: 500m\nb: *x\n",
		"base: &b\n  cpu: 100m\nr:\n  requests:\n    <<: *b\n    memory: 64Mi\n",
		"r:\r\n  requests:\r\n    cpu: 500m\r\n",
		"---\nkind: X\n---\nr:\n    requests:\n        cpu: 250m\n...\n",
		"r:\n  requests:\n    cpu: 500m",
		"r:\n  limits:\n  requests:\n    cpu: 1\n",
		"r:\n  - cpu\n",
	}
	for i, s := range seeds {
		f.Add(s, uint16(i*37), uint16(i*91), uint16(i*13), uint16(i*7), uint8(i))
	}
	f.Fuzz(func(t *testing.T, src string, cpuReq, memReq, cpuLim, memLim uint16, zero uint8) {
		docs, err := ParseDocs([]byte(src))
		if err != nil || len(docs) == 0 || !decodes(src) {
			return // invalid input (e.g. duplicate keys): nothing to preserve
		}
		root := docRoot(docs[len(docs)-1])
		res := Lookup(root, "r")
		cur, ok := currentOf(res)
		if !ok {
			return
		}
		prop := domain.Resources{
			CPURequestMilli: 10 + int64(cpuReq),
			MemRequestBytes: (32 + int64(memReq)) << 20,
			CPULimitMilli:   10 + int64(cpuLim),
			MemLimitBytes:   (32 + int64(memLim)) << 20,
		}
		for bit, v := range []*int64{&prop.CPURequestMilli, &prop.MemRequestBytes, &prop.CPULimitMilli, &prop.MemLimitBytes} {
			if zero&(1<<bit) != 0 {
				*v = 0 // remove the key
			}
		}
		out, err := SetResources([]byte(src), res, cur, prop)
		if err != nil {
			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("error is not ErrUnsupported: %v\nsrc:\n%q", err, src)
			}
			return
		}
		checkOnlyTargetChanged(t, src, string(out), prop)
	})
}

// currentOf reads the four target values; false when the block has a shape the fuzz check
// cannot model (non-scalar or unparsable values, merge keys or aliases inside the groups).
func currentOf(res *yaml.Node) (domain.Resources, bool) {
	var r domain.Resources
	if res == nil || res.Kind != yaml.MappingNode {
		return r, false
	}
	for _, g := range []string{"requests", "limits"} {
		gn := Lookup(res, g)
		if gn == nil || (gn.Kind == yaml.ScalarNode && gn.Tag == "!!null") {
			continue
		}
		if gn.Kind != yaml.MappingNode {
			return r, false
		}
		for i := 0; i+1 < len(gn.Content); i += 2 {
			if gn.Content[i].Value == "<<" {
				return r, false
			}
		}
	}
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
		v := LookupPath(res, f.path)
		if v == nil {
			continue
		}
		if v.Kind != yaml.ScalarNode {
			return r, false
		}
		q, err := quantity.Parse(v.Value)
		if err != nil || q.Sign() <= 0 {
			return r, false
		}
		if f.milli {
			*f.dst = q.MilliValue()
		} else {
			*f.dst = q.Value()
		}
	}
	return r, true
}

func decodes(src string) bool {
	dec := yaml.NewDecoder(bytes.NewReader([]byte(src)))
	for {
		var v any
		if err := dec.Decode(&v); errors.Is(err, io.EOF) {
			return true
		} else if err != nil {
			return false
		}
	}
}

func decodeAll(t *testing.T, src string) []any {
	t.Helper()
	dec := yaml.NewDecoder(bytes.NewReader([]byte(src)))
	var out []any
	for {
		var v any
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("edited YAML no longer parses: %v\n%q", err, src)
		}
		out = append(out, stringKeys(v))
	}
}

func checkOnlyTargetChanged(t *testing.T, before, after string, prop domain.Resources) {
	t.Helper()
	b, a := decodeAll(t, before), decodeAll(t, after)
	if len(a) != len(b) || len(a) == 0 {
		t.Fatalf("document count %d → %d\nbefore %q\nafter  %q", len(b), len(a), before, after)
	}
	got := takeTarget(a[len(a)-1])
	takeTarget(b[len(b)-1])
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("edit changed more than the target values\nbefore %q\nafter  %q", before, after)
	}
	if got != prop {
		t.Fatalf("target values = %+v, want %+v\nafter %q", got, prop, after)
	}
}

// takeTarget removes r.{requests,limits}.{cpu,memory} from a decoded document (dropping groups
// and r itself when left empty) and returns the removed values.
func takeTarget(doc any) domain.Resources {
	var got domain.Resources
	m, _ := doc.(map[string]any)
	r, _ := m["r"].(map[string]any)
	for _, f := range []struct {
		group, key string
		milli      bool
		dst        *int64
	}{
		{"requests", "cpu", true, &got.CPURequestMilli},
		{"requests", "memory", false, &got.MemRequestBytes},
		{"limits", "cpu", true, &got.CPULimitMilli},
		{"limits", "memory", false, &got.MemLimitBytes},
	} {
		g, _ := r[f.group].(map[string]any)
		v, ok := g[f.key]
		if !ok {
			continue
		}
		delete(g, f.key)
		if q, err := quantity.Parse(fmt.Sprint(v)); err == nil {
			if f.milli {
				*f.dst = q.MilliValue()
			} else {
				*f.dst = q.Value()
			}
		}
	}
	for _, g := range []string{"requests", "limits"} {
		if v, ok := r[g]; ok {
			if gm, _ := v.(map[string]any); v == nil || len(gm) == 0 {
				delete(r, g)
			}
		}
	}
	if v, ok := m["r"]; ok && (v == nil || len(r) == 0) {
		delete(m, "r")
	}
	return got
}

// FuzzInsertResources: never panics, and anything it returns passed verifyInsert (only the new
// mapping was added), so it must parse and contain the proposed values at the path.
func FuzzInsertResources(f *testing.F) {
	for _, s := range []string{
		"api:\n  image: x\n", "", "# c\n", "api: {}\n", "a: 1\nb:\n  c: 2\n", "api:\n  resources: {}\n",
		"api:\r\n  image: x\r\n", "x: &a\n  y: 1\nz: *a\n", "api: [1]\n", "---\na: 1\n---\nb: 2\n",
	} {
		f.Add(s, "api.resources", uint8(0))
		f.Add(s, "server.api.resources", uint8(1))
	}
	f.Fuzz(func(t *testing.T, src, path string, doc uint8) {
		if path == "" || strings.Contains(path, "..") || strings.HasPrefix(path, ".") || strings.HasSuffix(path, ".") {
			return
		}
		prop := domain.Resources{CPURequestMilli: 100, MemRequestBytes: 64 << 20}
		out, err := InsertResources([]byte(src), int(doc%3), path, prop)
		if err != nil {
			return
		}
		docs, err := ParseDocs(out)
		if err != nil {
			t.Fatalf("output does not parse: %v\n%s", err, out)
		}
		if len(docs) == 0 {
			t.Fatalf("no documents in output:\n%s", out)
		}
	})
}

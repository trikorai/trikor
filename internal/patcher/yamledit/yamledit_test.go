package yamledit

import (
	"errors"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
)

const mi = int64(1) << 20

// edit runs SetResources on the resources block found at path in the first document.
func editAt(t *testing.T, src, path string, cur, prop domain.Resources) (string, error) {
	t.Helper()
	docs, err := ParseDocs([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	out, err := SetResources([]byte(src), LookupPath(docs[0], path), cur, prop)
	return string(out), err
}

func TestSetResources(t *testing.T) {
	cpuMem := domain.Resources{CPURequestMilli: 500, MemRequestBytes: 256 * mi}
	tests := []struct {
		name      string
		src       string
		path      string
		cur, prop domain.Resources
		want      string // "" = expect ErrUnsupported
	}{
		{
			name: "replace keeps comments and millicore style",
			src:  "r:\n  requests:\n    cpu: 500m # keep\n    memory: 256Mi\n",
			path: "r", cur: cpuMem, prop: domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 128 * mi},
			want: "r:\n  requests:\n    cpu: 1000m # keep\n    memory: 128Mi\n",
		},
		{
			name: "whole cores become millicores only when needed",
			src:  "r:\n  requests:\n    cpu: 1\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 1000}, prop: domain.Resources{CPURequestMilli: 2000},
			want: "r:\n  requests:\n    cpu: 2\n",
		},
		{
			name: "single and double quotes kept",
			src:  "r:\n  requests:\n    cpu: '500m'\n    memory: \"256Mi\"\n", path: "r",
			cur: cpuMem, prop: domain.Resources{CPURequestMilli: 250, MemRequestBytes: 64 * mi},
			want: "r:\n  requests:\n    cpu: '250m'\n    memory: \"64Mi\"\n",
		},
		{
			name: "flow mapping value replace",
			src:  "r:\n  requests: {cpu: 500m, memory: 256Mi}\n", path: "r",
			cur: cpuMem, prop: domain.Resources{CPURequestMilli: 250, MemRequestBytes: 64 * mi},
			want: "r:\n  requests: {cpu: 250m, memory: 64Mi}\n",
		},
		{
			name: "non-ASCII before the value on the same line",
			src:  "r:\n  requests: {\"é\": x, cpu: 500m}\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 250},
			want: "r:\n  requests: {\"é\": x, cpu: 250m}\n",
		},
		{
			name: "delete last limit removes the group line",
			src:  "r:\n  limits:\n    cpu: 1\n  requests:\n    cpu: 500m\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 500, CPULimitMilli: 1000}, prop: domain.Resources{CPURequestMilli: 500},
			want: "r:\n  requests:\n    cpu: 500m\n",
		},
		{
			name: "delete keeps a group with other keys",
			src:  "r:\n  limits:\n    cpu: 1\n    nvidia.com/gpu: 1\n", path: "r",
			cur: domain.Resources{CPULimitMilli: 1000}, prop: domain.Resources{},
			want: "r:\n  limits:\n    nvidia.com/gpu: 1\n",
		},
		{
			name: "insert into existing group and a new group",
			src:  "r:\n  requests:\n    cpu: 500m\nnext: 1\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 500, MemRequestBytes: 64 * mi, CPULimitMilli: 1000},
			want: "r:\n  requests:\n    cpu: 500m\n    memory: 64Mi\n  limits:\n    cpu: 1\nnext: 1\n",
		},
		{
			name: "insert into a last existing group before a new group",
			src:  "r:\n  limits:\n    nvidia.com/gpu: 1\nnext: 1\n", path: "r",
			cur: domain.Resources{}, prop: domain.Resources{CPURequestMilli: 100, CPULimitMilli: 200},
			want: "r:\n  limits:\n    nvidia.com/gpu: 1\n    cpu: 200m\n  requests:\n    cpu: 100m\nnext: 1\n",
		},
		{
			name: "two inserts at EOF without trailing newline",
			src:  "r:\n  limits:\n    nvidia.com/gpu: 1", path: "r",
			cur: domain.Resources{}, prop: domain.Resources{CPURequestMilli: 100, CPULimitMilli: 200},
			want: "r:\n  limits:\n    nvidia.com/gpu: 1\n    cpu: 200m\n  requests:\n    cpu: 100m\n",
		},
		{
			name: "insert at EOF without trailing newline",
			src:  "r:\n  requests:\n    cpu: 500m", path: "r",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 500, MemRequestBytes: 64 * mi},
			want: "r:\n  requests:\n    cpu: 500m\n    memory: 64Mi\n",
		},
		{
			name: "insert after a block scalar lands after its last line",
			src:  "r:\n  requests:\n    cpu: 500m\n    note: |\n      line one\n      line two\nnext: 1\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 500, CPULimitMilli: 1000},
			want: "r:\n  requests:\n    cpu: 500m\n    note: |\n      line one\n      line two\n  limits:\n    cpu: 1\nnext: 1\n",
		},
		{
			name: "insert keeps trailing comment of next section in place",
			src:  "r:\n  requests:\n    cpu: 500m\n\n# next section\nnext: 1\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 500, MemRequestBytes: 64 * mi},
			want: "r:\n  requests:\n    cpu: 500m\n    memory: 64Mi\n\n# next section\nnext: 1\n",
		},
		{
			name: "CRLF line endings are kept on inserted lines",
			src:  "r:\r\n  requests:\r\n    cpu: 500m\r\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 250, MemRequestBytes: 64 * mi},
			want: "r:\r\n  requests:\r\n    cpu: 250m\r\n    memory: 64Mi\r\n",
		},
		{
			name: "anchored resources shared by an alias",
			src:  "a:\n  resources: &r\n    requests:\n      cpu: 500m\nb:\n  resources: *r\n", path: "a.resources",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 250},
		},
		{
			name: "anchored ancestor shared by an alias",
			src:  "a: &a\n  resources:\n    requests:\n      cpu: 500m\nb: *a\n", path: "a.resources",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 250},
		},
		{
			name: "anchor that nothing aliases is fine",
			src:  "a: &a\n  resources:\n    requests:\n      cpu: 500m\n", path: "a.resources",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 250},
			want: "a: &a\n  resources:\n    requests:\n      cpu: 250m\n",
		},
		{name: "block scalar ends the file without a newline", src: "r:\n  requests:\n    cpu: 1\n  note: |\n    x", path: "r",
			cur: domain.Resources{CPURequestMilli: 1000}, prop: domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2000}},
		{name: "bare CR line breaks", src: "r:\r  requests:\n    cpu: 1\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 1000}, prop: domain.Resources{CPURequestMilli: 500}},
		{name: "unicode line separator", src: "r:\n  requests:\u2028    cpu: 1\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 1000}, prop: domain.Resources{CPURequestMilli: 500}},
		{name: "flow resources insert", src: "r: {requests: {cpu: 1}}\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 1000}, prop: domain.Resources{CPURequestMilli: 1000, MemRequestBytes: 64 * mi}},
		{name: "flow group delete", src: "r:\n  limits: {cpu: 1}\n", path: "r",
			cur: domain.Resources{CPULimitMilli: 1000}, prop: domain.Resources{}},
		{name: "empty resources", src: "r: {}\n", path: "r",
			cur: domain.Resources{}, prop: domain.Resources{CPURequestMilli: 100}},
		{name: "null resources", src: "r:\n", path: "r",
			cur: domain.Resources{}, prop: domain.Resources{CPURequestMilli: 100}},
		{name: "block scalar value", src: "r:\n  requests:\n    cpu: |\n      500m\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 250}},
		{name: "tagged value", src: "r:\n  requests:\n    cpu: !!str 500m\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 250}},
		{name: "alias value", src: "x: &c 500m\nr:\n  requests:\n    cpu: *c\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 500}, prop: domain.Resources{CPURequestMilli: 250}},
		{name: "group is an alias", src: "x: &g {cpu: 1}\nr:\n  requests: *g\n", path: "r",
			cur: domain.Resources{CPURequestMilli: 1000}, prop: domain.Resources{CPURequestMilli: 1000, MemRequestBytes: mi}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := editAt(t, tt.src, tt.path, tt.cur, tt.prop)
			if tt.want == "" {
				if !errors.Is(err, ErrUnsupported) {
					t.Fatalf("want ErrUnsupported, got err=%v out=%q", err, got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

// The self-check compares decoded documents. Keys of different YAML types that print alike
// (int 0 from `000`, float 0 from `.00`) are different keys and must stay apart; and the path to
// the block may pass through a non-string key.
func TestSetResourcesNonStringKeys(t *testing.T) {
	tests := []struct{ name, src, want string }{
		{
			name: "colliding keys elsewhere",
			src:  "r:\n  requests:\n    cpu: 1\n000: \n.00: 0.\n",
			want: "r:\n  requests:\n    cpu: 500m\n000: \n.00: 0.\n",
		},
		{
			name: "block under an int key",
			src:  "007:\n  r:\n    requests:\n      cpu: 1\n8: x\n",
			want: "007:\n  r:\n    requests:\n      cpu: 500m\n8: x\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for range 50 { // map order is random: a collision shows up as a flaky refusal
				docs, err := ParseDocs([]byte(tt.src))
				if err != nil {
					t.Fatal(err)
				}
				res := LookupPath(docs[0], "r")
				if res == nil {
					res = LookupPath(docs[0], "007.r")
				}
				out, err := SetResources([]byte(tt.src), res, domain.Resources{CPURequestMilli: 1000}, domain.Resources{CPURequestMilli: 500})
				if err != nil {
					t.Fatal(err)
				}
				if string(out) != tt.want {
					t.Fatalf("got %q, want %q", out, tt.want)
				}
			}
		})
	}
	if m := stringKeys(map[any]any{0: nil, 0.0: 0}).(map[string]any); len(m) != 2 {
		t.Errorf("int 0 and float 0 keys collapsed: %v", m)
	}
}

func TestWorkloadContainerResources(t *testing.T) {
	src := `apiVersion: v1
kind: Service
metadata: {name: web}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: shop
spec:
  template:
    spec:
      containers:
      - name: sidecar
      - name: app
        resources:
          requests: {cpu: 1}
`
	docs, err := ParseDocs([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, kind, wname, ns, container string
		wantErr                          string
		unsupported                      bool
	}{
		{name: "found", kind: "Deployment", wname: "web", ns: "shop", container: "app"},
		{name: "any namespace when caller has none", kind: "Deployment", wname: "web", container: "app"},
		{name: "wrong namespace", kind: "Deployment", wname: "web", ns: "other", container: "app", wantErr: "not found"},
		{name: "wrong kind", kind: "StatefulSet", wname: "web", ns: "shop", container: "app", wantErr: "not found"},
		{name: "container without resources", kind: "Deployment", wname: "web", ns: "shop", container: "sidecar", wantErr: "no resources block", unsupported: true},
		{name: "missing container", kind: "Deployment", wname: "web", ns: "shop", container: "nope", wantErr: "no resources block", unsupported: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := WorkloadContainerResources(docs, tt.kind, tt.wname, tt.ns, tt.container)
			if tt.wantErr == "" {
				if err != nil || res == nil {
					t.Fatalf("res=%v err=%v", res, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if tt.unsupported != errors.Is(err, ErrUnsupported) {
				t.Errorf("errors.Is(err, ErrUnsupported) = %v, want %v", !tt.unsupported, tt.unsupported)
			}
		})
	}
}

func TestParseDocsError(t *testing.T) {
	if _, err := ParseDocs([]byte("a: [1,\n")); err == nil {
		t.Fatal("want parse error")
	}
}

func TestFormat(t *testing.T) {
	tests := []struct {
		got, want string
	}{
		{FormatCPU(1000), "1"}, {FormatCPU(1500), "1500m"}, {FormatCPU(5), "5m"},
		{FormatMem(2 << 30), "2Gi"}, {FormatMem(384 * mi), "384Mi"}, {FormatMem(1000), "1000"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("got %q, want %q", tt.got, tt.want)
		}
	}
}

func TestBlockEnd(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		line     int // 1-based first line of the block
		indent   int
		seq      bool
		wantLine int // 1-based last line of the block
	}{
		{"mapping ends at dedent", "a:\n  b: 1\n  c: 2\nd: 3\n", 2, 2, false, 3},
		{"mapping skips trailing blank and lower comment", "a:\n  b: 1\n\n# x\nd: 3\n", 2, 2, false, 2},
		{"block scalar inside", "a:\n  b: |\n    x\n\n    y\nd: 3\n", 2, 2, false, 5},
		{"seq at parent indent", "p:\n- a\n- b: |\n    x\nq: 1\n", 2, 0, true, 4},
		{"seq stops at document marker", "p:\n- a\n---\nq: 1\n", 2, 0, true, 2},
		{"to EOF", "p:\n- a\n- b", 2, 0, true, 3},
		{"a lower comment does not end the block", "r:\n k:\n#\n  v\nn: 1\n", 2, 1, false, 4},
		{"comment-like line inside a block scalar is content", "a:\n  b: |\n    x\n    # y\nd: 3\n", 2, 2, false, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := []byte(tt.src)
			lines := lineOffsets(src)
			if got := blockEndLine(src, lines, tt.line, tt.indent, tt.seq); got != tt.wantLine {
				t.Errorf("blockEndLine = %d, want %d", got, tt.wantLine)
			}
		})
	}
}

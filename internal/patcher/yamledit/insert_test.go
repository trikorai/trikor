package yamledit

import (
	"errors"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/testutil"
)

var insertProp = domain.Resources{CPURequestMilli: 250, MemRequestBytes: 256 << 20, MemLimitBytes: 512 << 20}

// Every supported shape is pinned by a golden file: only the inserted lines may differ.
func TestInsertResourcesGolden(t *testing.T) {
	tests := []struct {
		name, path string
		doc        int
	}{
		{"append-parent", "api.resources", 0},                            // parent exists: append as its last key
		{"create-chain", "server.api.resources", 0},                      // create server.api.resources at the root
		{"empty-file", "api.resources", 0},                               // comments only: append at the end
		{"flow-empty-parent", "api.resources", 0},                        // `api: {}` becomes a block
		{"flow-empty-resources", "api.resources", 0},                     // `resources: {}` becomes a block
		{"crlf", "api.resources", 0},                                     // keeps \r\n
		{"indent-4", "api.resources", 0},                                 // keeps the file's 4-space indent
		{"second-doc", "spec.source.helm.valuesObject.api.resources", 1}, // one document of several
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := testutil.ReadGolden(t, "insert/"+tt.name+".in.yaml")
			out, err := InsertResources(in, tt.doc, tt.path, insertProp)
			if err != nil {
				t.Fatal(err)
			}
			testutil.Golden(t, "insert/"+tt.name+".out.yaml", out)
		})
	}
}

// Shapes that are refused, never guessed at.
func TestInsertResourcesRefusals(t *testing.T) {
	tests := []struct {
		name, src, path, want string
		doc                   int
	}{
		{"non-empty flow mapping", "api: {image: x}\n", "api.resources", "flow mapping", 0},
		{"scalar on the path", "api: shop/api:1.2\n", "api.resources", "not a mapping", 0},
		{"explicit null", "api: null\n", "api.resources", "not a mapping", 0},
		{"empty value", "api:\nother: 1\n", "api.resources", "not a mapping", 0},
		{"anchor on the path", "api: &base\n  image: x\nweb: *base\n", "api.resources", "anchor", 0},
		{"alias on the path", "base: &b\n  image: x\napi: *b\n", "api.resources", "anchor", 0},
		{"merge key on the path", "base: &b\n  image: x\napi:\n  <<: *b\n  port: 1\n", "api.resources", "merge key", 0},
		{"already set", "api:\n  resources:\n    requests:\n      cpu: 1\n", "api.resources", "already set", 0},
		{"sequence on the path", "api:\n  - a\n", "api.resources", "not a mapping", 0},
		{"no such document", "a: 1\n", "api.resources", "document", 3},
		{"nothing to write", "api:\n  image: x\n", "api.resources", "nothing to write", 0},
		{"bare CR line breaks", "api:\r  image: x\r", "api.resources", "carriage-return", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prop := insertProp
			if tt.name == "nothing to write" {
				prop = domain.Resources{}
			}
			_, err := InsertResources([]byte(tt.src), tt.doc, tt.path, prop)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
			if tt.name != "no such document" && tt.name != "nothing to write" && tt.name != "already set" && !errors.Is(err, ErrUnsupported) {
				t.Errorf("refusals must wrap ErrUnsupported: %v", err)
			}
		})
	}
}

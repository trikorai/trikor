package manifest

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/testutil"
)

const (
	mi = int64(1) << 20
	gi = int64(1) << 30
)

func rec(kind domain.WorkloadKind, ns, name string, cs ...domain.ContainerRec) domain.Recommendation {
	return domain.Recommendation{Workload: domain.WorkloadRef{Namespace: ns, Kind: kind, Name: name}, Containers: cs}
}

func TestEditGolden(t *testing.T) {
	tests := []struct {
		name string
		rec  domain.Recommendation
	}{
		{"deployment", rec(domain.Deployment, "shop", "checkout", domain.ContainerRec{
			Container: "api",
			Current:   domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2000, MemRequestBytes: 2 * gi, MemLimitBytes: 2 * gi},
			Proposed:  domain.Resources{CPURequestMilli: 500, CPULimitMilli: 1000, MemRequestBytes: 1232 * mi, MemLimitBytes: 1232 * mi},
		})},
		{"quoted", rec(domain.StatefulSet, "db", "redis", domain.ContainerRec{
			Container: "redis",
			Current:   domain.Resources{CPURequestMilli: 1000, MemRequestBytes: gi, MemLimitBytes: gi},
			Proposed:  domain.Resources{CPURequestMilli: 250, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
		})},
		{"remove-cpu-limit", rec(domain.Deployment, "", "web", domain.ContainerRec{
			Container: "web",
			Current:   domain.Resources{CPURequestMilli: 400, CPULimitMilli: 500, MemRequestBytes: 256 * mi},
			Proposed:  domain.Resources{CPURequestMilli: 200, MemRequestBytes: 256 * mi},
		})},
		{"insert-cpu-limit", rec(domain.Deployment, "", "web", domain.ContainerRec{
			Container: "web",
			Current:   domain.Resources{CPURequestMilli: 400, MemRequestBytes: 256 * mi},
			Proposed:  domain.Resources{CPURequestMilli: 200, CPULimitMilli: 200, MemRequestBytes: 256 * mi},
		})},
		// policy.missingRequests: propose — a container with no resources key, and with `{}`.
		{"insert-container", rec(domain.Deployment, "jobs", "worker", domain.ContainerRec{
			Container: "worker",
			Proposed:  domain.Resources{CPURequestMilli: 230, MemRequestBytes: 384 * mi},
		})},
		{"insert-container-empty-flow", rec(domain.Deployment, "jobs", "worker", domain.ContainerRec{
			Container: "worker",
			Proposed:  domain.Resources{CPURequestMilli: 230, MemRequestBytes: 384 * mi},
		})},
		{"multi-container", rec(domain.Deployment, "", "frontend",
			domain.ContainerRec{Container: "app", Current: domain.Resources{CPURequestMilli: 100}, Proposed: domain.Resources{CPURequestMilli: 100}},
			domain.ContainerRec{
				Container: "proxy",
				Current:   domain.Resources{CPURequestMilli: 300, MemRequestBytes: 512 * mi, MemLimitBytes: 512 * mi},
				Proposed:  domain.Resources{CPURequestMilli: 150, MemRequestBytes: 256 * mi, MemLimitBytes: 256 * mi},
			})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := testutil.ReadGolden(t, "manifest/"+tt.name+".in.yaml")
			out, err := Edit(in, tt.rec)
			if err != nil {
				t.Fatal(err)
			}
			testutil.Golden(t, "manifest/"+tt.name+".out.yaml", out)
		})
	}
}

func TestEditErrors(t *testing.T) {
	flow := []byte("kind: Deployment\nmetadata: {name: a}\nspec: {template: {spec: {containers: [{name: c, resources: {requests: {cpu: 1}}}]}}}\n")
	tests := []struct {
		name    string
		src     []byte
		rec     domain.Recommendation
		wantErr error
	}{
		{"workload missing", []byte("kind: Service\nmetadata:\n  name: a\n"), rec(domain.Deployment, "", "a", change("c")), nil},
		{"container missing", testutil.ReadGolden(t, "manifest/insert-cpu-limit.in.yaml"), rec(domain.Deployment, "", "web", change("nope")), nil},
		{"flow style insert unsupported", flow, rec(domain.Deployment, "", "a", domain.ContainerRec{
			Container: "c", Current: domain.Resources{CPURequestMilli: 1000}, Proposed: domain.Resources{CPURequestMilli: 500, MemRequestBytes: mi},
		}), yamledit.ErrUnsupported},
		{"namespace mismatch", testutil.ReadGolden(t, "manifest/deployment.in.yaml"), rec(domain.Deployment, "other", "checkout", change("api")), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Edit(tt.src, tt.rec)
			if err == nil || (tt.wantErr != nil && !errors.Is(err, tt.wantErr)) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestApplyWritesFile(t *testing.T) {
	dir := t.TempDir()
	in := testutil.ReadGolden(t, "manifest/deployment.in.yaml")
	if err := os.MkdirAll(filepath.Join(dir, "apps"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "apps", "checkout.yaml"), in, 0o600); err != nil {
		t.Fatal(err)
	}
	r := rec(domain.Deployment, "shop", "checkout", change("api"))
	files, err := Patcher{}.Apply(dir, domain.SourceLocation{FilePath: "apps/checkout.yaml", Format: domain.Manifest}, r)
	if err != nil || len(files) != 1 || files[0] != "apps/checkout.yaml" {
		t.Fatalf("Apply = %v, %v", files, err)
	}
	st, _ := os.Stat(filepath.Join(dir, "apps", "checkout.yaml"))
	if st.Mode().Perm() != 0o600 {
		t.Errorf("file mode changed to %v", st.Mode().Perm())
	}
	if !(Patcher{}).Supports(domain.Manifest) || (Patcher{}).Supports(domain.Kustomize) {
		t.Error("Supports")
	}
}

func change(container string) domain.ContainerRec {
	return domain.ContainerRec{
		Container: container,
		Current:   domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2000, MemRequestBytes: 2 * gi, MemLimitBytes: 2 * gi},
		Proposed:  domain.Resources{CPURequestMilli: 500, CPULimitMilli: 1000, MemRequestBytes: gi, MemLimitBytes: gi},
	}
}

// A manifest that is a symlink to a file outside the repository is refused, and that file is
// left untouched, even though this is the dry-run path (the edit happens in the clone).
func TestApplyRefusesSymlinkOutsideRepo(t *testing.T) {
	base := t.TempDir()
	dir, outside := filepath.Join(base, "repo"), filepath.Join(base, "outside.yaml")
	in := testutil.ReadGolden(t, "manifest/deployment.in.yaml")
	if err := os.WriteFile(outside, in, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "apps"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "apps", "checkout.yaml")); err != nil {
		t.Fatal(err)
	}
	_, err := Patcher{}.Apply(dir, domain.SourceLocation{FilePath: "apps/checkout.yaml", Format: domain.Manifest}, rec(domain.Deployment, "shop", "checkout", change("api")))
	if err == nil || !strings.Contains(err.Error(), "outside the repository") {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if b, _ := os.ReadFile(outside); string(b) != string(in) {
		t.Fatal("the file outside the repository was modified")
	}
}

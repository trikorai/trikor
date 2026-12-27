package kustomize

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/patcher/yamledit"
	"github.com/trikorai/trikor/internal/testutil"
)

var checkoutRec = domain.Recommendation{
	Workload: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "checkout"},
	Containers: []domain.ContainerRec{
		{
			Container: "api",
			Current:   domain.Resources{CPURequestMilli: 1000, CPULimitMilli: 2000, MemRequestBytes: 2 << 30, MemLimitBytes: 2 << 30},
			Proposed:  domain.Resources{CPURequestMilli: 500, MemRequestBytes: 1232 << 20, MemLimitBytes: 1232 << 20},
		},
		{Container: "sidecar", Current: domain.Resources{CPURequestMilli: 50}, Proposed: domain.Resources{CPURequestMilli: 50}},
	},
}

func TestNewPatchGolden(t *testing.T) {
	testutil.Golden(t, "kustomize/new-patch.out.yaml", NewPatch(checkoutRec))
}

// policy.missingRequests: propose — the new patch carries only the proposed requests (no limits).
func TestNewPatchMissingRequestsGolden(t *testing.T) {
	rec := domain.Recommendation{
		Workload: domain.WorkloadRef{Namespace: "jobs", Kind: domain.Deployment, Name: "worker"},
		Containers: []domain.ContainerRec{{
			Container: "worker",
			Proposed:  domain.Resources{CPURequestMilli: 230, MemRequestBytes: 384 << 20},
		}},
	}
	testutil.Golden(t, "kustomize/new-patch-missing-requests.out.yaml", NewPatch(rec))
}

func TestAddPatchGolden(t *testing.T) {
	for _, name := range []string{"noPatches", "withPatches"} {
		t.Run(name, func(t *testing.T) {
			in := testutil.ReadGolden(t, "kustomize/kustomization-"+name+".in.yaml")
			out, err := AddPatch(in, "trikor-deployment-checkout.yaml", "Deployment", "checkout")
			if err != nil {
				t.Fatal(err)
			}
			testutil.Golden(t, "kustomize/kustomization-"+name+".out.yaml", out)
		})
	}
}

func TestAddPatchUnsupported(t *testing.T) {
	if _, err := AddPatch([]byte("patches: []\n"), "x.yaml", "Deployment", "web"); err == nil {
		t.Error("want error for flow-style patches")
	}
}

func overlay(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestApplyCreatesPatch(t *testing.T) {
	root := overlay(t, map[string]string{
		"overlays/prod/kustomization.yaml": string(testutil.ReadGolden(t, "kustomize/kustomization-noPatches.in.yaml")),
	})
	loc := domain.SourceLocation{FilePath: "overlays/prod", Format: domain.Kustomize}
	files, err := Patcher{}.Apply(root, loc, checkoutRec)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"overlays/prod/trikor-deployment-checkout.yaml", "overlays/prod/kustomization.yaml"}
	if !reflect.DeepEqual(files, want) {
		t.Errorf("files = %v", files)
	}
	k, _ := os.ReadFile(filepath.Join(root, "overlays/prod/kustomization.yaml"))
	testutil.Golden(t, "kustomize/kustomization-noPatches.out.yaml", k)
}

func TestApplyEditsExistingPatch(t *testing.T) {
	existing := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout
spec:
  template:
    spec:
      containers:
      - name: api
        resources:
          requests:
            cpu: "1"     # prod sizing
            memory: 2Gi
          limits:
            cpu: "2"
            memory: 2Gi
`
	root := overlay(t, map[string]string{
		"prod/kustomization.yaml": "resources:\n- ../base\npatchesStrategicMerge:\n- resources.yaml\n",
		"prod/resources.yaml":     existing,
	})
	rec := checkoutRec
	rec.Containers = rec.Containers[:1]
	files, err := Patcher{}.Apply(root, domain.SourceLocation{FilePath: "prod", Format: domain.Kustomize}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(files, []string{"prod/resources.yaml"}) {
		t.Errorf("files = %v", files)
	}
	got, _ := os.ReadFile(filepath.Join(root, "prod/resources.yaml"))
	testutil.Golden(t, "kustomize/existing-patch.out.yaml", got)
}

func TestApplyNoKustomization(t *testing.T) {
	root := t.TempDir()
	if _, err := (Patcher{}).Apply(root, domain.SourceLocation{FilePath: ".", Format: domain.Kustomize}, checkoutRec); err == nil {
		t.Error("want error")
	}
	if IsOverlayIn(root, ".") {
		t.Error("IsOverlayIn on empty dir")
	}
}

// An inline `patch: |-` block scalar as the last entry: the new entry must go after the
// whole block, not after its `|-` line (which would cut the JSON patch in two).
func TestAddPatchAfterInlinePatch(t *testing.T) {
	in := testutil.ReadGolden(t, "kustomize/kustomization-inlinePatch.in.yaml")
	out, err := AddPatch(in, "trikor-deployment-checkout.yaml", "Deployment", "checkout")
	if err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "kustomize/kustomization-inlinePatch.out.yaml", out)
}

// entry is the patches item AddPatch writes for x.yaml → Deployment/web.
func entry(indent, eol string) string {
	return indent + "- path: x.yaml" + eol + indent + "  target:" + eol + indent + "    kind: Deployment" + eol + indent + "    name: web" + eol
}

func TestAddPatchEdgeCases(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"comment only", "# empty overlay\n", "# empty overlay\npatches:\n" + entry("", "\n")},
		{"empty file", "", "patches:\n" + entry("", "\n")},
		{"no trailing newline", "resources:\n- a", "resources:\n- a\npatches:\n" + entry("", "\n")},
		{"indented list, last line without newline", "patches:\n  - path: a.yaml", "patches:\n  - path: a.yaml\n" + entry("  ", "\n")},
		{"CRLF", "patches:\r\n- path: a.yaml\r\n", "patches:\r\n- path: a.yaml\r\n" + entry("", "\r\n")},
		{"second document stays untouched", "resources:\n- a\n---\nkind: Other\n", "resources:\n- a\npatches:\n" + entry("", "\n") + "---\nkind: Other\n"},
		{"trailing document marker", "resources:\n- a\n---\n", "resources:\n- a\npatches:\n" + entry("", "\n") + "---\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := AddPatch([]byte(tt.in), "x.yaml", "Deployment", "web")
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("got %q\nwant %q", got, tt.want)
			}
		})
	}
}

// A patch file outside the overlay dir (e.g. ../shared) is used by other overlays too,
// so trikor must add its own patch instead of editing the shared one.
func TestApplyNeverEditsSharedPatch(t *testing.T) {
	shared := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout
spec:
  template:
    spec:
      containers:
      - name: api
        resources:
          requests: {cpu: "1", memory: 2Gi}
          limits: {cpu: "2", memory: 2Gi}
`
	root := overlay(t, map[string]string{
		"prod/kustomization.yaml": "resources:\n- ../base\npatches:\n- path: ../shared/resources.yaml\n",
		"shared/resources.yaml":   shared,
	})
	files, err := Patcher{}.Apply(root, domain.SourceLocation{FilePath: "prod", Format: domain.Kustomize}, checkoutRec)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"prod/trikor-deployment-checkout.yaml", "prod/kustomization.yaml"}; !reflect.DeepEqual(files, want) {
		t.Errorf("files = %v, want %v", files, want)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "shared/resources.yaml")); string(got) != shared {
		t.Errorf("shared patch was edited:\n%s", got)
	}
}

// A failing kustomization edit must not leave a stray patch file behind.
func TestApplyNoOrphanPatchOnError(t *testing.T) {
	root := overlay(t, map[string]string{"prod/kustomization.yaml": "patches: []\n"})
	if _, err := (Patcher{}).Apply(root, domain.SourceLocation{FilePath: "prod", Format: domain.Kustomize}, checkoutRec); err == nil {
		t.Fatal("want error for flow-style patches")
	}
	if _, err := os.Stat(filepath.Join(root, "prod", PatchFileName(checkoutRec.Workload))); err == nil {
		t.Error("orphan patch file written")
	}
}

func TestApplyKeepsFileMode(t *testing.T) {
	root := overlay(t, map[string]string{
		"prod/kustomization.yaml": "patches:\n- path: res.yaml\n",
		"prod/res.yaml":           "kind: Deployment\nmetadata:\n  name: checkout\nspec:\n  template:\n    spec:\n      containers:\n      - name: api\n        resources:\n          requests:\n            cpu: 1\n            memory: 2Gi\n          limits:\n            cpu: 2\n            memory: 2Gi\n",
	})
	p := filepath.Join(root, "prod/res.yaml")
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (Patcher{}).Apply(root, domain.SourceLocation{FilePath: "prod", Format: domain.Kustomize}, checkoutRec); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", st.Mode().Perm())
	}
}

func TestAddPatchOddLineBreaks(t *testing.T) {
	for _, src := range []string{"patches:\r- path: a.yaml\r", "patches:\n- path: a.yaml\u0085- path: b.yaml\n"} {
		if _, err := AddPatch([]byte(src), "x.yaml", "Deployment", "web"); !errors.Is(err, yamledit.ErrUnsupported) {
			t.Errorf("AddPatch(%q) err = %v, want ErrUnsupported", src, err)
		}
	}
}

// End to end with the real `kubectl kustomize` (local build, no cluster): the generated patch
// must apply whatever way the namespace and name reach the overlay.
func TestApplyBuildsWithRealKustomize(t *testing.T) {
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl not installed")
	}
	dep := func(ns string) string {
		meta := "  name: web\n"
		if ns != "" {
			meta += "  namespace: " + ns + "\n"
		}
		return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n" + meta +
			"spec:\n  template:\n    spec:\n      containers:\n      - name: app\n        image: x\n        resources:\n          requests:\n            cpu: \"1\"\n"
	}
	tests := []struct {
		name, baseNS, overlay, renderedName string
	}{
		{"namespace declared in the base", "shop", "", "web"},
		{"no namespace anywhere", "", "", "web"},
		{"namespace set by the overlay", "", "namespace: shop\n", "web"},
		{"name prefix and suffix from the overlay", "shop", "namePrefix: prod-\nnameSuffix: -v2\n", "prod-web-v2"},
		{"kustomization ends with a document marker", "shop", "---\n", "web"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := overlay(t, map[string]string{
				"base/d.yaml":             dep(tt.baseNS),
				"base/kustomization.yaml": "resources:\n- d.yaml\n",
				"prod/kustomization.yaml": "resources:\n- ../base\n" + tt.overlay,
			})
			rec := domain.Recommendation{
				Workload: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: tt.renderedName},
				Containers: []domain.ContainerRec{{Container: "app",
					Current:  domain.Resources{CPURequestMilli: 1000},
					Proposed: domain.Resources{CPURequestMilli: 500}}},
			}
			loc := domain.SourceLocation{FilePath: "prod", Format: domain.Kustomize}
			for run := 1; run <= 2; run++ { // the second run finds and edits trikor's own patch
				if run == 2 {
					rec.Containers[0].Current, rec.Containers[0].Proposed = rec.Containers[0].Proposed, domain.Resources{CPURequestMilli: 250}
				}
				if _, err := (Patcher{}).Apply(root, loc, rec); err != nil {
					t.Fatalf("run %d: %v", run, err)
				}
				out, err := exec.Command("kubectl", "kustomize", filepath.Join(root, "prod")).CombinedOutput()
				if err != nil {
					t.Fatalf("run %d: build: %v\n%s", run, err, out)
				}
				want := map[int]string{1: "cpu: 500m", 2: "cpu: 250m"}[run]
				if !strings.Contains(string(out), want) {
					t.Fatalf("run %d: rendered output lacks %q:\n%s", run, want, out)
				}
			}
		})
	}
}

// A kustomization or an existing patch that links out of the repository is never written.
func TestApplyRefusesSymlinkOutsideRepo(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside.yaml")
	body := "resources:\n- ../base\npatchesStrategicMerge:\n- resources.yaml\n"
	if err := os.WriteFile(outside, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	root := overlay(t, map[string]string{"prod/.keep": ""})
	if err := os.Symlink(outside, filepath.Join(root, "prod", "kustomization.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := (Patcher{}).Apply(root, domain.SourceLocation{FilePath: "prod", Format: domain.Kustomize}, checkoutRec); err == nil || !strings.Contains(err.Error(), "outside the repository") {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if b, _ := os.ReadFile(outside); string(b) != body {
		t.Fatal("the file outside the repository was modified")
	}
}

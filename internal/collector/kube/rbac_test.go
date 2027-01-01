package kube

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Both shipped RBAC definitions grant the read-only PodDisruptionBudget list the node estimate
// uses (DisruptionBudgets); without it every PDB-protected node would be counted as freeable.
func TestShippedRBACGrantsDisruptionBudgets(t *testing.T) {
	want := "  - apiGroups: [policy]\n    resources: [poddisruptionbudgets]\n    verbs: [get, list, watch]\n"
	for _, f := range []string{"../../../charts/trikor/templates/rbac.yaml", "../../../deploy/rbac/readonly-clusterrole.yaml"} {
		b, err := os.ReadFile(filepath.FromSlash(f))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), want) {
			t.Errorf("%s does not grant read-only poddisruptionbudgets (policy)", f)
		}
	}
}

// Both shipped RBAC definitions grant read-only PersistentVolumes and PersistentVolumeClaims
// (VolumePlacement): without them every pod with a volume keeps its node.
func TestShippedRBACGrantsVolumes(t *testing.T) {
	want := "  - apiGroups: [\"\"]\n    resources: [persistentvolumes, persistentvolumeclaims]\n    verbs: [get, list, watch]\n"
	for _, f := range []string{"../../../charts/trikor/templates/rbac.yaml", "../../../deploy/rbac/readonly-clusterrole.yaml"} {
		b, err := os.ReadFile(filepath.FromSlash(f))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), want) {
			t.Errorf("%s does not grant read-only persistentvolumes and persistentvolumeclaims", f)
		}
	}
}

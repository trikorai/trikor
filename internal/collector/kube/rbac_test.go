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

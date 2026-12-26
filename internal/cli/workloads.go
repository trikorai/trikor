package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/report"
)

// addWorkloadFlag registers --workload on recommend, report and pr, so the preview and the PR
// cover exactly the same workloads.
func addWorkloadFlag(cmd *cobra.Command, dst *[]string) {
	cmd.Flags().StringSliceVar(dst, "workload", nil,
		"only this workload: name, Kind/name or namespace/Kind/name (repeatable); a value that matches no workload, or several, is an error")
}

// selectWorkloads resolves --workload values against every scanned workload. nil = no filter.
// Strict: a value that matches nothing (a typo) or several workloads (ambiguous) is an error,
// so a rollout never silently covers more, or less, than the user named.
func selectWorkloads(ws []domain.Workload, specs []string) (map[domain.WorkloadRef]bool, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	sel := map[domain.WorkloadRef]bool{}
	for _, spec := range specs {
		parts := strings.Split(spec, "/")
		if len(parts) > 3 || strings.TrimSpace(spec) == "" || strings.Contains(spec, "//") {
			return nil, fmt.Errorf("--workload %q: use name, Kind/name or namespace/Kind/name", spec)
		}
		name := parts[len(parts)-1]
		var matches []domain.WorkloadRef
		for _, w := range ws {
			r := w.Ref
			if r.Name != name ||
				(len(parts) >= 2 && !strings.EqualFold(string(r.Kind), parts[len(parts)-2])) ||
				(len(parts) == 3 && r.Namespace != parts[0]) {
				continue
			}
			matches = append(matches, r)
		}
		switch len(matches) {
		case 0:
			return nil, fmt.Errorf("--workload %q matches no workload in the scanned namespaces (check -n, -l and namespaces.exclude)", spec)
		case 1:
			sel[matches[0]] = true
		default:
			names := make([]string, 0, len(matches))
			for _, m := range matches {
				names = append(names, m.Namespace+"/"+string(m.Kind)+"/"+m.Name)
			}
			return nil, fmt.Errorf("--workload %q matches %d workloads (%s): qualify it as namespace/Kind/name", spec, len(matches), strings.Join(names, ", "))
		}
	}
	return sel, nil
}

// keepSelected drops recommendations outside the selection (nil selection keeps all).
func keepSelected(recs []domain.Recommendation, sel map[domain.WorkloadRef]bool) []domain.Recommendation {
	if sel == nil {
		return recs
	}
	out := recs[:0:0]
	for _, r := range recs {
		if sel[r.Workload] {
			out = append(out, r)
		}
	}
	return out
}

// selectedIdle keeps the report's idle-cost rows of the selected workloads (nil keeps all).
func selectedIdle(rows []report.IdleRow, sel map[domain.WorkloadRef]bool) []report.IdleRow {
	if sel == nil {
		return rows
	}
	out := rows[:0:0]
	for _, r := range rows {
		if sel[r.Workload] {
			out = append(out, r)
		}
	}
	return out
}

// addMissingRequestsFlag registers --missing-requests on recommend, report and pr.
func addMissingRequestsFlag(cmd *cobra.Command, dst *string) {
	cmd.Flags().StringVar(dst, "missing-requests", "",
		"containers without requests: leave (default) or propose (changes a BestEffort pod to Burstable); default: policy.missingRequests")
}

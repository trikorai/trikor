package cli

import (
	"fmt"
	"slices"

	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/domain"
)

// allocationFor picks the configured cost-allocation keys for one workload: its own label, else
// (with fallback) its namespace's label. Only configured keys are copied; empty values count as
// unset. nil when no keys are configured, so outputs without allocation stay unchanged.
func allocationFor(keys []string, fallback bool, workload, namespace map[string]string) map[string]string {
	if len(keys) == 0 {
		return nil
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if v := workload[k]; v != "" {
			out[k] = v
		} else if v := namespace[k]; fallback && v != "" {
			out[k] = v
		}
	}
	return out
}

// allocation is allocationFor with this scan's config and namespace labels.
func (d *clusterData) allocation(w domain.Workload) map[string]string {
	a := d.cfg.CostAllocation
	return allocationFor(a.Labels, a.NamespaceFallback, w.Labels, d.nsLabels[w.Ref.Namespace])
}

// groupByKey resolves a --group-by value: "" means the first configured key (or none when
// nothing is configured); anything else must be one of costAllocation.labels, so only bounded,
// deliberately chosen labels are ever used for grouping.
func groupByKey(c config.CostAllocation, flag string) (string, error) {
	if flag == "" {
		if len(c.Labels) == 0 {
			return "", nil
		}
		return c.Labels[0], nil
	}
	if !slices.Contains(c.Labels, flag) {
		return "", fmt.Errorf("--group-by %q is not in costAllocation.labels %v (add it to .trikor.yaml)", flag, c.Labels)
	}
	return flag, nil
}

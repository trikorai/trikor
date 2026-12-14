package explain

import (
	"fmt"
	"sort"
	"strings"

	"github.com/gitsize/gitsize/internal/domain"
)

// Redaction maps a placeholder (ns-1, wl-1) to the original name.
type Redaction map[string]string

// Redact replaces cluster (kube context), namespace and workload names with stable placeholders.
// The cluster goes first: on EKS it is an ARN carrying the AWS account id.
// Longer names are replaced first so "checkout-api" is not partially eaten by "checkout".
func Redact(text string, recs []domain.Recommendation) (string, Redaction) {
	clusterSet := map[string]struct{}{}
	nsSet := map[string]struct{}{}
	wlSet := map[string]struct{}{}
	for _, r := range recs {
		if r.Workload.Cluster != "" {
			clusterSet[r.Workload.Cluster] = struct{}{}
		}
		if r.Workload.Namespace != "" {
			nsSet[r.Workload.Namespace] = struct{}{}
		}
		if r.Workload.Name != "" {
			wlSet[r.Workload.Name] = struct{}{}
		}
	}
	table := Redaction{}
	out := text
	out = replaceSet(out, clusterSet, "cluster", table)
	out = replaceSet(out, nsSet, "ns", table)
	out = replaceSet(out, wlSet, "wl", table)
	return out, table
}

func replaceSet(text string, names map[string]struct{}, prefix string, table Redaction) string {
	ordered := make([]string, 0, len(names))
	for n := range names {
		ordered = append(ordered, n)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) > len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})
	for i, name := range ordered {
		ph := fmt.Sprintf("%s-%d", prefix, i+1)
		table[ph] = name
		text = strings.ReplaceAll(text, name, ph)
	}
	return text
}

// Restore puts original names back using the table from Redact.
// Longer placeholders are applied first so ns-10 is not partially restored by ns-1.
func Restore(text string, table Redaction) string {
	keys := make([]string, 0, len(table))
	for k := range table {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		text = strings.ReplaceAll(text, k, table[k])
	}
	return text
}

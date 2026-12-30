package prom

import (
	"context"
	"math"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
)

// vecQuerier answers each PromQL string with labelled series.
type vecQuerier map[string][]Sample

func (v vecQuerier) Query(_ context.Context, q string, _ time.Time) ([]Sample, error) {
	return v[q], nil
}

func pc(pod, container string, v float64) Sample {
	return Sample{Labels: map[string]string{"pod": pod, "container": container}, Value: v}
}

// NamespaceUsage applies Queries' rules in Go: the pod-name pattern (full match), the owner
// exclusion, the container, and max (usage) or sum (restarts) across the workload's pods.
func TestNamespaceUsage(t *testing.T) {
	win := 30 * time.Minute
	api := domain.Workload{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "api"}, Containers: []domain.Container{{Name: "app"}}}
	byName := map[string]string{}
	for _, q := range BatchQueries("shop", win) {
		byName[q.Name] = q.PromQL
	}
	own := func(pod, kind, name string) Sample {
		return Sample{Labels: map[string]string{"pod": pod, "owner_kind": kind, "owner_name": name}, Value: 1}
	}
	v := vecQuerier{
		byName["cpu_p95"]: {
			pc("api-abc12-x1", "app", 0.2), pc("api-abc12-y2", "app", 0.3),
			pc("api-db-zz9", "app", 5),     // a Job api-db's pod: matches the pattern, another owner
			pc("api-zz-k1", "app", 0.25),   // no owner record: kept, as Queries does
			pc("api-abc12-x1", "proxy", 9), // another container
			pc("api-v2-abc-x", "app", 7),   // api-v2's pod: does not match the pattern
		},
		byName["throttle"]: {pc("api-abc12-x1", "app", math.NaN()), pc("api-abc12-y2", "app", 0.1)},
		byName["restarts"]: {pc("api-abc12-x1", "app", 1), pc("api-abc12-y2", "app", 2), pc("api-db-zz9", "app", 10)},
		byName["owners"]: {
			own("api-abc12-x1", "ReplicaSet", "api-abc12"), own("api-abc12-y2", "ReplicaSet", "api-abc12"),
			own("api-db-zz9", "Job", "api-db"),
		},
	}
	cov, err := coverageQuery(api.Ref, "app", win)
	if err != nil {
		t.Fatal(err)
	}
	v[cov] = []Sample{{Value: 6}}
	got, err := NewSource(v, nil).WithQueryConcurrency(4).NamespaceUsage(context.Background(), "shop", []domain.Workload{api}, win)
	if err != nil {
		t.Fatal(err)
	}
	u := got[Key{api.Ref, "app"}]
	if u.CPUP95Milli != 300 || u.Restarts != 3 || u.CPUThrottlePct != 0.1 || u.DataCoverage != 1 || u.GPU != nil {
		t.Errorf("usage = %+v; want p95 300m (busiest own pod), 3 restarts (sum), throttle 0.1 (NaN skipped), coverage 1", u)
	}
}

func TestCombine(t *testing.T) {
	all := func(Sample) bool { return true }
	nan := math.NaN()
	for _, tt := range []struct {
		vals []float64
		sum  bool
		want float64
	}{
		{nil, false, 0},
		{[]float64{nan}, false, 0},       // all NaN: NaN, read as 0
		{[]float64{nan, 2, 1}, false, 2}, // NaN replaced
		{[]float64{2, nan}, false, 2},    // NaN never replaces a number
		{[]float64{1, 2}, true, 3},
		{[]float64{1, nan}, true, 0},          // a NaN sum reads as 0
		{[]float64{math.Inf(1), 1}, false, 0}, // +Inf reads as 0
	} {
		var s []Sample
		for _, x := range tt.vals {
			s = append(s, Sample{Value: x})
		}
		if got := combine(s, all, tt.sum); got != tt.want {
			t.Errorf("combine(%v, sum=%v) = %v, want %v", tt.vals, tt.sum, got, tt.want)
		}
	}
}

// ownerMatch (Go) and ownerSelector (PromQL) must agree on every owner.
func TestOwnerMatchMatchesSelector(t *testing.T) {
	kinds := []domain.WorkloadKind{domain.Deployment, domain.StatefulSet, domain.DaemonSet, domain.Job, domain.CronJob}
	owners := [][2]string{
		{"ReplicaSet", "api-6d4f8"}, {"ReplicaSet", "api-v2-6d4f8"}, {"ReplicaSet", "api"}, {"StatefulSet", "api"},
		{"DaemonSet", "api"}, {"Job", "api"}, {"Job", "api-28371234"}, {"Job", "api-db"}, {"Job", "api.x-1"}, {"<none>", "<none>"},
	}
	field := regexp.MustCompile(`(owner_kind|owner_name)(=~|=)"((?:[^"\\]|\\.)*)"`)
	for _, k := range kinds {
		w := domain.WorkloadRef{Namespace: "shop", Kind: k, Name: "api"}
		sel := ownerSelector(w)
		match := ownerMatch(w)
		for _, o := range owners {
			want := true
			for _, m := range field.FindAllStringSubmatch(sel, -1) {
				val, err := strconv.Unquote(`"` + m[3] + `"`)
				if err != nil {
					t.Fatal(err)
				}
				got := o[0]
				if m[1] == "owner_name" {
					got = o[1]
				}
				if m[2] == "=" {
					want = want && got == val
				} else {
					want = want && regexp.MustCompile(`^(?:`+val+`)$`).MatchString(got)
				}
			}
			if match(o[0], o[1]) != want {
				t.Errorf("%s: owner %v: Go %v, PromQL %v (%s)", k, o, match(o[0], o[1]), want, sel)
			}
		}
	}
}

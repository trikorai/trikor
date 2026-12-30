package prom

import (
	"context"
	"errors"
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

// NamespaceUsage applies Queries' rules in Go: the pod-name pattern (full match), the container,
// and max (usage) or sum (restarts) across the workload's pods. A workload whose pattern matches
// another owner's pod (api vs the Job api-db) is read with Usage's own queries instead.
func TestNamespaceUsage(t *testing.T) {
	win := 30 * time.Minute
	web := domain.Workload{Ref: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "web"}, Containers: []domain.Container{{Name: "app"}}}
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
			pc("web-abc12-x1", "app", 0.2), pc("web-abc12-y2", "app", 0.3),
			pc("web-zz-k1", "app", 0.25),   // no owner record: kept, as Queries does
			pc("web-abc12-x1", "proxy", 9), // another container
			pc("web-v2-abc-x", "app", 7),   // web-v2's pod: does not match the pattern
			pc("api-abc12-x1", "app", 0.1), pc("api-db-zz9", "app", 5),
		},
		byName["throttle"]: {pc("web-abc12-x1", "app", math.NaN()), pc("web-abc12-y2", "app", 0.1)},
		byName["restarts"]: {pc("web-abc12-x1", "app", 1), pc("web-abc12-y2", "app", 2)},
		byName["owners"]: {
			own("web-abc12-x1", "ReplicaSet", "web-abc12"), own("web-abc12-y2", "ReplicaSet", "web-abc12"),
			own("api-abc12-x1", "ReplicaSet", "api-abc12"), own("api-db-zz9", "Job", "api-db"),
		},
	}
	cov, err := coverageQuery(web.Ref, "app", win)
	if err != nil {
		t.Fatal(err)
	}
	v[cov] = []Sample{{Value: 6}}
	for _, q := range Queries(api.Ref, "app", win) { // api's per-container answer
		switch q.Name {
		case "cpu_p95":
			v[q.PromQL] = []Sample{{Value: 0.42}}
		case "coverage":
			v[q.PromQL] = []Sample{{Value: 6}}
		}
	}
	got, err := NewSource(v, nil).WithQueryConcurrency(4).NamespaceUsage(context.Background(), "shop", []domain.Workload{web, api}, win)
	if err != nil {
		t.Fatal(err)
	}
	u := got[Key{web.Ref, "app"}]
	if u.CPUP95Milli != 300 || u.Restarts != 3 || u.CPUThrottlePct != 0.1 || u.DataCoverage != 1 || u.GPU != nil {
		t.Errorf("web = %+v; want p95 300m (busiest pod), 3 restarts (sum), throttle 0.1 (NaN skipped), coverage 1", u)
	}
	if a := got[Key{api.Ref, "app"}]; a.CPUP95Milli != 420 || a.DataCoverage != 1 {
		t.Errorf("api = %+v; want Usage's answer (p95 420m), not the batch's", a)
	}
	// A namespace with no containers asks nothing.
	empty := domain.Workload{Ref: web.Ref}
	if got, err := NewSource(failQuerier{}, nil).NamespaceUsage(context.Background(), "shop", []domain.Workload{empty}, win); err != nil || len(got) != 0 {
		t.Errorf("no containers: %v, %v; want no queries", got, err)
	}
}

// failQuerier fails every query.
type failQuerier struct{}

func (failQuerier) Query(context.Context, string, time.Time) ([]Sample, error) {
	return nil, errors.New("no query expected")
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

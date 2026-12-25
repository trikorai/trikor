package guard

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/recommender"
	"github.com/trikorai/trikor/internal/schema"
	"github.com/trikorai/trikor/internal/testutil"
)

var rates = recommender.Rates{CPUCoreHour: 0.03, MemGiBHour: 0.004}

func defaults() Options {
	return Options{
		Rates: rates, PricingSource: "test rates", DaemonSetNodes: 1, FailOn: Error, Base: "origin/main",
		Rules: Rules{CostIncrease: Warn, MissingRequests: Error, MissingMemoryLimit: Warn, MissingCPULimit: Off},
	}
}

func ptr(v float64) *float64 { return &v }

// deploy renders a one-container Deployment.
func deploy(name string, replicas, cpu, mem, memLimit string) string {
	s := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + name + "\n  namespace: shop\nspec:\n"
	if replicas != "" {
		s += "  replicas: " + replicas + "\n"
	}
	s += "  template:\n    spec:\n      containers:\n        - name: app\n          image: app:1\n          resources:\n            requests:\n"
	if cpu != "" {
		s += "              cpu: " + cpu + "\n"
	}
	if mem != "" {
		s += "              memory: " + mem + "\n"
	}
	if memLimit != "" {
		s += "            limits:\n              memory: " + memLimit + "\n"
	}
	return s
}

func files(kv ...string) []File {
	var out []File
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, File{Path: kv[i], Src: []byte(kv[i+1])})
	}
	return out
}

func rules(doc schema.Check) []string {
	var out []string
	for _, f := range doc.Findings {
		out = append(out, f.Severity+":"+f.Rule)
	}
	return out
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestRun(t *testing.T) {
	// One core-month = 0.03 × 730 = 21.90; one GiB-month = 0.004 × 730 = 2.92.
	const core, gib = 21.9, 2.92
	tests := []struct {
		name       string
		base, head []File
		opts       func(*Options)
		wantRules  []string
		wantResult string
		wantCost   float64
		wantStatus []string
	}{
		{
			name:       "unchanged workloads are not reported",
			base:       files("a.yaml", deploy("api", "2", "500m", "1Gi", "1Gi")),
			head:       files("a.yaml", deploy("api", "2", "500m", "1Gi", "1Gi")),
			wantResult: "pass",
		},
		{
			name:       "request increase warns with the cost",
			base:       files("a.yaml", deploy("api", "2", "500m", "1Gi", "1Gi")),
			head:       files("a.yaml", deploy("api", "2", "1", "1Gi", "1Gi")),
			wantRules:  []string{"warn:cost-increase"},
			wantResult: "pass", wantCost: core, wantStatus: []string{"changed"},
		},
		{
			name:       "replica increase counts",
			base:       files("a.yaml", deploy("api", "2", "1", "1Gi", "1Gi")),
			head:       files("a.yaml", deploy("api", "4", "1", "1Gi", "1Gi")),
			wantRules:  []string{"warn:cost-increase"},
			wantResult: "pass", wantCost: 2 * (core + gib), wantStatus: []string{"changed"},
		},
		{
			name:       "decrease passes quietly",
			base:       files("a.yaml", deploy("api", "2", "1", "1Gi", "1Gi")),
			head:       files("a.yaml", deploy("api", "1", "1", "1Gi", "1Gi")),
			wantResult: "pass", wantCost: -(core + gib), wantStatus: []string{"changed"},
		},
		{
			name:       "total budget exceeded is an error",
			base:       files("a.yaml", deploy("api", "1", "1", "1Gi", "1Gi")),
			head:       files("a.yaml", deploy("api", "3", "1", "1Gi", "1Gi")),
			opts:       func(o *Options) { o.MaxMonthlyIncrease = ptr(40) },
			wantRules:  []string{"error:budget-exceeded", "warn:cost-increase"},
			wantResult: "fail", wantCost: 2 * (core + gib), wantStatus: []string{"changed"},
		},
		{
			name:       "budget is net: a decrease elsewhere offsets",
			base:       files("a.yaml", deploy("api", "1", "1", "1Gi", "1Gi"), "b.yaml", deploy("web", "2", "1", "1Gi", "1Gi")),
			head:       files("a.yaml", deploy("api", "2", "1", "1Gi", "1Gi"), "b.yaml", deploy("web", "1", "1", "1Gi", "1Gi")),
			opts:       func(o *Options) { o.MaxMonthlyIncrease = ptr(0) },
			wantRules:  []string{"warn:cost-increase"},
			wantResult: "pass", wantCost: 0, wantStatus: []string{"changed", "changed"},
		},
		{
			name:       "per-workload budget",
			base:       files("a.yaml", deploy("api", "1", "1", "1Gi", "1Gi")),
			head:       files("a.yaml", deploy("api", "2", "1", "1Gi", "1Gi")),
			opts:       func(o *Options) { o.MaxWorkloadMonthlyIncrease = ptr(10) },
			wantRules:  []string{"error:workload-budget-exceeded", "warn:cost-increase"},
			wantResult: "fail", wantCost: core + gib, wantStatus: []string{"changed"},
		},
		{
			name:       "added workload costs its full footprint; missing memory request is an error",
			head:       files("new.yaml", deploy("api", "", "1", "", "")),
			wantRules:  []string{"error:missing-requests", "warn:cost-increase", "warn:missing-memory-limit"},
			wantResult: "fail", wantCost: core, wantStatus: []string{"added"},
		},
		{
			name:       "removed workload is a decrease and has no findings",
			base:       files("a.yaml", deploy("api", "1", "1", "", "")),
			wantResult: "pass", wantCost: -core, wantStatus: []string{"removed"},
		},
		{
			name:       "a limit alone sets the request (Kubernetes defaulting)",
			base:       files("a.yaml", deploy("api", "1", "1", "1Gi", "1Gi")),
			head:       files("a.yaml", deploy("api", "1", "1", "", "2Gi")),
			wantRules:  []string{"warn:cost-increase"},
			wantResult: "pass", wantCost: gib, wantStatus: []string{"changed"},
		},
		{
			name:       "fail on warn",
			base:       files("a.yaml", deploy("api", "1", "1", "1Gi", "1Gi")),
			head:       files("a.yaml", deploy("api", "2", "1", "1Gi", "1Gi")),
			opts:       func(o *Options) { o.FailOn = Warn },
			wantRules:  []string{"warn:cost-increase"},
			wantResult: "fail", wantCost: core + gib, wantStatus: []string{"changed"},
		},
		{
			name:       "fail on none never fails",
			head:       files("new.yaml", deploy("api", "", "", "", "")),
			opts:       func(o *Options) { o.FailOn = "none" },
			wantRules:  []string{"error:missing-requests", "warn:missing-memory-limit"},
			wantResult: "pass", wantStatus: []string{"added"},
		},
		{
			name: "rules can be turned off or up",
			head: files("new.yaml", deploy("api", "", "1", "1Gi", "")),
			opts: func(o *Options) {
				o.Rules = Rules{CostIncrease: Off, MissingRequests: Off, MissingMemoryLimit: Off, MissingCPULimit: Error}
			},
			wantRules:  []string{"error:missing-cpu-limit"},
			wantResult: "fail", wantCost: core + gib, wantStatus: []string{"added"},
		},
		{
			name:       "snapshot mode checks everything, counts no increase",
			head:       files("a.yaml", deploy("api", "3", "1", "1Gi", "")),
			opts:       func(o *Options) { o.Base = ""; o.MaxMonthlyIncrease = ptr(0) },
			wantRules:  []string{"warn:missing-memory-limit"},
			wantResult: "pass", wantStatus: []string{"present"},
		},
		{
			name: "invalid quantity is an error",
			head: files("a.yaml", deploy("api", "1", "lots", "1Gi", "1Gi")),
			// The unparsable CPU counts as unset, so the request is missing too.
			wantRules:  []string{"error:invalid-resources", "error:missing-requests", "warn:cost-increase"},
			wantResult: "fail", wantCost: gib, wantStatus: []string{"added"},
		},
		{
			name: "CronJob: rules apply, no cost",
			head: files("cj.yaml", `apiVersion: batch/v1
kind: CronJob
metadata: {name: nightly, namespace: ops}
spec:
  schedule: "0 1 * * *"
  jobTemplate:
    spec:
      template:
        spec:
          containers:
            - name: job
              image: job:1
              resources: {requests: {cpu: "4"}}
`),
			wantRules:  []string{"error:missing-requests", "warn:missing-memory-limit"},
			wantResult: "fail", wantStatus: []string{"added"},
		},
		{
			name:       "same name in two environments is matched per file",
			base:       files("prod/a.yaml", deploy("api", "4", "1", "1Gi", "1Gi"), "dev/a.yaml", deploy("api", "1", "1", "1Gi", "1Gi")),
			head:       files("prod/a.yaml", deploy("api", "4", "1", "1Gi", "1Gi"), "dev/a.yaml", deploy("api", "2", "1", "1Gi", "1Gi")),
			wantRules:  []string{"warn:cost-increase"},
			wantResult: "pass", wantCost: core + gib, wantStatus: []string{"changed"},
		},
		{
			name:       "moving a workload between files is not a cost change",
			base:       files("old.yaml", deploy("api", "2", "1", "1Gi", "1Gi")),
			head:       files("new.yaml", deploy("api", "2", "1", "1Gi", "1Gi")),
			wantResult: "pass",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := defaults()
			if tt.opts != nil {
				tt.opts(&o)
			}
			doc := Run(tt.base, tt.head, o)
			if got := strings.Join(rules(doc), ","); got != strings.Join(tt.wantRules, ",") {
				t.Errorf("findings = %v, want %v\n%+v", rules(doc), tt.wantRules, doc.Findings)
			}
			if doc.Result != tt.wantResult {
				t.Errorf("result = %s, want %s", doc.Result, tt.wantResult)
			}
			if !near(doc.Summary.MonthlyCostChangeUSD, tt.wantCost) {
				t.Errorf("cost change = %v, want %v", doc.Summary.MonthlyCostChangeUSD, tt.wantCost)
			}
			var status []string
			for _, w := range doc.Workloads {
				status = append(status, w.Status)
			}
			if strings.Join(status, ",") != strings.Join(tt.wantStatus, ",") {
				t.Errorf("statuses = %v, want %v", status, tt.wantStatus)
			}
		})
	}
}

func TestReplicasModel(t *testing.T) {
	const withHPA = `apiVersion: apps/v1
kind: Deployment
metadata: {name: api}
spec:
  replicas: 10
  template:
    spec:
      containers: [{name: app, image: app:1, resources: {requests: {cpu: "1", memory: 1Gi}, limits: {memory: 1Gi}}}]
---
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata: {name: api}
spec:
  scaleTargetRef: {apiVersion: apps/v1, kind: Deployment, name: api}
  minReplicas: 3
  maxReplicas: 20
`
	const ds = `apiVersion: apps/v1
kind: DaemonSet
metadata: {name: agent, namespace: obs}
spec:
  template:
    spec:
      containers: [{name: agent, image: a:1, resources: {requests: {cpu: 100m, memory: 128Mi}, limits: {memory: 128Mi}}}]
`
	o := defaults()
	o.Base, o.DaemonSetNodes = "", 5
	doc := Run(nil, files("hpa.yaml", withHPA, "ds.yaml", ds), o)
	got := map[string]schema.CheckResult{}
	for _, w := range doc.Workloads {
		got[w.Workload.Name] = w
	}
	if a := got["api"]; a.After.Replicas != 3 || !strings.Contains(strings.Join(a.Notes, ";"), "HPA api: priced at minReplicas 3 (scales up to 20)") {
		t.Errorf("api = %+v", a)
	}
	if d := got["agent"]; d.After.Replicas != 5 || !strings.Contains(strings.Join(d.Notes, ";"), "priced on 5 node(s)") {
		t.Errorf("agent = %+v", d)
	}
}

func TestSkipped(t *testing.T) {
	tests := []struct{ name, src, want string }{
		{"helm template", "{{- if .Values.enabled }}\nkind: Deployment\n{{- end }}\n", "not plain YAML"},
		{"kustomize patch", "kind: Deployment\nmetadata: {name: api}\nspec:\n  template:\n    spec:\n      containers: [{name: app, resources: {requests: {cpu: 2}}}]\n", "no container image"},
		{"no containers", "kind: Deployment\nmetadata: {name: api}\nspec: {}\n", "no containers"},
		{"templated replicas", "kind: Deployment\nmetadata: {name: api}\nspec:\n  replicas: many\n  template: {spec: {containers: [{name: a, image: a}]}}\n", `replicas "many"`},
		{"no name", "kind: Deployment\nmetadata: {}\n", "without metadata.name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := defaults()
			o.Base = ""
			doc := Run(nil, files("x.yaml", tt.src), o)
			if len(doc.SkippedFiles) != 1 || !strings.Contains(doc.SkippedFiles[0].Reason, tt.want) || len(doc.Workloads) != 0 {
				t.Errorf("skipped = %+v, workloads %d; want %q", doc.SkippedFiles, len(doc.Workloads), tt.want)
			}
		})
	}
	// Base-side problems are reported too, labelled.
	doc := Run(files("x.yaml", "{{- if .Values.enabled }}\nkind: Deployment\n"), nil, defaults())
	if len(doc.SkippedFiles) != 1 || !strings.HasPrefix(doc.SkippedFiles[0].Reason, "(base) ") {
		t.Errorf("base skip = %+v", doc.SkippedFiles)
	}
}

// Non-workload documents (Services, ConfigMaps) are ignored without a note.
func TestIgnoresOtherKinds(t *testing.T) {
	o := defaults()
	o.Base = ""
	doc := Run(nil, files("x.yaml", "kind: Service\nmetadata: {name: a}\n---\nkind: ConfigMap\nmetadata: {name: b}\n"), o)
	if len(doc.Workloads) != 0 || len(doc.SkippedFiles) != 0 || doc.Result != "pass" {
		t.Errorf("doc = %+v", doc)
	}
}

func TestFindingLocations(t *testing.T) {
	doc := Run(nil, files("a.yaml", deploy("api", "1", "", "1Gi", "1Gi")), defaults())
	f := doc.Findings[0]
	if f.Rule != RuleMissingRequests || f.File != "a.yaml" || f.Line != 11 || f.Container != "app" || f.Workload == nil || f.Workload.Name != "api" {
		t.Errorf("finding = %+v", f)
	}
	if !strings.Contains(f.Message, `container "app" has no cpu request`) {
		t.Errorf("message = %q", f.Message)
	}
}

// The JSON contract (trikor.check/v1).
func TestCheckJSONGolden(t *testing.T) {
	o := defaults()
	o.MaxMonthlyIncrease = ptr(10)
	doc := Run(
		files("apps/api.yaml", deploy("api", "2", "500m", "1Gi", "1Gi")),
		files("apps/api.yaml", deploy("api", "3", "500m", "1Gi", "1Gi"), "apps/worker.yaml", deploy("worker", "1", "250m", "", "")),
		o)
	var b bytes.Buffer
	if err := schema.Encode(&b, doc); err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "schema/check-v1.json", b.Bytes())
}

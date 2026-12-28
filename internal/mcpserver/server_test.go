package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/schema"
)

type fakeScanner struct {
	rows []ScanRow
	err  error
	got  []string
}

func (f *fakeScanner) Scan(_ context.Context, ns []string) ([]ScanRow, error) {
	f.got = ns
	return f.rows, f.err
}

type fakeRecommender struct {
	shown, skipped []domain.Recommendation
	err            error
	got            Filter
}

func (f *fakeRecommender) Recommend(_ context.Context, flt Filter) ([]domain.Recommendation, []domain.Recommendation, error) {
	f.got = flt
	return f.shown, f.skipped, f.err
}

type fakePR struct {
	res  PRResult
	err  error
	got  PRRequest
	call int
}

func (f *fakePR) CreatePRs(_ context.Context, r PRRequest) (PRResult, error) {
	f.call++
	f.got = r
	return f.res, f.err
}

func rec(ns, name string, saving float64, conf domain.Confidence) domain.Recommendation {
	return domain.Recommendation{
		Workload: domain.WorkloadRef{Namespace: ns, Kind: domain.Deployment, Name: name}, MonthlySavings: saving, Confidence: conf,
		Containers: []domain.ContainerRec{{Container: "app", Reasons: []string{"cpu: p95 200m → 230m"}}},
	}
}

type fixture struct {
	srv *Server
	sc  *fakeScanner
	rc  *fakeRecommender
	pr  *fakePR
}

func newFixture(allowPR bool) *fixture {
	f := &fixture{
		sc: &fakeScanner{rows: []ScanRow{
			{Workload: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "checkout"}, Container: "api", Replicas: 3, IdleMonthlyCost: 61.32},
			{Workload: domain.WorkloadRef{Namespace: "data", Kind: domain.Deployment, Name: "etl"}, Container: "w", Replicas: 1, IdleMonthlyCost: 3.1},
			{Workload: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "web"}, Container: "w", Replicas: 1, IdleMonthlyCost: 2},
		}},
		rc: &fakeRecommender{
			shown: []domain.Recommendation{rec("shop", "checkout", 40, domain.High), rec("data", "etl", 7.25, domain.Medium), rec("shop", "web", 10, domain.Low)},
			skipped: []domain.Recommendation{{
				Workload: domain.WorkloadRef{Namespace: "shop", Kind: domain.Deployment, Name: "cart"}, Skipped: true, SkipReason: "below the $5.00 minimum",
			}},
		},
		pr: &fakePR{res: PRResult{Groups: []PRGroupResult{{Title: "t", File: "apps/shop.yaml", Branch: "trikor/x", PRURL: "https://example.test/pr/1"}}}},
	}
	f.srv = &Server{Name: "trikor", Version: "v0", Scanner: f.sc, Recommender: f.rc, PR: f.pr, AllowPR: allowPR}
	return f
}

// call sends the given lines through Serve and returns the decoded responses.
func (f *fixture) call(t *testing.T, lines ...string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := f.srv.Serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var resps []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("response is not one JSON object per line: %v\n%q", err, l)
		}
		resps = append(resps, m)
	}
	return resps
}

func toolReq(id int, name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args)
}

// toolText returns the text of a tools/call result and whether it is an error result.
func toolText(t *testing.T, resp map[string]any) (string, bool) {
	t.Helper()
	res, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", resp)
	}
	content := res["content"].([]any)
	return content[0].(map[string]any)["text"].(string), res["isError"].(bool)
}

func TestInitialize(t *testing.T) {
	f := newFixture(false)
	tests := []struct {
		name, params, wantVersion string
	}{
		{"echoes supported version", `{"protocolVersion":"2024-11-05","capabilities":{}}`, "2024-11-05"},
		{"falls back to newest", `{"protocolVersion":"1999-01-01"}`, "2025-06-18"},
		{"no params", ``, "2025-06-18"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line := `{"jsonrpc":"2.0","id":1,"method":"initialize"`
			if tt.params != "" {
				line += `,"params":` + tt.params
			}
			resp := f.call(t, line+`}`)[0]
			res := resp["result"].(map[string]any)
			if res["protocolVersion"] != tt.wantVersion {
				t.Errorf("version = %v, want %v", res["protocolVersion"], tt.wantVersion)
			}
			if _, ok := res["capabilities"].(map[string]any)["tools"]; !ok {
				t.Errorf("tools capability missing: %v", res)
			}
			if res["serverInfo"].(map[string]any)["name"] != "trikor" {
				t.Errorf("serverInfo = %v", res["serverInfo"])
			}
			if resp["jsonrpc"] != "2.0" || resp["id"].(float64) != 1 {
				t.Errorf("envelope = %v", resp)
			}
		})
	}
}

func TestToolsList(t *testing.T) {
	resp := newFixture(false).call(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)[0]
	tools := resp["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, x := range tools {
		tl := x.(map[string]any)
		names = append(names, tl["name"].(string))
		if tl["description"] == "" || tl["inputSchema"].(map[string]any)["type"] != "object" {
			t.Errorf("tool %v lacks description/schema", tl["name"])
		}
	}
	want := "scan_cluster,list_recommendations,explain_workload,savings_summary,check_manifests,verify_pr,create_rightsizing_pr"
	if strings.Join(names, ",") != want {
		t.Errorf("tools = %v", names)
	}
}

func TestProtocolEdges(t *testing.T) {
	f := newFixture(false)
	tests := []struct {
		name     string
		in       string
		wantCode float64 // 0 = no error
		wantNone bool    // expect no response at all
	}{
		{"parse error", `{not json`, -32700, false},
		{"batch unsupported", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, -32600, false},
		{"wrong version", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, -32600, false},
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, -32601, false},
		{"notification gets no reply", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, 0, true},
		{"unknown notification ignored", `{"jsonrpc":"2.0","method":"resources/list"}`, 0, true},
		{"ping", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, 0, false},
		{"unknown tool", toolReq(1, "nope", `{}`), -32602, false},
		{"call without name", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`, -32602, false},
		{"unknown argument", toolReq(1, "scan_cluster", `{"namespace":"x"}`), -32602, false},
		{"bad confidence", toolReq(1, "list_recommendations", `{"min_confidence":"max"}`), -32602, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resps := f.call(t, tt.in)
			if tt.wantNone {
				if len(resps) != 0 {
					t.Fatalf("want no response, got %v", resps)
				}
				return
			}
			if len(resps) != 1 {
				t.Fatalf("responses = %v", resps)
			}
			errObj, hasErr := resps[0]["error"].(map[string]any)
			switch {
			case tt.wantCode == 0 && hasErr:
				t.Errorf("unexpected error %v", errObj)
			case tt.wantCode != 0 && (!hasErr || errObj["code"] != tt.wantCode):
				t.Errorf("error = %v, want code %v", resps[0], tt.wantCode)
			}
		})
	}
}

func TestParseErrorHasNullIDAndServerContinues(t *testing.T) {
	resps := newFixture(false).call(t, `garbage`, ``, `{"jsonrpc":"2.0","id":"abc","method":"ping"}`)
	if len(resps) != 2 {
		t.Fatalf("responses = %v", resps)
	}
	if id, present := resps[0]["id"]; !present || id != nil {
		t.Errorf("parse error id = %v, want null", id)
	}
	if resps[1]["id"] != "abc" {
		t.Errorf("string ids must round-trip: %v", resps[1])
	}
}

func TestServeStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := newFixture(false).srv.Serve(ctx, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"), &bytes.Buffer{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestServeProcessesFinalLineWithoutNewline(t *testing.T) {
	var out bytes.Buffer
	if err := newFixture(false).srv.Serve(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"result":{}`) || !strings.HasSuffix(out.String(), "\n") {
		t.Errorf("out = %q", out.String())
	}
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("pipe closed") }

func TestServeWriteError(t *testing.T) {
	err := newFixture(false).srv.Serve(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"), errWriter{})
	if err == nil || !strings.Contains(err.Error(), "pipe closed") {
		t.Errorf("err = %v", err)
	}
}

func TestScanCluster(t *testing.T) {
	f := newFixture(false)
	text, isErr := toolText(t, f.call(t, toolReq(1, "scan_cluster", `{"namespaces":["shop"]}`))[0])
	if isErr {
		t.Fatal(text)
	}
	if len(f.sc.got) != 1 || f.sc.got[0] != "shop" {
		t.Errorf("namespaces passed = %v", f.sc.got)
	}
	var got struct {
		Total float64 `json:"total_idle_monthly_cost"`
		By    []struct {
			Namespace  string
			Containers int
			Idle       float64 `json:"idle_monthly_cost"`
		} `json:"by_namespace"`
		Containers []struct{ Workload string }
	}
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	if got.Total != 66.42 || len(got.By) != 2 || got.By[0].Namespace != "shop" || got.By[0].Containers != 2 || got.By[0].Idle != 63.32 {
		t.Errorf("scan = %+v", got)
	}
	if got.Containers[0].Workload != "shop/checkout" {
		t.Errorf("containers not sorted by idle desc: %+v", got.Containers)
	}
}

func TestListRecommendations(t *testing.T) {
	f := newFixture(false)
	text, isErr := toolText(t, f.call(t, toolReq(1, "list_recommendations",
		`{"namespaces":["shop"],"min_confidence":"medium","min_saving":6,"limit":2,"include_skipped":true}`))[0])
	if isErr {
		t.Fatal(text)
	}
	if f.rc.got.Confidence != domain.Medium || f.rc.got.MinSaving == nil || *f.rc.got.MinSaving != 6 || f.rc.got.Namespaces[0] != "shop" {
		t.Errorf("filter = %+v", f.rc.got)
	}
	var got struct {
		Count   int
		Total   float64                            `json:"total_monthly_savings"`
		Recs    []struct{ MonthlySavings float64 } `json:"recommendations"`
		Skipped []struct{ SkipReason string }      `json:"skipped"`
	}
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	if got.Count != 3 || got.Total != 57.25 || len(got.Recs) != 2 || len(got.Skipped) != 1 || got.Skipped[0].SkipReason == "" {
		t.Errorf("list = %+v", got)
	}
}

func TestListRecommendationsOmitsSkippedByDefault(t *testing.T) {
	text, _ := toolText(t, newFixture(false).call(t, toolReq(1, "list_recommendations", `{}`))[0])
	if strings.Contains(text, `"skipped"`) {
		t.Errorf("skipped should be opt-in:\n%s", text)
	}
}

func TestExplainWorkload(t *testing.T) {
	f := newFixture(false)
	tests := []struct {
		name, args, wantSub string
		wantErr             bool
	}{
		{"shown", `{"namespace":"shop","name":"checkout"}`, "cpu: p95 200m → 230m", false},
		{"skipped", `{"namespace":"shop","name":"cart"}`, "below the $5.00 minimum", false},
		{"missing", `{"namespace":"shop","name":"ghost"}`, "not found", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text, isErr := toolText(t, f.call(t, toolReq(1, "explain_workload", tt.args))[0])
			if isErr != tt.wantErr || !strings.Contains(text, tt.wantSub) {
				t.Errorf("isErr=%v text=%s", isErr, text)
			}
		})
	}
	if resps := f.call(t, toolReq(1, "explain_workload", `{"namespace":"shop"}`)); resps[0]["error"] == nil {
		t.Error("missing name must be an invalid-params error")
	}
}

func TestSavingsSummary(t *testing.T) {
	text, isErr := toolText(t, newFixture(false).call(t, toolReq(1, "savings_summary", `{}`))[0])
	if isErr {
		t.Fatal(text)
	}
	var got struct {
		Total     float64 `json:"total_monthly_savings"`
		Workloads int
		Skipped   int
		By        []struct {
			Namespace string
			Workloads int
			Savings   float64 `json:"monthly_savings"`
		} `json:"by_namespace"`
	}
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	if got.Total != 57.25 || got.Workloads != 3 || got.Skipped != 1 || len(got.By) != 2 || got.By[0].Namespace != "shop" || got.By[0].Savings != 50 {
		t.Errorf("summary = %+v", got)
	}
}

func TestBackendErrorsAreToolErrors(t *testing.T) {
	f := newFixture(false)
	f.rc.err = errors.New("prometheus down")
	f.sc.err = errors.New("kube down")
	for _, tool := range []string{"list_recommendations", "savings_summary", "scan_cluster"} {
		text, isErr := toolText(t, f.call(t, toolReq(1, tool, `{}`))[0])
		if !isErr || !strings.Contains(text, "down") {
			t.Errorf("%s: isErr=%v text=%q", tool, isErr, text)
		}
	}
}

func TestCreatePRDisabled(t *testing.T) {
	f := newFixture(false)
	text, isErr := toolText(t, f.call(t, toolReq(1, "create_rightsizing_pr", `{}`))[0])
	if !isErr || !strings.Contains(text, "--allow-pr") {
		t.Errorf("isErr=%v text=%q", isErr, text)
	}
	if f.pr.call != 0 {
		t.Error("PR backend must not be called when AllowPR is false")
	}
}

func TestCreatePRAllowed(t *testing.T) {
	f := newFixture(true)
	text, isErr := toolText(t, f.call(t, toolReq(1, "create_rightsizing_pr",
		`{"namespaces":["shop"],"workloads":["shop/checkout"],"dry_run":true}`))[0])
	if isErr {
		t.Fatal(text)
	}
	if f.pr.got.Confidence != domain.Medium || !f.pr.got.DryRun || f.pr.got.Workloads[0] != "shop/checkout" || f.pr.got.Namespaces[0] != "shop" {
		t.Errorf("request = %+v", f.pr.got)
	}
	if !strings.Contains(text, "https://example.test/pr/1") {
		t.Errorf("result = %s", text)
	}

	f.pr.err = errors.New("clone failed")
	text, isErr = toolText(t, f.call(t, toolReq(1, "create_rightsizing_pr", `{}`))[0])
	if !isErr || !strings.Contains(text, "clone failed") {
		t.Errorf("isErr=%v text=%q", isErr, text)
	}

	if resps := f.call(t, toolReq(1, "create_rightsizing_pr", `{"workloads":["checkout"]}`)); resps[0]["error"] == nil {
		t.Error(`"checkout" without namespace must be rejected`)
	}
}

func TestCreatePRNotConfigured(t *testing.T) {
	f := newFixture(true)
	f.srv.PR = nil
	text, isErr := toolText(t, f.call(t, toolReq(1, "create_rightsizing_pr", `{}`))[0])
	if !isErr || !strings.Contains(text, "not configured") {
		t.Errorf("isErr=%v text=%q", isErr, text)
	}
}

func TestToolsListMarksDisabledPR(t *testing.T) {
	for _, allow := range []bool{false, true} {
		resp := newFixture(allow).call(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)[0]
		tools := resp["result"].(map[string]any)["tools"].([]any)
		desc := tools[len(tools)-1].(map[string]any)["description"].(string)
		if strings.Contains(desc, "DISABLED") == allow {
			t.Errorf("allow=%v description=%q", allow, desc)
		}
	}
}

type fakeChecker struct {
	doc  schema.Check
	err  error
	got  CheckRequest
	call int
}

func (f *fakeChecker) Check(_ context.Context, r CheckRequest) (schema.Check, error) {
	f.call++
	f.got = r
	return f.doc, f.err
}

type fakeVerifier struct {
	doc  schema.Verification
	err  error
	got  VerifyRequest
	call int
}

func (f *fakeVerifier) Verify(_ context.Context, r VerifyRequest) (schema.Verification, error) {
	f.call++
	f.got = r
	return f.doc, f.err
}

func TestCheckManifestsTool(t *testing.T) {
	f := newFixture(false)
	ck := &fakeChecker{doc: schema.Check{Schema: schema.CheckV1, Result: "fail", Summary: schema.CheckSummary{MonthlyCostChangeUSD: 27.74, Errors: 1}}}
	f.srv.Checker = ck
	resp := f.call(t, toolReq(1, "check_manifests", `{"paths":["deploy"],"base_ref":"origin/main","fail_on":"warn"}`))[0]
	text, isErr := toolText(t, resp)
	if isErr {
		t.Fatalf("tool error: %s", text)
	}
	var doc schema.Check
	if err := json.Unmarshal([]byte(text), &doc); err != nil || doc.Schema != schema.CheckV1 || doc.Summary.MonthlyCostChangeUSD != 27.74 || doc.Result != "fail" {
		t.Errorf("doc = %+v (%v)\n%s", doc, err, text)
	}
	if g := ck.got; strings.Join(g.Paths, ",") != "deploy" || g.BaseRef != "origin/main" || g.FailOn != "warn" {
		t.Errorf("request = %+v", g)
	}
	// A failing check is data, not a tool error: the model reads result and findings.
	tests := []struct{ name, args, want string }{
		{"absolute path", `{"paths":["/etc"]}`, "must be relative"},
		{"parent path", `{"paths":["a/../../x"]}`, "must be relative"},
		{"before outside", `{"before":"../base"}`, "must be relative"},
		{"option-like ref", `{"base_ref":"--output=x"}`, "not a git ref"},
		{"both baselines", `{"base_ref":"main","before":"b"}`, "not both"},
		{"bad fail_on", `{"fail_on":"maybe"}`, "fail_on must be"},
		{"unknown key", `{"repo":"/"}`, "unknown field"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := f.call(t, toolReq(10+i, "check_manifests", tt.args))[0]
			e, ok := resp["error"].(map[string]any)
			if !ok || e["code"].(float64) != codeInvalidParams || !strings.Contains(e["message"].(string), tt.want) {
				t.Errorf("resp = %v, want -32602 %q", resp, tt.want)
			}
		})
	}
	if ck.call != 1 {
		t.Errorf("invalid calls reached the checker: %d calls", ck.call)
	}
	ck.err = errors.New("no merge base")
	if text, isErr := toolText(t, f.call(t, toolReq(30, "check_manifests", `{}`))[0]); !isErr || !strings.Contains(text, "no merge base") {
		t.Errorf("backend error = %q, %v", text, isErr)
	}
	f.srv.Checker = nil
	if text, isErr := toolText(t, f.call(t, toolReq(31, "check_manifests", `{}`))[0]); !isErr || !strings.Contains(text, "not configured") {
		t.Errorf("unconfigured = %q", text)
	}
}

func TestVerifyPRTool(t *testing.T) {
	f := newFixture(false) // no --allow-pr: verify is read-only and needs none
	vf := &fakeVerifier{doc: schema.Verification{Schema: schema.VerificationV1, Result: "regressed",
		Workloads: []schema.VerifiedWorkload{{Status: "regressed", Rollback: &schema.Rollback{Advice: "revert"}}}}}
	f.srv.Verifier = vf
	text, isErr := toolText(t, f.call(t, toolReq(1, "verify_pr", `{"baseline":"## PR\n<!-- trikor.baseline/v1\n{}\n-->","window":"6h"}`))[0])
	if isErr {
		t.Fatalf("tool error: %s", text)
	}
	var doc schema.Verification
	if err := json.Unmarshal([]byte(text), &doc); err != nil || doc.Schema != schema.VerificationV1 || doc.Workloads[0].Rollback == nil {
		t.Errorf("doc = %+v (%v)", doc, err)
	}
	if vf.got.Window != "6h" || !strings.Contains(vf.got.Baseline, "trikor.baseline/v1") {
		t.Errorf("request = %+v", vf.got)
	}
	if f.pr.call != 0 {
		t.Error("verify_pr must never reach the PR opener")
	}
	big := `{"baseline":"` + strings.Repeat("x", MaxBaselineBytes+1) + `"}`
	for i, tt := range []struct{ args, want string }{
		{`{}`, "baseline is required"},
		{`{"baseline":"  "}`, "baseline is required"},
		{big, "larger than"},
		{`{"baseline":"x","context":"eks-prod"}`, "unknown field"},
		{`{"baseline":"x","rollback":true}`, "unknown field"},
	} {
		resp := f.call(t, toolReq(10+i, "verify_pr", tt.args))[0]
		e, ok := resp["error"].(map[string]any)
		if !ok || !strings.Contains(e["message"].(string), tt.want) {
			t.Errorf("%d: resp = %v, want %q", i, resp, tt.want)
		}
	}
	if vf.call != 1 {
		t.Errorf("invalid calls reached the verifier: %d", vf.call)
	}
}

func TestSavingsSummaryGroupBy(t *testing.T) {
	f := newFixture(false)
	f.srv.AllocationLabels = []string{"team"}
	f.rc.shown[0].Allocation = map[string]string{"team": "payments"} // shop/checkout 40
	f.rc.shown[2].Allocation = map[string]string{"team": "payments"} // shop/web 10
	text, isErr := toolText(t, f.call(t, toolReq(1, "savings_summary", `{"group_by":"team"}`))[0])
	if isErr {
		t.Fatal(text)
	}
	var got struct {
		GroupBy string `json:"group_by"`
		By      []struct {
			Group     string
			Workloads int
			Savings   float64 `json:"monthly_savings"`
		} `json:"by_group"`
	}
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	if got.GroupBy != "team" || len(got.By) != 2 || got.By[0].Group != "payments" || got.By[0].Workloads != 2 || got.By[0].Savings != 50 ||
		got.By[1].Group != "(unallocated)" || got.By[1].Savings != 7.25 {
		t.Errorf("by_group = %+v", got)
	}

	// Only configured keys: anything else is invalid params, and the schema advertises the enum.
	resp := f.call(t, toolReq(2, "savings_summary", `{"group_by":"owner"}`))[0]
	if e, ok := resp["error"].(map[string]any); !ok || e["code"] != float64(-32602) {
		t.Errorf("unconfigured group_by must be invalid params: %v", resp)
	}
	list := f.call(t, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)[0]
	if b, _ := json.Marshal(list); !strings.Contains(string(b), `"group_by":{"description"`) || !strings.Contains(string(b), `"enum":["team"]`) {
		t.Errorf("tools/list must advertise group_by with the configured keys: %s", b)
	}
	// Without configured labels the argument is not offered and is refused.
	g := newFixture(false)
	if b, _ := json.Marshal(g.call(t, `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)[0]); strings.Contains(string(b), "group_by") {
		t.Errorf("group_by must not be offered without costAllocation.labels")
	}
	if e, ok := g.call(t, toolReq(5, "savings_summary", `{"group_by":"team"}`))[0]["error"].(map[string]any); !ok || e["code"] != float64(-32602) {
		t.Errorf("group_by without configured labels must be invalid params")
	}
}

// An agent must ask for real PRs explicitly, name the workloads, and stay under the cap: a
// call without dry_run is a dry run, and the backend never sees a refused request.
func TestCreatePRSafeDefaults(t *testing.T) {
	tests := []struct {
		name, args string
		maxPRs     int
		wantErr    string // "" = the backend is called
		wantDryRun bool
	}{
		{name: "dry_run omitted: a dry run", args: `{}`, wantDryRun: true},
		{name: "dry_run omitted, with workloads: a dry run", args: `{"workloads":["shop/checkout"]}`, wantDryRun: true},
		{name: "real PRs without workloads: refused", args: `{"dry_run":false}`, wantErr: "name the workloads"},
		{name: "real PRs over the cap: refused", args: `{"dry_run":false,"workloads":["a/1","a/2","a/3","a/4"]}`, wantErr: "at most 3"},
		{name: "real PRs, explicit and under the cap", args: `{"dry_run":false,"workloads":["shop/checkout"]}`},
		{name: "a higher cap from the operator", args: `{"dry_run":false,"workloads":["a/1","a/2","a/3","a/4"]}`, maxPRs: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(true)
			f.srv.MaxPRs = tt.maxPRs
			resp := f.call(t, toolReq(1, "create_rightsizing_pr", tt.args))[0]
			if tt.wantErr != "" {
				e, _ := resp["error"].(map[string]any)
				if msg, _ := e["message"].(string); !strings.Contains(msg, tt.wantErr) || f.pr.call != 0 {
					t.Fatalf("resp=%v calls=%d, want an invalid-arguments error with %q", resp, f.pr.call, tt.wantErr)
				}
				return
			}
			text, isErr := toolText(t, resp)
			if isErr || f.pr.call != 1 || f.pr.got.DryRun != tt.wantDryRun {
				t.Fatalf("isErr=%v calls=%d dryRun=%v text=%q", isErr, f.pr.call, f.pr.got.DryRun, text)
			}
		})
	}
}

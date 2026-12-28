package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// runMCPCmd runs `trikor mcp <args>` with stdin = the given JSON-RPC lines.
func runMCPCmd(t *testing.T, extra Deps, stdin []string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	deps := Deps{NewInventory: fakeInventory, NewMetrics: fakeMetrics, Rates: fakeRates, PR: extra.PR,
		InstanceRates: extra.InstanceRates, GitChanges: extra.GitChanges}
	if extra.NewMetrics != nil {
		deps.NewMetrics = extra.NewMetrics
	}
	cmd := NewRootCommand(BuildInfo{Version: "v0.0.1"}, deps, &out)
	cmd.SetIn(strings.NewReader(strings.Join(stdin, "\n") + "\n"))
	cmd.SetArgs(append([]string{"mcp"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func rpcLines(t *testing.T, out string) []map[string]any {
	t.Helper()
	var resps []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("stdout must carry only JSON-RPC lines: %v\n%q", err, l)
		}
		resps = append(resps, m)
	}
	return resps
}

func callLine(id int, tool, args string) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": json.RawMessage(args)}})
	return string(b)
}

func resultText(t *testing.T, resp map[string]any) (string, bool) {
	t.Helper()
	res, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", resp)
	}
	return res["content"].([]any)[0].(map[string]any)["text"].(string), res["isError"].(bool)
}

// Stub data: see recommend_test.go (checkout saves ~$39.83, idle 61.32; frontend skipped, idle 2.19).
func TestMCPTools(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	out, err := runMCPCmd(t, Deps{}, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		callLine(2, "scan_cluster", `{}`),
		callLine(3, "list_recommendations", `{"include_skipped":true}`),
		callLine(4, "explain_workload", `{"namespace":"shop","name":"checkout"}`),
		callLine(5, "savings_summary", `{}`),
		callLine(6, "create_rightsizing_pr", `{}`),
	}, "--context", "kind-gitsize", "--prometheus", "http://prom:9090")
	if err != nil {
		t.Fatal(err)
	}
	resps := rpcLines(t, out)
	if len(resps) != 6 { // the notification gets no reply
		t.Fatalf("got %d responses:\n%s", len(resps), out)
	}
	if v := resps[0]["result"].(map[string]any)["serverInfo"].(map[string]any)["version"]; v != "v0.0.1" {
		t.Errorf("server version = %v", v)
	}
	checks := []struct {
		idx     int
		wantErr bool
		want    []string
	}{
		{1, false, []string{`"total_idle_monthly_cost": 63.51`, "shop/checkout"}},
		{2, false, nil}, // JSON shape checked below
		{3, false, []string{"capped at -50% per PR"}},
		{4, false, []string{`"workloads": 1`, `"namespace": "shop"`}},
		{5, true, []string{"--allow-pr"}},
	}
	for _, c := range checks {
		text, isErr := resultText(t, resps[c.idx])
		if isErr != c.wantErr {
			t.Errorf("response %d isError=%v: %s", c.idx, isErr, text)
		}
		for _, w := range c.want {
			if !strings.Contains(text, w) {
				t.Errorf("response %d missing %q:\n%s", c.idx, w, text)
			}
		}
	}
	text, _ := resultText(t, resps[2])
	for _, w := range []string{`"count": 1`, "below the $5.00 minimum"} {
		if !strings.Contains(text, w) {
			t.Errorf("list_recommendations missing %q:\n%s", w, text)
		}
	}
}

func TestMCPNamespaceOverride(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	if _, err := runMCPCmd(t, Deps{}, []string{callLine(1, "scan_cluster", `{"namespaces":["data"]}`)},
		"--context", "kind-gitsize", "--prometheus", "http://p", "-n", "shop"); err != nil {
		t.Fatal(err)
	}
	if len(lastFilter.Namespaces) != 1 || lastFilter.Namespaces[0] != "data" {
		t.Errorf("tool namespaces must override --namespace, filter = %+v", lastFilter)
	}
}

func TestMCPNoPrometheusIsToolError(t *testing.T) {
	t.Chdir(t.TempDir())
	out, err := runMCPCmd(t, Deps{}, []string{callLine(1, "list_recommendations", `{}`)}, "--context", "kind-gitsize")
	if err != nil {
		t.Fatal(err)
	}
	text, isErr := resultText(t, rpcLines(t, out)[0])
	if !isErr || !strings.Contains(text, "no usage data") {
		t.Errorf("isErr=%v text=%s", isErr, text)
	}
}

func TestMCPStartupErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no context", []string{"mcp"}, "context is required"},
		{"prod context", []string{"mcp", "--context", "EKS-PROD"}, "not allowed"},
		{"allow-pr without repo", []string{"mcp", "--context", "kind-gitsize", "--allow-pr"}, "--allow-pr needs --repo"},
		{"max-prs below 1", []string{"mcp", "--context", "kind-gitsize", "--max-prs", "0"}, "--max-prs must be at least 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := run(t, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestMCPCreatePR(t *testing.T) {
	t.Chdir(t.TempDir())
	metricsErr = nil
	origin := gitOrigin(t)
	base := []string{"--context", "kind-gitsize", "--prometheus", "http://p", "--allow-pr", "--repo", origin}

	t.Run("dry run returns the diff", func(t *testing.T) {
		var opened []openCall
		out, err := runMCPCmd(t, prDeps(&opened), []string{callLine(1, "create_rightsizing_pr", `{"min_confidence":"low","dry_run":true,"workloads":["shop/checkout"]}`)}, base...)
		if err != nil {
			t.Fatal(err)
		}
		text, isErr := resultText(t, rpcLines(t, out)[0])
		if isErr || !strings.Contains(text, "+              cpu: 500m") || !strings.Contains(text, `"dry_run": true`) {
			t.Errorf("isErr=%v text=%s", isErr, text)
		}
		if len(opened) != 0 {
			t.Error("dry run must not open PRs")
		}
	})

	t.Run("creating needs a token", func(t *testing.T) {
		t.Setenv(TokenEnv, "")
		var opened []openCall
		out, err := runMCPCmd(t, prDeps(&opened), []string{callLine(1, "create_rightsizing_pr", `{"min_confidence":"low","dry_run":false,"workloads":["shop/checkout"]}`)}, base...)
		if err != nil {
			t.Fatal(err)
		}
		text, isErr := resultText(t, rpcLines(t, out)[0])
		if !isErr || !strings.Contains(text, TokenEnv) {
			t.Errorf("isErr=%v text=%s", isErr, text)
		}
	})

	t.Run("opens a PR", func(t *testing.T) {
		t.Setenv(TokenEnv, "test-token")
		var opened []openCall
		out, err := runMCPCmd(t, prDeps(&opened), []string{callLine(1, "create_rightsizing_pr", `{"min_confidence":"low","dry_run":false,"workloads":["shop/checkout"]}`)}, base...)
		if err != nil {
			t.Fatal(err)
		}
		text, isErr := resultText(t, rpcLines(t, out)[0])
		if isErr || len(opened) != 1 || !strings.Contains(text, "https://github.com/acme/gitops/pull/1") {
			t.Errorf("isErr=%v opened=%+v text=%s", isErr, opened, text)
		}
	})

	t.Run("nothing matches", func(t *testing.T) {
		var opened []openCall
		out, err := runMCPCmd(t, prDeps(&opened), []string{callLine(1, "create_rightsizing_pr", `{"workloads":["shop/ghost"],"dry_run":true,"min_confidence":"low"}`)}, base...)
		if err != nil {
			t.Fatal(err)
		}
		text, isErr := resultText(t, rpcLines(t, out)[0])
		if isErr || !strings.Contains(text, "nothing to patch") {
			t.Errorf("isErr=%v text=%s", isErr, text)
		}
	})
}

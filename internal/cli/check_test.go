package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trikorai/trikor/internal/config"
	"github.com/trikorai/trikor/internal/schema"
)

const checkDeploy = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: shop
spec:
  replicas: REPLICAS
  template:
    spec:
      containers:
        - name: app
          image: app:1
          resources:
            requests:
              cpu: 500m
              memory: 1Gi
            limits:
              memory: 1Gi
`

func deployWith(replicas string) string { return strings.Replace(checkDeploy, "REPLICAS", replicas, 1) }

// checkDeps prices at $0.03/core-hour, $0.004/GiB-hour; only "e2-standard-4" is a known type.
func checkDeps(changes GitChangesFunc) Deps {
	return Deps{
		InstanceRates: func(t string) (float64, float64, bool) { return 0.03, 0.004, t == "e2-standard-4" },
		GitChanges:    changes,
	}
}

// checkRepo writes files into a temp dir plus a config, and returns the dir and config path.
func checkRepo(t *testing.T, cfg string, files map[string]string) (dir, cfgPath string) {
	t.Helper()
	dir = t.TempDir()
	for p, s := range files {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, full, s)
	}
	cfgPath = filepath.Join(t.TempDir(), "trikor.yaml")
	writeFile(t, cfgPath, cfg)
	return dir, cfgPath
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if e, ok := errors.AsType[*ExitError](err); ok {
		return e.Code
	}
	return -1
}

func TestCheckBeforeAfter(t *testing.T) {
	dir, cfg := checkRepo(t, "check:\n  maxMonthlyIncrease: 20\n", map[string]string{
		"base/api.yaml": deployWith("2"),
		"head/api.yaml": deployWith("4"),
	})
	tests := []struct {
		name     string
		args     []string
		wantCode int
		want     []string
	}{
		{
			name: "table", args: []string{"--before", filepath.Join(dir, "base"), "head"}, wantCode: 1,
			want: []string{
				"trikor check: FAIL", "1 workload(s) changed: 0 added, 1 changed",
				"+1.00 CPU cores, +2.00 GiB memory", "+$27.74/month (not a billing figure)",
				"ERROR  budget-exceeded", "net requested-resource cost change +$27.74/month exceeds check.maxMonthlyIncrease $20.00",
				"WARN   cost-increase", "head/api.yaml:1 shop/Deployment/api",
				"shop/Deployment/api  changed  2 → 4", "$27.74 → $55.48", "+$27.74",
				"Prices: embedded on-demand list price, GCP default family",
			},
		},
		{
			name: "fail-on none passes", args: []string{"--before", filepath.Join(dir, "base"), "head", "--fail-on", "none"}, wantCode: 0,
			want: []string{"trikor check: PASS"},
		},
		{
			name: "markdown", args: []string{"--before", filepath.Join(dir, "base"), "head", "-o", "md"}, wantCode: 1,
			want: []string{"## ❌ trikor check: fail", "| error | `budget-exceeded` | (whole change) |", "| `shop/Deployment/api` | changed | 2 → 4 | $27.74 → $55.48 | +$27.74 |"},
		},
		{
			name: "github annotations", args: []string{"--before", filepath.Join(dir, "base"), "head", "-o", "github"}, wantCode: 1,
			want: []string{
				"::error title=trikor budget-exceeded::net requested-resource cost change +$27.74/month exceeds",
				"::warning file=head/api.yaml,line=1,title=trikor cost-increase::requested-resource cost +$27.74/month",
				"trikor check: FAIL",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runWith(t, checkDeps(nil), append([]string{"check", "--config", cfg, "--repo", dir}, tt.args...)...)
			if code := exitCode(err); code != tt.wantCode {
				t.Fatalf("exit code %d (%v), want %d\n%s", code, err, tt.wantCode, out)
			}
			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %q:\n%s", w, out)
				}
			}
		})
	}
}

func TestCheckJSON(t *testing.T) {
	dir, cfg := checkRepo(t, "check:\n  pricing:\n    cpuCoreHour: 0.05\n    memGiBHour: 0.005\n", map[string]string{"api.yaml": deployWith("1")})
	out, err := runWith(t, checkDeps(nil), "check", "--config", cfg, "--repo", dir, "-o", "json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var doc schema.Check
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if doc.Schema != schema.CheckV1 || doc.Mode != "snapshot" || doc.Result != "pass" || len(doc.Workloads) != 1 ||
		doc.Pricing.Source != "static rates from .trikor.yaml (check.pricing)" || doc.Pricing.CPUCoreHourUSD != 0.05 {
		t.Errorf("doc = %+v", doc)
	}
	if doc.Workloads[0].File != "api.yaml" || doc.Workloads[0].After.MonthlyCostUSD != 21.9 {
		t.Errorf("workload = %+v", doc.Workloads[0])
	}
}

func TestCheckBase(t *testing.T) {
	dir, cfg := checkRepo(t, "", map[string]string{
		"apps/api.yaml":      deployWith("3"),
		"apps/new.yaml":      strings.ReplaceAll(deployWith("1"), "name: api", "name: worker"),
		"apps/README.md":     "not yaml",
		"charts/x/vals.yaml": deployWith("9"), // Helm chart dirs are not plain manifests
	})
	var gotRef string
	var gotPaths []string
	changes := func(_ context.Context, d, ref string, paths []string) (GitChanges, error) {
		if d != dir {
			t.Errorf("dir = %s", d)
		}
		gotRef, gotPaths = ref, paths
		return GitChanges{
			MergeBase: "0123456789abcdef0123",
			Paths:     []string{"apps/README.md", "apps/api.yaml", "apps/gone.yaml", "apps/new.yaml", "charts/x/vals.yaml"},
			Base: map[string][]byte{
				"apps/api.yaml":  []byte(deployWith("2")),
				"apps/gone.yaml": []byte(strings.ReplaceAll(deployWith("1"), "name: api", "name: old")),
			},
		}, nil
	}
	out, err := runWith(t, checkDeps(changes), "check", "--config", cfg, "--repo", dir, "--base", "origin/main", "apps", "-o", "json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if gotRef != "origin/main" || strings.Join(gotPaths, ",") != "apps" {
		t.Errorf("GitChanges(%q, %v)", gotRef, gotPaths)
	}
	var doc schema.Check
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	s := doc.Summary
	if doc.BaseCommit != "0123456789abcdef0123" || s.Added != 1 || s.Changed != 1 || s.Removed != 1 || s.Workloads != 3 {
		t.Errorf("summary = %+v, base %q", s, doc.BaseCommit)
	}
	// api +1 replica (+13.87), worker added (+13.87), old removed (-13.87).
	if s.MonthlyCostChangeUSD != 13.87 || doc.Result != "pass" {
		t.Errorf("cost = %v, result %s", s.MonthlyCostChangeUSD, doc.Result)
	}
	tbl, _ := runWith(t, checkDeps(changes), "check", "--config", cfg, "--repo", dir, "--base", "origin/main", "apps")
	if !strings.Contains(tbl, "changes since origin/main (merge base 0123456789ab)") {
		t.Errorf("table scope:\n%s", tbl)
	}
}

func TestCheckUsageErrors(t *testing.T) {
	dir, cfg := checkRepo(t, "", map[string]string{"api.yaml": deployWith("1")})
	badCfg := filepath.Join(t.TempDir(), "bad.yaml")
	writeFile(t, badCfg, "check:\n  failOn: sometimes\n")
	unknown := filepath.Join(t.TempDir(), "it.yaml")
	writeFile(t, unknown, "check:\n  pricing:\n    instanceType: z9.huge\n")
	tests := []struct {
		name string
		deps Deps
		args []string
		want string
	}{
		{"bad output", checkDeps(nil), []string{"-o", "xml"}, "--output must be"},
		{"bad fail-on", checkDeps(nil), []string{"--fail-on", "maybe"}, "--fail-on must be"},
		{"both baselines", checkDeps(nil), []string{"--base", "main", "--before", "x"}, "not both"},
		{"unknown flag", checkDeps(nil), []string{"--nope"}, "unknown flag"},
		{"bad config", checkDeps(nil), []string{"--config", badCfg}, "check.failOn"},
		{"unknown instance type fails closed", checkDeps(nil), []string{"--config", unknown}, `"z9.huge" is not in the embedded price tables`},
		{"no git support", checkDeps(nil), []string{"--base", "main"}, "needs git support"},
		{"git error", checkDeps(func(context.Context, string, string, []string) (GitChanges, error) {
			return GitChanges{}, errors.New("no merge base")
		}), []string{"--base", "main"}, "no merge base"},
		{"missing path", checkDeps(nil), []string{"nope"}, "read manifests"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"check", "--repo", dir}, tt.args...)
			if !strings.Contains(strings.Join(tt.args, " "), "--config") {
				args = append(args, "--config", cfg)
			}
			out, err := runWith(t, tt.deps, args...)
			if exitCode(err) != ExitUsage || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v (code %d), want code 2 and %q\n%s", err, exitCode(err), tt.want, out)
			}
		})
	}
}

func TestCheckRates(t *testing.T) {
	inst := func(t string) (float64, float64, bool) { return 0.02, 0.003, t == "m5.large" }
	tests := []struct {
		name    string
		p       config.CheckPricing
		inst    InstanceRatesFunc
		cpu     float64
		source  string
		wantErr string
	}{
		{"config rates win", config.CheckPricing{CPUCoreHour: 0.04, MemGiBHour: 0.005}, inst, 0.04, "static rates from .trikor.yaml", ""},
		{"known instance type", config.CheckPricing{InstanceType: "m5.large"}, inst, 0.02, "embedded on-demand list price for m5.large (AWS us-east-1 table; prices in other regions differ)", ""},
		{"default family", config.CheckPricing{}, inst, 0.02, "GCP default family (GCP us-central1 table", ""},
		{"unknown instance type", config.CheckPricing{InstanceType: "x"}, inst, 0, "", "not in the embedded price tables"},
		{"no tables", config.CheckPricing{}, nil, 0, "", "no embedded price tables"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			region := func(it string) string {
				return map[string]string{"m5.large": "AWS us-east-1", "": "GCP us-central1"}[it]
			}
			r, source, err := checkRates(tt.p, tt.inst, region)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || r.CPUCoreHour != tt.cpu || !strings.Contains(source, tt.source) {
				t.Errorf("rates = %+v, %q, %v", r, source, err)
			}
		})
	}
}

func TestGitHubEscaping(t *testing.T) {
	if got := ghData("50% off\nnext"); got != "50%25 off%0Anext" {
		t.Errorf("ghData = %q", got)
	}
	if got := ghProp("a:b,c"); got != "a%3Ab%2Cc" {
		t.Errorf("ghProp = %q", got)
	}
}

// An absolute path inside --repo means the same as its repo-relative form (reports name files
// relative to the repo); one outside --repo is refused with a clear message, not a stripped "/".
func TestCheckAbsolutePaths(t *testing.T) {
	dir, cfg := checkRepo(t, "", map[string]string{"base/api.yaml": deployWith("2"), "head/api.yaml": deployWith("4")})
	run := func(paths ...string) (string, error) {
		return runWith(t, checkDeps(nil), append([]string{"check", "--config", cfg, "--repo", dir, "--before", filepath.Join(dir, "base"), "-o", "github", "--fail-on", "none"}, paths...)...)
	}
	rel, err := run("head")
	if err != nil {
		t.Fatalf("%v\n%s", err, rel)
	}
	abs, err := run(filepath.Join(dir, "head"))
	if err != nil || abs != rel {
		t.Fatalf("absolute inside --repo must match the relative form: %v\n--- abs\n%s\n--- rel\n%s", err, abs, rel)
	}
	outside := t.TempDir()
	if _, err := run(outside); err == nil || !strings.Contains(err.Error(), "outside --repo") {
		t.Errorf("absolute path outside --repo: err = %v", err)
	}
}

// The PR comment renders names and messages from the PR's own files: they must not mention
// people (@user, @org/team), inject HTML, or break the tables.
func TestCheckMarkdownNeutralizesUntrustedText(t *testing.T) {
	w := schema.Workload{Namespace: "shop", Kind: "Deployment", Name: "api@octocat"}
	d := schema.Check{
		Result: "fail", Mode: "diff", Base: "main@{u}", BaseCommit: "abc",
		Findings: []schema.Finding{{Rule: "missing-requests", Severity: "error", Workload: &w, Container: "app",
			File: "apps/@acme/team`x|y.yaml", Line: 3, Message: "ping @acme/sre <img src=x onerror=alert(1)> | done"}},
		Workloads:    []schema.CheckResult{{Workload: w, Status: "added"}},
		SkippedFiles: []schema.Skipped{{File: "charts/@evil.yaml", Reason: "cc @someone"}},
	}
	var b bytes.Buffer
	if err := renderCheckMarkdown(&b, d); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, mention := range []string{"@octocat", "@acme", "@evil", "@someone", "@{u}"} {
		for i := 0; ; {
			j := strings.Index(out[i:], mention)
			if j < 0 {
				break
			}
			if !insideCode(out, i+j) {
				t.Errorf("%q is a live mention outside code:\n%s", mention, out)
				break
			}
			i += j + 1
		}
	}
	if strings.Contains(out, "<img") {
		t.Errorf("raw HTML in the comment:\n%s", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "| error") || strings.HasPrefix(line, "| `shop") {
			if n := strings.Count(strings.ReplaceAll(line, `\|`, ""), "|"); n != 5 && n != 6 {
				t.Errorf("table row has %d cell separators: %s", n, line)
			}
		}
	}
	if !strings.Contains(out, "``apps/@acme/team`x\\|y.yaml:3 shop/Deployment/api@octocat app``") {
		t.Errorf("a path with a backtick must be in a longer code span:\n%s", out)
	}
}

// insideCode reports whether position i sits inside a code span on its line: an opening fence
// (a run of backticks) before i that no run of the same length has closed yet.
func insideCode(s string, i int) bool {
	start := strings.LastIndex(s[:i], "\n") + 1
	open := ""
	for j := start; j < i; {
		if s[j] != '`' {
			j++
			continue
		}
		k := j
		for k < len(s) && s[k] == '`' {
			k++
		}
		if run := s[j:k]; open == "" {
			open = run
		} else if run == open {
			open = ""
		}
		j = k
	}
	return open != ""
}

// The PR-comment escapers hold for any input: prose cannot mention, inject HTML or break a line;
// a code span cannot be closed early by a backtick inside it.
func FuzzMarkdownEscapes(f *testing.F) {
	for _, s := range []string{"@octocat", "a`b", "``", "<img src=x>", "x|y\nz", "@@", "`", " ` "} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		txt := mdText(s)
		if strings.ContainsAny(txt, "<>\r\n") {
			t.Fatalf("mdText(%q) = %q keeps <, > or a newline", s, txt)
		}
		for i := 0; i < len(txt); i++ {
			if txt[i] == '@' && !strings.HasPrefix(txt[i+1:], "\u200b") {
				t.Fatalf("mdText(%q) = %q has a bare @", s, txt)
			}
		}
		code := mdCode(s)
		if s == "" {
			if code != "" {
				t.Fatalf("mdCode(\"\") = %q, want empty", code)
			}
			return
		}
		n := 0
		for n < len(code) && code[n] == '`' {
			n++
		}
		fence := strings.Repeat("`", n)
		if n == 0 || !strings.HasSuffix(code, fence) || len(code) < 2*n {
			t.Fatalf("mdCode(%q) = %q is not one fenced span", s, code)
		}
		inner := code[n : len(code)-n]
		if strings.Contains(inner, fence) || strings.ContainsAny(inner, "\r\n") {
			t.Fatalf("mdCode(%q) = %q can be closed early", s, code)
		}
	})
}

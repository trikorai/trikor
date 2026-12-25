package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/schema"
)

// check_manifests runs the same code as `trikor check`, reading only inside --check-dir.
func TestMCPCheckManifests(t *testing.T) {
	t.Chdir(t.TempDir())
	dir, cfg := checkRepo(t, "check:\n  maxMonthlyIncrease: 20\n", map[string]string{
		"base/api.yaml": deployWith("2"),
		"head/api.yaml": deployWith("4"),
	})
	secret := filepath.Join(t.TempDir(), "secret.yaml")
	writeFile(t, secret, strings.ReplaceAll(deployWith("1"), "name: api", "name: leaked"))
	if err := os.Symlink(secret, filepath.Join(dir, "head", "link.yaml")); err != nil {
		t.Fatal(err)
	}
	deps := checkDeps(nil)
	out, err := runMCPCmd(t, deps, []string{
		callLine(1, "check_manifests", `{"before":"base","paths":["head/api.yaml"]}`),
		callLine(2, "check_manifests", `{"paths":["head"]}`),
		callLine(3, "check_manifests", `{"paths":["../"]}`),
	}, "--context", "kind-gitsize", "--config", cfg, "--check-dir", dir)
	if err != nil {
		t.Fatal(err)
	}
	resps := rpcLines(t, out)
	text, isErr := resultText(t, resps[0])
	if isErr {
		t.Fatalf("tool error: %s", text)
	}
	var doc schema.Check
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	// Same numbers as the CLI (TestCheckBeforeAfter): +$27.74/month, over the $20 budget.
	if doc.Schema != schema.CheckV1 || doc.Result != "fail" || doc.Summary.MonthlyCostChangeUSD != 27.74 || doc.Summary.Errors != 1 || doc.Workloads[0].File != "head/api.yaml" {
		t.Errorf("doc = %+v", doc.Summary)
	}
	// The symlink to a file outside --check-dir is not read.
	text, isErr = resultText(t, resps[1])
	if !isErr || !strings.Contains(text, "link.yaml") || strings.Contains(text, "leaked") {
		t.Errorf("symlink escape: isErr=%v %s", isErr, text)
	}
	if e, ok := resps[2]["error"].(map[string]any); !ok || !strings.Contains(e["message"].(string), "must be relative") {
		t.Errorf("parent path: %v", resps[2])
	}
}

func TestMCPCheckDirMustExist(t *testing.T) {
	t.Chdir(t.TempDir())
	_, err := runMCPCmd(t, Deps{}, nil, "--context", "kind-gitsize", "--check-dir", filepath.Join(t.TempDir(), "nope"))
	if err == nil || !strings.Contains(err.Error(), "--check-dir") {
		t.Errorf("err = %v", err)
	}
}

// verify_pr runs the same code as `trikor verify`; it has no rollback and never opens a PR,
// even when the server has --allow-pr.
func TestMCPVerifyPR(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(TokenEnv, "test-token")
	origin := gitOrigin(t)
	body, _ := os.ReadFile(verifyBaseline(t, beforeRes, liveRes))
	oom := domain.UsageStats{DataCoverage: 1, MemMaxBytes: 2 << 30, OOMKills: 3, Restarts: 3}
	var opened []openCall
	deps := prDeps(&opened)
	deps.NewMetrics = withUsage(oom).NewMetrics
	args, _ := json.Marshal(map[string]string{"baseline": string(body), "window": "6h"})
	out, err := runMCPCmd(t, deps, []string{callLine(1, "verify_pr", string(args))},
		"--context", "kind-gitsize", "--prometheus", "http://p", "--allow-pr", "--repo", origin)
	if err != nil {
		t.Fatal(err)
	}
	text, isErr := resultText(t, rpcLines(t, out)[0])
	if isErr {
		t.Fatalf("tool error: %s", text)
	}
	var v schema.Verification
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatal(err)
	}
	w := v.Workloads[0]
	if v.Schema != schema.VerificationV1 || v.Result != "regressed" || v.Window != (6*time.Hour).String() || w.Rollback == nil ||
		w.Rollback.Containers[0].Restore.CPURequestMillicores != 2000 || v.VerifiedBilling.Available {
		t.Errorf("verification = %+v", v)
	}
	if len(opened) != 0 {
		t.Error("verify_pr must never open a PR")
	}
	if src, _ := os.ReadFile(filepath.Join(origin, "apps", "shop.yaml")); string(src) != shopYAML {
		t.Error("the repo must never be modified")
	}
}

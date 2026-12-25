#!/bin/sh
# End-to-end check of every trikor command against the kind lab (`make e2e`). Read-only for the
# cluster; `pr` runs as a dry run against the local lab repo, which must stay untouched.
#
# Needs: the kind-gitsize lab (kube-prometheus-stack + Online Boutique in namespace boutique),
# the lab repo ~/gitsize-lab-gitops, python3, and Prometheus reachable, e.g.:
#   kubectl --kubeconfig ~/.kube/gitsize-kind.yaml --context kind-gitsize -n monitoring \
#     port-forward svc/kps-kube-prometheus-stack-prometheus 9090:9090
#
# Overrides: TRIKOR_KUBECONFIG, TRIKOR_LAB_PROMETHEUS, TRIKOR_LAB_REPO, TRIKOR_LAB_WINDOW.
set -eu

G=./bin/trikor
KC=${TRIKOR_KUBECONFIG:-$HOME/.kube/gitsize-kind.yaml}
PROM=${TRIKOR_LAB_PROMETHEUS:-http://localhost:9090}
REPO=${TRIKOR_LAB_REPO:-$HOME/gitsize-lab-gitops}
WINDOW=${TRIKOR_LAB_WINDOW:-1h}
OUT=$(mktemp -d "${TMPDIR:-/tmp}/trikor-e2e.XXXXXX")
pass=0

ok() { pass=$((pass + 1)); echo "  ok   $1"; }
fail() { echo "  FAIL $1" >&2; echo "       details in $OUT" >&2; exit 1; }
# lab runs one command against the lab with the shared flags.
lab() { cmd=$1; shift; "$G" "$cmd" --context kind-gitsize --kubeconfig "$KC" -n boutique --prometheus "$PROM" --window "$WINDOW" "$@"; }

[ -x "$G" ] || fail "binary $G missing (run make build)"
[ -f "$KC" ] || fail "lab kubeconfig $KC missing (see docs/tasks.md, Lab)"
curl -fsS "$PROM/-/ready" > /dev/null 2>&1 || fail "Prometheus not reachable at $PROM (port-forward it; see the header of this script)"
[ -d "$REPO/.git" ] || fail "lab repo $REPO missing"

echo "safety"
"$G" scan --context eks-prod --kubeconfig "$KC" > "$OUT/refuse.txt" 2>&1 && fail "a context outside the allowlist was accepted"
grep -q 'is not allowed' "$OUT/refuse.txt" || fail "wrong refusal for an unlisted context"
ok "refuses a context outside the allowlist"
"$G" scan --kubeconfig "$KC" > "$OUT/refuse-empty.txt" 2>&1 && fail "an empty context was accepted"
grep -q 'context is required' "$OUT/refuse-empty.txt" || fail "wrong refusal for an empty context"
ok "refuses an empty context (current-context is never used)"

echo "scan / recommend / report"
lab scan > "$OUT/scan.txt" || fail "scan"
[ "$(grep -c '^boutique ' "$OUT/scan.txt")" -ge 12 ] || fail "scan: expected 12+ boutique containers"
ok "scan lists the boutique containers"
lab recommend --confidence low --min-saving 0 -o json > "$OUT/recommend.json" || fail "recommend"
python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); assert isinstance(d,list)' "$OUT/recommend.json" || fail "recommend -o json is not a JSON list"
grep -q -- '-0\.00' "$OUT/recommend.json" && fail "a saving printed as -0.00"
ok "recommend -o json"
lab recommend --confidence low --min-saving 0 --show-skipped -o json-v1 > "$OUT/recommend-v1.json" || fail "recommend -o json-v1"
python3 - "$OUT/recommend-v1.json" <<'EOF2' || fail "recommend -o json-v1 contract"
import json, sys
d = json.load(open(sys.argv[1]))
assert d["schema"] == "trikor.recommendations/v1", d["schema"]
assert d["savings"]["requested_resource_cost"]["kind"] == "estimate"
assert d["savings"]["verified_billing"]["available"] is False
assert d["counts"]["recommendations"] + d["counts"]["skipped"] == len(d["recommendations"]) >= 12
for r in d["recommendations"]:
    assert r["skipped"] == (len(r["rejections"]) > 0), r["workload"]
    for c in r["containers"]:
        assert c["usage"]["memory_p50_bytes"] > 0, (r["workload"], c["name"])
EOF2
ok "recommend -o json-v1: schema, honest savings split, evidence"
for o in html md json; do
	lab report -o "$o" > "$OUT/report.$o" || fail "report -o $o"
	[ -s "$OUT/report.$o" ] || fail "report -o $o is empty"
done
python3 -c 'import json,sys; json.load(open(sys.argv[1]))' "$OUT/report.json" || fail "report -o json is not JSON"
ok "report -o html|md|json"

echo "pr (dry run)"
head=$(git -C "$REPO" rev-parse HEAD)
lab pr --repo "$REPO" --confidence low --min-saving 0 > "$OUT/pr.txt" 2>&1 || fail "pr dry run (exit status)"
grep -q ' 0 failed' "$OUT/pr.txt" || fail "pr: a file group failed"
grep -q 'dry run: nothing pushed' "$OUT/pr.txt" || fail "pr: not a dry run"
grep -q '^+ *\(cpu\|memory\): ' "$OUT/pr.txt" || fail "pr: no resource change in the diff"
if grep '^[-+] ' "$OUT/pr.txt" | grep -v '^[-+]  *\(cpu\|memory\|requests\|limits\):' | grep -q .; then
	fail "pr: the diff touches lines other than resources"
fi
[ "$(git -C "$REPO" rev-parse HEAD)" = "$head" ] || fail "pr: the lab repo HEAD moved"
[ -z "$(git -C "$REPO" status --porcelain)" ] || fail "pr: the lab repo has local changes"
ok "pr: located, patched, validated; diff touches only resources; lab repo untouched"

echo "check (CI guardrail, no cluster)"
"$G" check --repo "$REPO" boutique -o json > "$OUT/check-snapshot.json" || fail "check: snapshot of the lab manifests should pass"
python3 - "$OUT/check-snapshot.json" <<'EOF3' || fail "check -o json contract"
import json, sys
d = json.load(open(sys.argv[1]))
assert d["schema"] == "trikor.check/v1" and d["mode"] == "snapshot" and d["result"] == "pass", d
assert len(d["workloads"]) >= 12, len(d["workloads"])
EOF3
# A throwaway clone with a CPU request raised: the change must be priced and fail the budget.
clone="$OUT/check-clone"
git clone -q "$REPO" "$clone"
git -C "$clone" checkout -q -b pr
python3 - "$clone/boutique/manifests.yaml" <<'EOF3'
import sys
p = sys.argv[1]
s = open(p).read()
i = s.index("cpu: 100m", s.index("name: frontend\n"))
open(p, "w").write(s[:i] + 'cpu: "2"' + s[i + len("cpu: 100m"):])
EOF3
printf 'check:\n  maxMonthlyIncrease: 1\n' > "$OUT/check.yaml"
set +e
"$G" check --config "$OUT/check.yaml" --repo "$clone" --base main -o github > "$OUT/check-pr.txt" 2>&1
code=$?
"$G" check --repo "$clone" --base no-such-ref > /dev/null 2>&1
usage=$?
set -e
[ "$code" -eq 1 ] || fail "check: a change over budget must exit 1, got $code"
grep -q '^::error title=trikor budget-exceeded::' "$OUT/check-pr.txt" || fail "check: no budget annotation"
grep -q '^::warning file=boutique/manifests.yaml,line=[0-9]*,title=trikor cost-increase::' "$OUT/check-pr.txt" || fail "check: no cost-increase annotation"
[ "$usage" -eq 2 ] || fail "check: an unknown base ref must exit 2, got $usage"
[ -z "$(git -C "$REPO" status --porcelain)" ] || fail "check: the lab repo has local changes"
ok "check: snapshot passes; raised request priced, over budget exits 1 with annotations; bad ref exits 2"

echo "mcp (stdio)"
printf '%s\n' \
	'{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"0"}}}' \
	'{"jsonrpc":"2.0","method":"notifications/initialized"}' \
	'{"jsonrpc":"2.0","id":2,"method":"tools/list"}' \
	'{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"scan_cluster","arguments":{}}}' \
	'{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"list_recommendations","arguments":{"min_confidence":"low","min_saving":0}}}' \
	'{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"savings_summary","arguments":{}}}' \
	'{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"explain_workload","arguments":{"namespace":"boutique","name":"frontend"}}}' \
	'{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"create_rightsizing_pr","arguments":{}}}' \
	'{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"scan_cluster","arguments":{"context":"eks-prod"}}}' \
	| lab mcp > "$OUT/mcp.out" 2> "$OUT/mcp.err" || fail "mcp exited non-zero"
python3 - "$OUT/mcp.out" <<'EOF' || fail "mcp responses"
import json, sys
got = {m["id"]: m for m in map(json.loads, open(sys.argv[1])) if "id" in m}
assert sorted(got) == list(range(1, 9)), f"ids {sorted(got)}"
assert got[1]["result"]["protocolVersion"] == "2025-06-18"
names = {t["name"] for t in got[2]["result"]["tools"]}
assert names == {"scan_cluster", "list_recommendations", "explain_workload", "savings_summary", "create_rightsizing_pr"}, names
for i in (3, 4, 5, 6):
    r = got[i]["result"]
    assert not r["isError"], (i, r)
    json.loads(r["content"][0]["text"])
assert got[7]["result"]["isError"] and "--allow-pr" in got[7]["result"]["content"][0]["text"], "PR tool must be refused"
assert got[8]["error"]["code"] == -32602, "a model must not be able to pass a context"
EOF
ok "mcp: tools work; PR tool refused without --allow-pr; context argument rejected"

echo "prometheus queries"
TRIKOR_LAB_PROMETHEUS=$PROM TRIKOR_LAB_WINDOW=$WINDOW go test -tags lab -count=1 -run TestLiveQueries ./internal/collector/prom/ > "$OUT/promql.txt" 2>&1 || fail "live PromQL test"
ok "every PromQL query runs on the lab Prometheus"

echo "e2e: $pass checks passed (outputs in $OUT)"

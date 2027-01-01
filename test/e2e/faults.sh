#!/bin/bash
# Fault injection against the kind lab (`make e2e-faults`). Every fault must fail cleanly: a clear
# message, the right exit status, no panic, no temp files left behind, nothing pushed.
#
#   F1 Prometheus unreachable          F5 the shipped read-only RBAC (deploy/rbac), as a ServiceAccount
#   F2 Prometheus answers HTTP 500     F6 that RBAC without poddisruptionbudgets
#   F3 Prometheus hangs (--timeout)    F7 that RBAC without cluster-wide pods
#   F4 Kubernetes API unreachable      F8 Ctrl-C at random points during pr
#   F9 a collector dropped the CPU throttling metrics (proxy): warned, CPU never reduced
#   F10 tenant header, token and prometheus.selector reach every query (proxy)
#
# F5-F7 create a namespace, ServiceAccounts and ClusterRoles in the kind lab only (context
# kind-gitsize) and delete them on exit. Needs the same lab and Prometheus as test/e2e/run.sh.
set -euo pipefail

G=./bin/trikor
KC=${TRIKOR_KUBECONFIG:-$HOME/.kube/gitsize-kind.yaml}
PROM=${TRIKOR_LAB_PROMETHEUS:-http://localhost:9090}
WINDOW=${TRIKOR_LAB_WINDOW:-1h}
REPO=${TRIKOR_LAB_REPO:-$HOME/gitsize-lab-gitops}
OUT=$(mktemp -d "${TMPDIR:-/tmp}/trikor-faults.XXXXXX")
NS=trikor-faults
pass=0

ok() { pass=$((pass + 1)); echo "  ok   $1"; }
fail() { echo "  FAIL $1" >&2; echo "       details in $OUT" >&2; exit 1; }
k() { kubectl --kubeconfig "$KC" --context kind-gitsize "$@"; }
# run NAME CMD...: runs trikor, records output and exit status, never aborts the script.
run() { name=$1; shift; set +e; "$G" "$@" > "$OUT/$name.txt" 2>&1; echo $? > "$OUT/$name.code"; set -e; }
code() { cat "$OUT/$1.code"; }
has() { grep -q -- "$2" "$OUT/$1.txt"; }
nopanic() { ! grep -q 'panic:\|goroutine [0-9]' "$OUT/$1.txt" || fail "$1: panicked"; }

cleanup() {
	[ -n "${SRV:-}" ] && kill "$SRV" 2>/dev/null || true
	k delete clusterrolebinding,clusterrole -l trikor-faults=1 --ignore-not-found > /dev/null 2>&1 || true
	k delete namespace "$NS" --ignore-not-found --wait=false > /dev/null 2>&1 || true
}
trap cleanup EXIT

[ -x "$G" ] || fail "binary $G missing (run make build)"
curl -fsS "$PROM/-/ready" > /dev/null 2>&1 || fail "Prometheus not reachable at $PROM"
base=(--context kind-gitsize --kubeconfig "$KC" -n boutique --window "$WINDOW")
echo "trikor fault injection (window $WINDOW)"

# F1: nothing listens on port 1.
run f1 recommend "${base[@]}" --prometheus http://127.0.0.1:1
[ "$(code f1)" != 0 ] && has f1 'prometheus query' && nopanic f1 || fail "F1: unreachable Prometheus"
ok "F1 Prometheus unreachable: exit $(code f1), names the query"

# F2 and F3: a fake Prometheus that answers 500, or never answers.
cat > "$OUT/fakeprom.py" <<'EOF'
import http.server, sys, time
mode = sys.argv[2]
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_POST(self):
        if mode == "hang":
            time.sleep(600)
        self.send_response(500); self.end_headers(); self.wfile.write(b'{"status":"error","error":"injected"}')
    do_GET = do_POST
class S(http.server.ThreadingHTTPServer):
    request_queue_size = 128  # trikor runs many queries at once; the default backlog is 5
    def handle_error(self, *a): pass  # a client gone (Ctrl-C, --timeout) is expected here
S(("127.0.0.1", int(sys.argv[1])), H).serve_forever()
EOF
python3 -I "$OUT/fakeprom.py" 19091 500 & SRV=$!; disown "$SRV"
sleep 1
run f2 recommend "${base[@]}" --prometheus http://127.0.0.1:19091
kill "$SRV"; SRV=
[ "$(code f2)" != 0 ] && has f2 'prometheus error (HTTP 500): injected' && nopanic f2 || fail "F2: Prometheus 500"
ok "F2 Prometheus HTTP 500: exit $(code f2), says 500"

python3 -I "$OUT/fakeprom.py" 19092 hang & SRV=$!; disown "$SRV"
sleep 1
start=$(date +%s)
run f3 recommend "${base[@]}" --prometheus http://127.0.0.1:19092 --timeout 5s
took=$(( $(date +%s) - start ))
kill "$SRV"; SRV=
[ "$(code f3)" != 0 ] && has f3 'timed out after 5s (--timeout)' && [ "$took" -lt 30 ] && nopanic f3 || fail "F3: hanging Prometheus (took ${took}s)"
ok "F3 Prometheus hangs: stopped by --timeout in ${took}s"

# F4: a kubeconfig whose API server does not answer.
sed 's#server: .*#server: https://127.0.0.1:1#' "$KC" > "$OUT/dead-kubeconfig"
run f4 recommend --context kind-gitsize --kubeconfig "$OUT/dead-kubeconfig" -n boutique --window "$WINDOW" --prometheus "$PROM" --timeout 60s
[ "$(code f4)" != 0 ] && has f4 '127.0.0.1:1' && nopanic f4 || fail "F4: API unreachable"
ok "F4 Kubernetes API unreachable: exit $(code f4), names the server"

# F5-F7: the shipped ClusterRole, bound to a ServiceAccount, and two weakened copies.
k wait --for=delete "namespace/$NS" --timeout=120s > /dev/null 2>&1 || true # a previous run's, still terminating
k create namespace "$NS" > /dev/null
server=$(k config view --raw --minify -o jsonpath='{.clusters[0].cluster.server}')
ca=$(k config view --raw --minify -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')
identity() { # identity NAME [RESOURCE-TO-DROP]: ClusterRole from deploy/rbac, bound to SA NAME
	name=$1 drop=${2:-}
	python3 -I - "$name" "$drop" "$NS" > "$OUT/rbac-$name.yaml" <<'EOF'
import re, sys
name, drop, ns = sys.argv[1:4]
src = open("deploy/rbac/readonly-clusterrole.yaml").read().split("\n---\n")[0]
src = src.replace("name: trikor-readonly", "name: trikor-faults-" + name)
src = src.replace("labels:\n    app.kubernetes.io/name: trikor", "labels:\n    app.kubernetes.io/name: trikor\n    trikor-faults: \"1\"")
if drop == "pods":
    src = src.replace("resources: [pods, nodes, namespaces]", "resources: [nodes, namespaces]")
elif drop:
    src = re.sub(r"  - apiGroups: \[policy\]\n    resources: \[poddisruptionbudgets\]\n    verbs: \[get, list, watch\]\n", "", src)
print(src)
print("---")
print(f"""apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: trikor-faults-{name}
  labels:
    trikor-faults: "1"
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: trikor-faults-{name}
subjects:
  - kind: ServiceAccount
    name: {name}
    namespace: {ns}""")
EOF
	k apply -f "$OUT/rbac-$name.yaml" > /dev/null
	k -n "$NS" create serviceaccount "$name" > /dev/null
	token=$(k -n "$NS" create token "$name" --duration 1h)
	cat > "$OUT/kc-$name" <<EOF
apiVersion: v1
kind: Config
clusters: [{name: lab, cluster: {server: $server, certificate-authority-data: $ca}}]
users: [{name: $name, user: {token: $token}}]
contexts: [{name: kind-gitsize, context: {cluster: lab, user: $name}}]
current-context: kind-gitsize
EOF
	chmod 600 "$OUT/kc-$name"
}
identity full
identity nopdb pdb
identity nopods pods
sleep 2 # RBAC propagation
sa() { name=$1; shift; run "f-$name" recommend --context kind-gitsize --kubeconfig "$OUT/kc-$name" -n boutique --window "$WINDOW" --prometheus "$PROM" -o json-v1 --confidence low --min-saving 0 "$@"; }
assumptions() { python3 -I -c 'import json,sys; d=json.load(open(sys.argv[1])); r=d["savings"]["reclaimable_infrastructure"]; print("available" if r.get("available") else "unavailable:"+str(r.get("reason",""))); [print(a) for a in r.get("assumptions",[])]' "$OUT/f-$1.txt"; }

sa full
[ "$(code f-full)" = 0 ] && ! has f-full 'forbidden' && nopanic f-full || fail "F5: the shipped RBAC is not enough (see f-full.txt)"
assumptions full > "$OUT/f-full.assumptions"
grep -q '^available' "$OUT/f-full.assumptions" && ! grep -q 'could not be read' "$OUT/f-full.assumptions" || fail "F5: node estimate incomplete with the shipped RBAC"
ok "F5 shipped read-only RBAC: recommend works, no permission gap, node estimate available"

sa nopdb
assumptions nopdb > "$OUT/f-nopdb.assumptions"
[ "$(code f-nopdb)" = 0 ] && grep -q 'PodDisruptionBudgets could not be read' "$OUT/f-nopdb.assumptions" || fail "F6: missing PDB permission not reported"
ok "F6 RBAC without PDBs: runs, says PodDisruptionBudgets could not be read"

sa nopods
[ "$(code f-nopods)" != 0 ] && has f-nopods 'pods' && nopanic f-nopods \
	|| { assumptions nopods > "$OUT/f-nopods.assumptions"; [ "$(code f-nopods)" = 0 ] && grep -q '^unavailable' "$OUT/f-nopods.assumptions"; } \
	|| fail "F7: missing pods permission not handled"
ok "F7 RBAC without pods: $( [ "$(code f-nopods)" = 0 ] && echo 'runs, node estimate unavailable' || echo "refused clearly (exit $(code f-nopods))")"

# F8: SIGINT at random points of a pr dry run: 0 (finished) or 130 (interrupted), never a panic,
# no temp directory left, the lab repo untouched. Job control on (set -m): without it bash starts
# background jobs with SIGINT ignored, and the signal never reaches trikor, as Ctrl-C would.
mark="$OUT/mark"; touch "$mark"
set -m
interrupted=0
for i in $(seq 1 12); do
	delay=$(python3 -I -c "import random; print(round(random.uniform(0.02, 0.25), 2))")
	set +e
	"$G" pr "${base[@]}" --prometheus "$PROM" --repo "$REPO" --confidence low --min-saving 0 > "$OUT/f8-$i.txt" 2>&1 &
	pid=$!
	sleep "$delay"; kill -INT "$pid" 2>/dev/null; wait "$pid"; c=$?
	set -e
	{ [ "$c" = 0 ] || [ "$c" = 130 ]; } && ! grep -q 'panic:' "$OUT/f8-$i.txt" || fail "F8: exit $c after SIGINT at ${delay}s (f8-$i.txt)"
	if [ "$c" = 130 ]; then
		grep -q '^error: interrupted' "$OUT/f8-$i.txt" || fail "F8: exit 130 without the interrupted message (f8-$i.txt)"
		interrupted=$((interrupted + 1))
	fi
done
set +m
[ "$interrupted" -ge 4 ] || fail "F8: only $interrupted of 12 runs were interrupted: the test did not exercise Ctrl-C"
left=$(find "${TMPDIR:-/tmp}" -maxdepth 1 -name 'trikor-*' -newer "$mark" ! -name 'trikor-faults.*' | wc -l | tr -d ' ')
[ "$left" = 0 ] || fail "F8: $left temp dir(s) left behind"
[ -z "$(git -C "$REPO" status --porcelain)" ] || fail "F8: the lab repo was modified"
ok "F8 12 random Ctrl-Cs during pr ($interrupted interrupted): exits 0/130, no panic, no temp dirs, repo untouched"

# F9 and F10: a proxy in front of the lab Prometheus. drop-throttle answers the throttling
# metrics with nothing, as when a collector's allowlist drops them; every request is logged.
cat > "$OUT/proxyprom.py" <<'EOF'
import http.server, json, sys, urllib.parse, urllib.request
port, upstream, mode, log = int(sys.argv[1]), sys.argv[2], sys.argv[3], sys.argv[4]
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        q = urllib.parse.parse_qs(body.decode()).get("query", [""])[0]
        with open(log, "a") as f:
            f.write(json.dumps({"query": q, "org": self.headers.get("X-Scope-OrgID"), "auth": self.headers.get("Authorization")}) + "\n")
        if mode == "drop-throttle" and "container_cpu_cfs" in q:
            out = b'{"status":"success","data":{"resultType":"vector","result":[]}}'
        else:
            req = urllib.request.Request(upstream + self.path, data=body, headers={"Content-Type": "application/x-www-form-urlencoded"})
            out = urllib.request.urlopen(req, timeout=60).read()
        self.send_response(200); self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(out))); self.end_headers(); self.wfile.write(out)
class S(http.server.ThreadingHTTPServer):
    request_queue_size = 128
    def handle_error(self, *a): pass
S(("127.0.0.1", port), H).serve_forever()
EOF
python3 -I "$OUT/proxyprom.py" 19095 "$PROM" drop-throttle "$OUT/f9.log" & SRV=$!; disown "$SRV"
sleep 1
run f9 recommend "${base[@]}" --prometheus http://127.0.0.1:19095 -o json-v1 --confidence low --min-saving 0
kill "$SRV"; SRV=
python3 -I - "$OUT/f9.txt" > "$OUT/f9.check" <<'EOF' || fail "F9: throttling metrics dropped (f9.check)"
import json, sys
d = json.load(open(sys.argv[1]))
gaps = d["assumptions"]["metric_gaps"]
assert any("no CPU throttling metrics" in g for g in gaps), gaps
cut = [r["workload"]["name"] for r in d["recommendations"] for c in r["containers"]
       if c["proposed"]["cpu_request_millicores"] < c["current"]["cpu_request_millicores"]]
assert not cut, "CPU reduced without throttling data: %s" % cut
print(len(d["recommendations"]))
EOF
[ "$(code f9)" = 0 ] || fail "F9: exit $(code f9)"
# Control: the same run with every metric must cut CPU somewhere, or F9 proves nothing.
run f9c recommend "${base[@]}" --prometheus "$PROM" -o json-v1 --confidence low --min-saving 0
cuts=$(python3 -I -c 'import json,sys; d=json.load(open(sys.argv[1])); print(sum(1 for r in d["recommendations"] for c in r["containers"] if c["proposed"]["cpu_request_millicores"] < c["current"]["cpu_request_millicores"]))' "$OUT/f9c.txt")
[ "$cuts" -gt 0 ] || fail "F9 control: no CPU cut even with every metric (f9c.txt): the check would pass vacuously"
ok "F9 throttling metrics dropped: said in metric_gaps, no CPU request reduced (control with every metric: $cuts CPU cut(s))"

printf 'kube:\n  allowedContexts: [kind-gitsize]\nprometheus:\n  selector: namespace!="trikor-none"\n  tenant: lab-tenant\n' > "$OUT/f10.yaml"
python3 -I "$OUT/proxyprom.py" 19096 "$PROM" pass "$OUT/f10.log" & SRV=$!; disown "$SRV"
sleep 1
set +e
TRIKOR_PROMETHEUS_TOKEN=lab-token "$G" recommend --config "$OUT/f10.yaml" "${base[@]}" --prometheus http://127.0.0.1:19096 > "$OUT/f10.txt" 2>&1
echo $? > "$OUT/f10.code"
set -e
kill "$SRV"; SRV=
[ "$(code f10)" = 0 ] || fail "F10: exit $(code f10) (f10.txt)"
python3 -I - "$OUT/f10.log" <<'EOF' || fail "F10: headers or selector missing (f10.log)"
import json, sys
reqs = [json.loads(l) for l in open(sys.argv[1])]
assert reqs, "no requests"
for r in reqs:
    assert r["org"] == "lab-tenant" and r["auth"] == "Bearer lab-token", r
    assert 'namespace!="trikor-none"' in r["query"], r["query"]
EOF
ok "F10 tenant, token and prometheus.selector on every query ($(wc -l < "$OUT/f10.log" | tr -d ' ') requests)"

echo "e2e-faults: $pass checks passed (outputs in $OUT)"

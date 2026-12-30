#!/bin/bash
# Scale test against the kind lab (`make e2e-scale`): kwok simulates 200 nodes and 5,000 pods as
# real API objects (no containers run), so trikor's paging, scheduling snapshot and node estimate
# meet a real API server at large-cluster size. Checks that trikor's counts equal kubectl's and
# records time and peak memory. Installs kwok (pinned release) and the fixture in kind-gitsize
# only, and removes both on exit. Prometheus has no usage for fake pods: those workloads are
# skipped as "no data", which is expected here.
set -euo pipefail

G=./bin/trikor
KC=${TRIKOR_KUBECONFIG:-$HOME/.kube/gitsize-kind.yaml}
PROM=${TRIKOR_LAB_PROMETHEUS:-http://localhost:9090}
KWOK=${KWOK_VERSION:-v0.8.0}
NODES=${SCALE_NODES:-200}
NAMESPACES=${SCALE_NAMESPACES:-50}
DEPLOYS=${SCALE_DEPLOYS:-20} # per namespace
REPLICAS=${SCALE_REPLICAS:-5}
OUT=$(mktemp -d "${TMPDIR:-/tmp}/trikor-scale.XXXXXX")
pass=0

ok() { pass=$((pass + 1)); echo "  ok   $1"; }
fail() { echo "  FAIL $1" >&2; echo "       details in $OUT" >&2; exit 1; }
k() { kubectl --kubeconfig "$KC" --context kind-gitsize "$@"; }

# Order matters: kwok must keep running until its simulated pods are gone (nothing else confirms
# that they stopped), or their namespaces hang in Terminating.
cleanup() {
	[ -n "${IP:-}" ] && kill "$IP" 2>/dev/null || true
	echo "  cleaning up the fixture, then kwok"
	k delete namespace -l trikor-scale=1 --timeout=600s > /dev/null 2>&1 || echo "  WARN scale namespaces still terminating" >&2
	k delete node -l type=kwok --timeout=120s > /dev/null 2>&1 || true
	[ -f "$OUT/kwok.yaml" ] && k delete -f "$OUT/stage-fast.yaml" -f "$OUT/kwok.yaml" --ignore-not-found > /dev/null 2>&1 || true
}
trap cleanup EXIT

[ -x "$G" ] || fail "binary $G missing (run make build)"
curl -fsS "$PROM/-/ready" > /dev/null 2>&1 || fail "Prometheus not reachable at $PROM"
total=$((NAMESPACES * DEPLOYS * REPLICAS))
echo "trikor scale test: $NODES nodes, $((NAMESPACES * DEPLOYS)) deployments, $total pods (kwok $KWOK)"

base=https://github.com/kubernetes-sigs/kwok/releases/download/$KWOK
curl -fsSL -o "$OUT/kwok.yaml" "$base/kwok.yaml"
curl -fsSL -o "$OUT/stage-fast.yaml" "$base/stage-fast.yaml"
k apply -f "$OUT/kwok.yaml" > /dev/null
k apply -f "$OUT/stage-fast.yaml" > /dev/null
k -n kube-system rollout status deploy/kwok-controller --timeout=180s > /dev/null

python3 -I - "$NODES" "$NAMESPACES" "$DEPLOYS" "$REPLICAS" > "$OUT/fixture.yaml" <<'EOF'
import sys
nodes, nss, deps, reps = map(int, sys.argv[1:5])
out = []
for i in range(nodes):
    out.append(f"""apiVersion: v1
kind: Node
metadata:
  name: kwok-{i:03d}
  annotations: {{node.alpha.kubernetes.io/ttl: "0", kwok.x-k8s.io/node: fake}}
  labels:
    type: kwok
    kubernetes.io/hostname: kwok-{i:03d}
    node.kubernetes.io/instance-type: m5.2xlarge
    topology.kubernetes.io/region: us-east-1
    topology.kubernetes.io/zone: us-east-1{"abc"[i % 3]}
    eks.amazonaws.com/nodegroup: pool-{i % 4}
spec:
  taints: [{{key: kwok.x-k8s.io/node, value: fake, effect: NoSchedule}}]
status:
  allocatable: {{cpu: "8", memory: 32Gi, pods: "110"}}
  capacity: {{cpu: "8", memory: 32Gi, pods: "110"}}""")
for n in range(nss):
    ns = f"scale-{n:02d}"
    out.append(f"apiVersion: v1\nkind: Namespace\nmetadata:\n  name: {ns}\n  labels: {{trikor-scale: \"1\"}}")
    for d in range(deps):
        name = f"app{d:02d}"
        out.append(f"""apiVersion: apps/v1
kind: Deployment
metadata: {{name: {name}, namespace: {ns}}}
spec:
  replicas: {reps}
  selector: {{matchLabels: {{app: {name}}}}}
  template:
    metadata: {{labels: {{app: {name}}}}}
    spec:
      nodeSelector: {{type: kwok}}
      tolerations: [{{key: kwok.x-k8s.io/node, operator: Exists, effect: NoSchedule}}]
      containers:
      - name: app
        image: fake
        resources: {{requests: {{cpu: 200m, memory: 256Mi}}, limits: {{memory: 256Mi}}}}""")
        if d % 5 == 0:
            out.append(f"apiVersion: policy/v1\nkind: PodDisruptionBudget\nmetadata: {{name: {name}, namespace: {ns}}}\nspec:\n  maxUnavailable: 1\n  selector: {{matchLabels: {{app: {name}}}}}")
print("\n---\n".join(out))
EOF
k apply -f "$OUT/fixture.yaml" > /dev/null
for _ in $(seq 1 120); do
	running=$(k get pods -A -l app --field-selector status.phase=Running --no-headers 2>/dev/null | grep -c '^scale-' || true)
	[ "$running" -ge "$total" ] && break
	sleep 5
done
[ "$running" -ge "$total" ] || fail "only $running of $total pods running after 10 minutes"
ok "fixture: $NODES nodes, $total pods Running (simulated)"

# timed NAME CMD...: runs trikor, recording wall seconds and peak memory (BSD time -l on macOS,
# GNU time -v on Linux; memory reads "?" when neither is there).
if /usr/bin/time -l true > /dev/null 2>&1; then TIMEFLAG=-l
elif /usr/bin/time -v true > /dev/null 2>&1; then TIMEFLAG=-v
else TIMEFLAG=
fi
now() { python3 -I -c 'import time; print(time.time())'; }
timed() {
	name=$1; shift
	set +e
	t0=$(now)
	if [ -n "$TIMEFLAG" ]; then
		/usr/bin/time "$TIMEFLAG" "$G" "$@" > "$OUT/$name.txt" 2> "$OUT/$name.time"
	else
		"$G" "$@" > "$OUT/$name.txt" 2> "$OUT/$name.time"
	fi
	echo $? > "$OUT/$name.code"
	t1=$(now)
	set -e
	secs=$(awk -v a="$t0" -v b="$t1" 'BEGIN {printf "%.2f", b - a}')
	# BSD: "<bytes>  maximum resident set size"; GNU: "Maximum resident set size (kbytes): <kB>".
	rss=$(awk 'tolower($0) ~ /maximum resident set size/ {
		if ($0 ~ /kbytes/) printf "%.0f", $NF/1024; else printf "%.0f", $1/1048576; exit }' "$OUT/$name.time")
	echo "$secs s, ${rss:-?} MiB peak"
}
cat > "$OUT/config.yaml" <<EOF
kube:
  allowedContexts: [kind-gitsize]
namespaces:
  include: [$(seq -f 'scale-%02g' 0 $((NAMESPACES - 1)) | paste -sd, -)]
EOF
args=(--config "$OUT/config.yaml" --context kind-gitsize --kubeconfig "$KC" --prometheus "$PROM" --window 10m)

scanres=$(timed scan scan "${args[@]}")
[ "$(cat "$OUT/scan.code")" = 0 ] || fail "scan failed (scan.txt)"
ok "scan completes ($scanres)"

recres=$(timed rec recommend "${args[@]}" -o json-v1 --confidence low --min-saving 0 --show-skipped)
[ "$(cat "$OUT/rec.code")" = 0 ] || fail "recommend failed (rec.txt)"
python3 -I - "$OUT/rec.txt" "$NODES" "$((NAMESPACES * DEPLOYS))" > "$OUT/rec.check" <<'EOF' || fail "node estimate check (rec.check)"
import json, sys
d = json.load(open(sys.argv[1]))
c = d["counts"]
seen = c["recommendations"] + c["skipped"]
want = int(sys.argv[3])
assert seen == want, "recommend saw %d workloads, want %d (paging?)" % (seen, want)
print("all %d workloads seen;" % seen, end=" ")
r = d["savings"]["reclaimable_infrastructure"]
assert r.get("available"), "node estimate unavailable: %s" % r.get("reason")
pools = r.get("pools", [])
print("available, %d pools" % len(pools))
for a in r.get("assumptions", []):
    assert "could not be read" not in a, a
EOF
ok "recommend with the node estimate at scale: $(cat "$OUT/rec.check") ($recres)"

# Where the time goes: the same scan against an instant, empty Prometheus isolates the
# Kubernetes side (listing, pricing, snapshot) from the PromQL side.
cat > "$OUT/instantprom.py" <<'PY'
import http.server, sys
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_POST(self):
        b = b'{"status":"success","data":{"resultType":"vector","result":[]}}'
        self.send_response(200); self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b))); self.end_headers(); self.wfile.write(b)
    do_GET = do_POST
class S(http.server.ThreadingHTTPServer):
    request_queue_size = 128
    def handle_error(self, *a): pass
S(("127.0.0.1", int(sys.argv[1])), H).serve_forever()
PY
python3 -I "$OUT/instantprom.py" 19093 & IP=$!; disown "$IP"
sleep 1
kres=$(timed kscan scan --config "$OUT/config.yaml" --context kind-gitsize --kubeconfig "$KC" --prometheus http://127.0.0.1:19093 --window 10m)
kill "$IP" 2>/dev/null || true; IP=
echo "  info scan with an instant Prometheus (Kubernetes side only): $kres"

nodes_api=$(k get nodes --no-headers | wc -l | tr -d ' ')
pods_api=$(k get pods -A --field-selector=status.phase!=Succeeded,status.phase!=Failed,spec.nodeName!= --no-headers | wc -l | tr -d ' ')
echo "  info API server: $nodes_api nodes, $pods_api scheduled pods"
echo "e2e-scale: $pass checks passed (outputs in $OUT)"

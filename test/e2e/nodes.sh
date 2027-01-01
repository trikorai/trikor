#!/bin/bash
# Node-estimate fail-closed test against the kind lab (`make e2e-nodes`). kwok simulates five
# nodes in one pool, each running one small Deployment pod (no containers run):
#
#   kwok-dest   nothing: the room the other pods could move to
#   kwok-plain  a CPU/memory pod: may move, so the node is freeable
#   kwok-gpu    a pod requesting nvidia.com/gpu: no GPU is modeled on the destination
#   kwok-port   a pod with a host port
#   kwok-pv     a pod whose PersistentVolume is pinned to that node (local volume)
#
# trikor must count kwok-dest and kwok-plain as freeable today and keep the other three, naming
# what it does not simulate. OLD=path/to/trikor runs an older binary on the same fixture for
# comparison. Installs kwok and the fixture in kind-gitsize only, and removes both on exit.
set -euo pipefail

G=./bin/trikor
KC=${TRIKOR_KUBECONFIG:-$HOME/.kube/gitsize-kind.yaml}
PROM=${TRIKOR_LAB_PROMETHEUS:-http://localhost:9090}
KWOK=${KWOK_VERSION:-v0.8.0}
NS=trikor-nodes-e2e
OUT=$(mktemp -d "${TMPDIR:-/tmp}/trikor-nodes.XXXXXX")
pass=0

ok() { pass=$((pass + 1)); echo "  ok   $1"; }
fail() { echo "  FAIL $1" >&2; echo "       details in $OUT" >&2; exit 1; }
k() { kubectl --kubeconfig "$KC" --context kind-gitsize "$@"; }

# kwok must keep running until its simulated pods are gone, or the namespace hangs in Terminating.
cleanup() {
	echo "  cleaning up the fixture, then kwok"
	k delete namespace "$NS" --ignore-not-found --timeout=300s > /dev/null 2>&1 || echo "  WARN $NS still terminating" >&2
	k delete pv trikor-nodes-e2e-local --ignore-not-found > /dev/null 2>&1 || true
	k delete node -l trikor-nodes-e2e=1 --timeout=120s > /dev/null 2>&1 || true
	[ -f "$OUT/kwok.yaml" ] && k delete -f "$OUT/stage-fast.yaml" -f "$OUT/kwok.yaml" --ignore-not-found > /dev/null 2>&1 || true
}
trap cleanup EXIT

[ -x "$G" ] || fail "binary $G missing (run make build)"
curl -fsS "$PROM/-/ready" > /dev/null 2>&1 || fail "Prometheus not reachable at $PROM"
echo "trikor node-estimate fail-closed test (kwok $KWOK)"

base=https://github.com/kubernetes-sigs/kwok/releases/download/$KWOK
curl -fsSL -o "$OUT/kwok.yaml" "$base/kwok.yaml"
curl -fsSL -o "$OUT/stage-fast.yaml" "$base/stage-fast.yaml"
k apply -f "$OUT/kwok.yaml" > /dev/null
k apply -f "$OUT/stage-fast.yaml" > /dev/null
k -n kube-system rollout status deploy/kwok-controller --timeout=180s > /dev/null

python3 -I - "$NS" > "$OUT/fixture.yaml" <<'EOF'
import sys
ns = sys.argv[1]
out = []
def node(name, extra=""):
    out.append(f"""apiVersion: v1
kind: Node
metadata:
  name: {name}
  annotations: {{node.alpha.kubernetes.io/ttl: "0", kwok.x-k8s.io/node: fake}}
  labels: {{type: kwok, trikor-nodes-e2e: "1", kubernetes.io/hostname: {name}, eks.amazonaws.com/nodegroup: e2e-pool}}
spec:
  taints: [{{key: kwok.x-k8s.io/node, value: fake, effect: NoSchedule}}]
status:
  allocatable: {{cpu: "4", memory: 16Gi, pods: "110"{extra}}}
  capacity: {{cpu: "4", memory: 16Gi, pods: "110"{extra}}}""")
for n in ["kwok-dest", "kwok-plain", "kwok-port", "kwok-pv"]:
    node(n)
node("kwok-gpu", ', nvidia.com/gpu: "1"')
out.append(f"apiVersion: v1\nkind: Namespace\nmetadata:\n  name: {ns}")
def deploy(name, on, resources="", ports="", volumes=""):
    out.append(f"""apiVersion: apps/v1
kind: Deployment
metadata: {{name: {name}, namespace: {ns}}}
spec:
  replicas: 1
  selector: {{matchLabels: {{app: {name}}}}}
  template:
    metadata: {{labels: {{app: {name}}}}}
    spec:
      nodeName: {on}
      tolerations: [{{key: kwok.x-k8s.io/node, operator: Exists, effect: NoSchedule}}]
      containers:
      - name: app
        image: fake
        resources: {{requests: {{cpu: 200m, memory: 256Mi{resources}}}, limits: {{memory: 256Mi{resources}}}}}{ports}{volumes}""")
deploy("plain", "kwok-plain")
deploy("gpu", "kwok-gpu", resources=", nvidia.com/gpu: 1")
deploy("port", "kwok-port", ports="\n        ports: [{containerPort: 9100, hostPort: 9100}]")
deploy("pv", "kwok-pv", volumes="\n        volumeMounts: [{name: data, mountPath: /data}]\n      volumes: [{name: data, persistentVolumeClaim: {claimName: data}}]")
out.append(f"""apiVersion: v1
kind: PersistentVolume
metadata: {{name: trikor-nodes-e2e-local}}
spec:
  capacity: {{storage: 1Gi}}
  accessModes: [ReadWriteOnce]
  storageClassName: ""
  claimRef: {{namespace: {ns}, name: data}}
  local: {{path: /mnt/data}}
  nodeAffinity:
    required:
      nodeSelectorTerms: [{{matchExpressions: [{{key: kubernetes.io/hostname, operator: In, values: [kwok-pv]}}]}}]""")
out.append(f"""apiVersion: v1
kind: PersistentVolumeClaim
metadata: {{name: data, namespace: {ns}}}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ""
  volumeName: trikor-nodes-e2e-local
  resources: {{requests: {{storage: 1Gi}}}}""")
print("\n---\n".join(out))
EOF
k apply -f "$OUT/fixture.yaml" > /dev/null
for _ in $(seq 1 60); do
	running=$(k -n "$NS" get pods --field-selector status.phase=Running --no-headers 2>/dev/null | wc -l | tr -d ' ')
	bound=$(k -n "$NS" get pvc data -o jsonpath='{.status.phase}' 2>/dev/null || true)
	[ "$running" -ge 4 ] && [ "$bound" = Bound ] && break
	sleep 3
done
[ "$running" -ge 4 ] && [ "$bound" = Bound ] || fail "fixture not ready: $running of 4 pods running, claim $bound"
ok "fixture: 5 simulated nodes, 4 pods running, local volume bound"

cat > "$OUT/config.yaml" <<EOF
kube:
  allowedContexts: [kind-gitsize]
namespaces:
  include: [$NS]
EOF
# estimate BIN NAME: the e2e pool's freeable-today count and the assumptions, from json-v1.
estimate() {
	"$1" recommend --config "$OUT/config.yaml" --context kind-gitsize --kubeconfig "$KC" --prometheus "$PROM" \
		--window 10m -o json-v1 --confidence low --min-saving 0 --show-skipped > "$OUT/$2.json" 2> "$OUT/$2.err" || fail "$2: recommend failed ($2.err)"
	python3 -I - "$OUT/$2.json" > "$OUT/$2.txt" <<'EOF' || fail "$2: no estimate"
import json, sys
r = json.load(open(sys.argv[1]))["savings"]["reclaimable_infrastructure"]
assert r.get("available"), r.get("reason")
pool = [p for p in r.get("pools", []) if p["pool"] == "e2e-pool"]
assert pool, "no e2e-pool in %s" % [p["pool"] for p in r.get("pools", [])]
print(pool[0]["freeable_before"])
for a in r.get("assumptions", []):
    print(a)
EOF
}

estimate "$G" new
freeable=$(head -1 "$OUT/new.txt")
[ "$freeable" = 2 ] || fail "freeable today: $freeable, want 2 (kwok-dest, kwok-plain) (new.txt)"
ok "kwok-dest and kwok-plain freeable; the GPU, host-port and local-volume nodes kept"
grep -q '3 node(s) not considered: they run pods that need what the model does not simulate (host port, node-pinned volume, nvidia.com/gpu)' "$OUT/new.txt" \
	|| fail "assumptions do not name the three blockers (new.txt)"
ok "assumptions name them: host port, node-pinned volume, nvidia.com/gpu"

if [ -n "${OLD:-}" ]; then
	estimate "$OLD" old
	echo "  info $("$OLD" version | head -1) on the same fixture: $(head -1 "$OUT/old.txt") node(s) freeable today (this build: $freeable)"
fi
echo "e2e-nodes: $pass checks passed (outputs in $OUT)"

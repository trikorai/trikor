#!/bin/sh
# GitOps ownership matrix against the kind lab (`make e2e-matrix`): one dry-run `pr` per way a
# workload can be owned, all from the lab's GitHub repo (cloned to a temp dir; nothing pushed):
#
#   boutique      plain manifests                         found via search
#   besteffort    ArgoCD Application -> manifests in repo found via argocd (missingRequests: propose)
#   podinfo       ArgoCD Application -> remote Helm chart found via argocd (helm.pullRemoteCharts)
#   fluxpodinfo   Flux Kustomization -> HelmRelease (OCI) found via flux
#
# Each must: exit 0, have 0 failed groups, name the expected file and strategy, and change only
# resources lines. Needs the same lab and Prometheus as test/e2e/run.sh.
# Overrides: TRIKOR_KUBECONFIG, TRIKOR_LAB_PROMETHEUS, TRIKOR_LAB_WINDOW, TRIKOR_LAB_REMOTE.
set -eu

G=./bin/trikor
KC=${TRIKOR_KUBECONFIG:-$HOME/.kube/gitsize-kind.yaml}
PROM=${TRIKOR_LAB_PROMETHEUS:-http://localhost:9090}
WINDOW=${TRIKOR_LAB_WINDOW:-1h}
REMOTE=${TRIKOR_LAB_REMOTE:-https://github.com/trikorai/trikor-lab-gitops}
OUT=$(mktemp -d "${TMPDIR:-/tmp}/trikor-matrix.XXXXXX")
pass=0

ok() { pass=$((pass + 1)); echo "  ok   $1"; }
fail() { echo "  FAIL $1" >&2; echo "       details in $OUT" >&2; exit 1; }

[ -x "$G" ] || fail "binary $G missing (run make build)"
[ -f "$KC" ] || fail "lab kubeconfig $KC missing"
curl -fsS "$PROM/-/ready" > /dev/null 2>&1 || fail "Prometheus not reachable at $PROM"

cat > "$OUT/config.yaml" <<EOF
kube:
  allowedContexts: [kind-gitsize]
helm:
  pullRemoteCharts: true
policy:
  missingRequests: propose
EOF

# case NAMESPACE FILE FORMAT STRATEGY
case_() {
	ns=$1 file=$2 format=$3 strategy=$4
	log="$OUT/$ns.txt"
	"$G" pr --config "$OUT/config.yaml" --context kind-gitsize --kubeconfig "$KC" -n "$ns" \
		--prometheus "$PROM" --window "$WINDOW" --repo "$REMOTE" --confidence low --min-saving 0 \
		--body-dir "$OUT/bodies-$ns" > "$log" 2>&1 || fail "$ns: exit status (see $log)"
	grep -q ' 0 failed' "$log" || fail "$ns: a file group failed"
	grep -q 'dry run: nothing pushed' "$log" || fail "$ns: not a dry run"
	grep -q "file: $file ($format, found via $strategy)" "$log" || fail "$ns: not $file via $strategy"
	grep -q '^+ *\(cpu\|memory\): ' "$log" || fail "$ns: no resource change in the diff"
	if grep '^[-+] ' "$log" | grep -v '^[-+]  *\(cpu\|memory\|requests\|limits\|resources\):' | grep -q .; then
		fail "$ns: the diff touches lines other than resources"
	fi
	grep -q 'How these numbers were computed' "$OUT/bodies-$ns"/*.md || fail "$ns: PR body has no receipts"
	ok "$ns: $file via $strategy, resources only"
}

echo "trikor GitOps matrix (window $WINDOW, repo $REMOTE)"
case_ boutique boutique/manifests.yaml manifest search
case_ besteffort besteffort/worker.yaml manifest argocd
case_ podinfo apps/podinfo.yaml helm-values argocd
case_ fluxpodinfo fluxpodinfo/podinfo.yaml helm-values flux
echo "e2e-matrix: $pass checks passed (outputs in $OUT)"

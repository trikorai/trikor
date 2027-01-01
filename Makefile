BIN      := bin/trikor
PKG      := ./cmd/trikor
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT   ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE     ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS  := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

.PHONY: build test lint fmt tidy vuln check e2e e2e-matrix e2e-faults e2e-scale e2e-nodes corpus chart image dashboard clean release-snapshot

build:
	go build -ldflags "$(LDFLAGS)" -o $(BIN) $(PKG)

test:
	go test -race ./...

lint:
	golangci-lint run

fmt:
	golangci-lint fmt

tidy:
	go mod tidy

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

check: test lint

# Every command against the kind lab (kube-prometheus-stack + Online Boutique, lab repo
# ~/gitsize-lab-gitops, Prometheus port-forwarded). Read-only; `pr` is a dry run. See test/e2e/run.sh.
e2e: build
	sh test/e2e/run.sh

# GitOps ownership matrix (manifests, ArgoCD, ArgoCD remote chart, Flux OCI) against the lab.
e2e-matrix: build
	sh test/e2e/matrix.sh

# Fault injection against the lab: Prometheus down/500/hanging, API down, shipped RBAC and weaker
# copies (created in kind-gitsize only, deleted after), random Ctrl-C during pr.
e2e-faults: build
	bash test/e2e/faults.sh

# Scale: kwok simulates 200 nodes and 5,000 pods in the lab (removed after); paging, snapshot and
# node estimate against a real API server, with time and peak memory.
e2e-scale: build
	bash test/e2e/scale.sh

e2e-nodes: build
	bash test/e2e/nodes.sh

# Real-world GitOps corpus (docs/architecture.md §15): shallow-clones the public repos in
# test/corpus/repos.txt into test/corpus/repos/ (gitignored), then runs locator → patcher →
# validate on every workload with synthetic recommendations. Needs network, git, helm and
# kubectl (local `kubectl kustomize` only; no cluster). Writes test/corpus/results.md.
corpus:
	sh test/corpus/clone.sh
	go test -tags corpus -count=1 -timeout 60m -run TestCorpus ./test/corpus/
	@cat test/corpus/results.md

# Lint, render with defaults and with every option on, and check the generated .trikor.yaml
# with trikor's own strict config validation (unknown keys fail).
chart: build
	helm lint charts/trikor
	helm lint charts/trikor -f charts/trikor/ci/all-on-values.yaml
	helm template trikor charts/trikor >/dev/null
	@helm template trikor charts/trikor --show-only templates/networkpolicy.yaml 2>/dev/null | grep -q NetworkPolicy \
	  && { echo "networkPolicy must be off by default"; exit 1; } || true
	helm template trikor charts/trikor -f charts/trikor/ci/all-on-values.yaml --show-only templates/networkpolicy.yaml | grep -q 'kind: NetworkPolicy'
	@! helm template trikor charts/trikor --set serve.networkPolicy.enabled=true --set 'serve.networkPolicy.from=null' >/dev/null 2>&1 \
	  || { echo "an empty networkPolicy.from must be refused"; exit 1; }
	@for v in "" "-f charts/trikor/ci/all-on-values.yaml"; do \
	  helm template trikor charts/trikor $$v --show-only templates/configmap.yaml \
	    | sed -n '/\.trikor\.yaml: |/,$$ s/^    //p' > bin/chart-config.yaml && \
	  $(BIN) config validate --config bin/chart-config.yaml || exit 1; \
	done

# Regenerate the Grafana dashboard from hack/gen-dashboard.py (edit the script, not the JSON).
dashboard:
	python3 -I hack/gen-dashboard.py charts/trikor/dashboards/trikor.json

# Local image for the host platform (release CI builds linux/amd64 + linux/arm64 and pushes to GHCR).
IMAGE ?= trikor:dev
image:
	docker buildx build --load -t $(IMAGE) --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) .

# Local GoReleaser dry-run (no publish). Requires goreleaser installed.
release-snapshot:
	goreleaser release --snapshot --clean --skip=publish

clean:
	rm -rf bin dist

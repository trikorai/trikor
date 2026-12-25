BIN      := bin/trikor
PKG      := ./cmd/trikor
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT   ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE     ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS  := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

.PHONY: build test lint fmt tidy vuln check e2e corpus chart image clean release-snapshot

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

# Real-world GitOps corpus (docs/architecture.md §15): shallow-clones the public repos in
# test/corpus/repos.txt into test/corpus/repos/ (gitignored), then runs locator → patcher →
# validate on every workload with synthetic recommendations. Needs network, git, helm and
# kubectl (local `kubectl kustomize` only; no cluster). Writes test/corpus/results.md.
corpus:
	sh test/corpus/clone.sh
	go test -tags corpus -count=1 -timeout 60m -run TestCorpus ./test/corpus/
	@cat test/corpus/results.md

chart:
	helm lint charts/trikor
	helm template trikor charts/trikor >/dev/null

# Local image for the host platform (release CI builds linux/amd64 + linux/arm64 and pushes to GHCR).
IMAGE ?= trikor:dev
image:
	docker buildx build --load -t $(IMAGE) --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) .

# Local GoReleaser dry-run (no publish). Requires goreleaser installed.
release-snapshot:
	goreleaser release --snapshot --clean --skip=publish

clean:
	rm -rf bin dist

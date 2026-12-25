# Contributing to trikor

Issues and PRs are welcome. For anything bigger than a small fix, open an issue first so we can
agree on the approach.

## Ground rules

These keep trikor safe to point at production. PRs that break them can't be merged.

1. **trikor never writes to a cluster.** Its only write path is a Git PR.
2. **Numbers are deterministic.** Requests, limits and savings come only from `internal/recommender`;
   the LLM explainer may only rephrase numbers already in its input.
3. **Tests first.** No production code without a unit test. Recommender changes need a table-test
   case; patcher changes need a golden file in `test/golden/`.
4. **Minimal YAML diffs.** Patch with `kyaml`, keep comments, key order and formatting; never
   re-marshal a whole file.
5. **No new dependencies** without discussing why the standard library or an existing one isn't
   enough.
6. **Package boundaries.** `internal/domain` imports nothing internal; packages depend on interfaces;
   only `cmd/trikor/main.go` wires concrete types.

## Development

```bash
make build      # ./bin/trikor
make test       # go test -race ./...
make lint       # golangci-lint (put $(go env GOPATH)/bin on PATH)
make chart      # helm lint + render + validate the generated config
make image      # local container image
make e2e        # kind lab with kube-prometheus-stack + Online Boutique (slow)
```

Read the relevant section of [docs/architecture.md](docs/architecture.md) before you start, and run
`make test` and `make lint` before opening a PR. Commit messages: `area: what changed`, with the
why in the body.

## Reporting security issues

See [SECURITY.md](SECURITY.md). Please don't open public issues for vulnerabilities.

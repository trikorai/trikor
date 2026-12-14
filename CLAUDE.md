# gitsize

GitOps-native Kubernetes rightsizing CLI in Go. Scans a cluster + Prometheus, computes safe
resource values, and opens PRs against the exact Helm/Kustomize/manifest file that owns each
workload. Full design: `docs/architecture.md` — read the relevant section before starting a task.

## Commands

- `make build` — build `./bin/gitsize`
- `make test` — unit tests (`go test ./...`)
- `make lint` — `golangci-lint run`
- `make e2e` — kind + Online Boutique end-to-end (slow; run only when asked)
- `make corpus` — run locator/patcher against the real-world GitOps repo corpus

If a target doesn't exist yet, create it in the `Makefile` as part of the task.

## Hard rules

1. **Never write to a cluster.** The tool is read-only; its only write path is a Git PR.
   Use only the `kind-gitsize` kube context in code, tests, and commands. Refuse any other context.
2. **Numbers are deterministic.** Requests, limits, and savings come only from `internal/recommender`.
   The LLM (`internal/explain`) may only rephrase numbers already present in its input.
3. **Tests first.** No production code without a unit test. Recommender changes need a new
   table-test case. Patcher changes need a golden file in `test/golden/`.
4. **Package boundaries.** `internal/domain` imports nothing internal. Packages depend on
   interfaces, not each other's concrete types. Only `cmd/gitsize/main.go` wires concretes.
   Ask before changing any type in `internal/domain`.
5. **Minimal diffs in patched YAML.** Use `kyaml` (`sigs.k8s.io/kustomize/kyaml`); preserve
   comments, key order, and formatting. Never re-marshal a whole file.
6. **No new dependencies without asking.** State why the standard library or an existing dep
   isn't enough.
7. **No secrets.** Never commit tokens, kubeconfigs, or `.env` files. Read credentials from env vars.

## How to work

- One package or one feature per task. Don't touch unrelated files or refactor beyond the ask.
- Run `make test` and `make lint` before saying a task is done; report failures honestly.
- Keep functions small; return errors with context (`fmt.Errorf("locate %s: %w", ref, err)`),
  never `panic` in library code.
- Use `context.Context` as the first parameter for anything doing I/O.
- Concurrency: `errgroup` with a bounded limit; no unbounded goroutines.

## Learning mode

I'm learning Go while building this. When you introduce a Go idiom I may not know
(interfaces, embedding, generics, channels, `errgroup`, functional options, table tests),
add a 1–2 line explanation in your reply — not in code comments.

## Current phase

Weeks 1–10 product code is largely complete (scan → recommend → pr/report/mcp/explain, Flux/GitLab,
pricing, GPU report-only, release scaffolding). `make test` / `make lint` should be green.

**Next work is mostly blocked on the human / lab / domain decisions** — see unchecked items in
`docs/tasks.md`. Do not change `internal/domain` or add dependencies without asking. Do not start
live cluster/GitHub work unless the user asks and the lab is ready.

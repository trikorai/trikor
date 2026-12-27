# Security policy

trikor reads your cluster and your Prometheus, and can push branches to your Git host, so we treat
security reports as the highest priority.

## Reporting a vulnerability

Please **do not open a public issue**. Report privately through GitHub:
**Security → Report a vulnerability** on [trikorai/trikor](https://github.com/trikorai/trikor/security/advisories/new),
or email **trikorhq@gmail.com**.

Include what you found, how to reproduce it, and the version (`trikor version`). We aim to reply
within 3 working days and to ship a fix, or a clear mitigation, within 30 days of confirming it.
We will credit you in the release notes unless you prefer otherwise.

## Supported versions

Only the latest release gets security fixes while trikor is pre-1.0.

## What trikor is designed to guarantee

These are the properties we consider security bugs if broken:

- **Read-only cluster access.** trikor never creates, updates or deletes Kubernetes objects. Its
  ClusterRole (`deploy/rbac/`, `charts/trikor/templates/rbac.yaml`) is `get`/`list`/`watch` only and
  has no access to Secrets.
- **Explicit cluster choice.** trikor never uses the kubeconfig's current-context: the context comes
  from `--context` or `$TRIKOR_CONTEXT`, and any context not listed in `kube.allowedContexts` is refused. `in-cluster` (the pod's service account) also has
  to be listed.
- **Git is the only write path**, and only with `--create-pr` (or `prs.createPR=true` in the chart).
  Patches may change only `resources` fields; anything else fails validation and no PR is opened.
- **Writes stay inside the clone.** Every repository read and write goes through `os.Root`: a path
  or symlink that leads outside the checkout is refused, so a repository cannot make trikor touch
  other files on the machine.
- **No flag injection** from cluster-supplied values (release names, chart paths, values files)
  into `helm` or `git`.
- **Numbers are deterministic.** The optional LLM explainer only rephrases values the recommender
  computed, and never receives credentials.
- **No telemetry.** trikor contacts only your Kubernetes API, your Prometheus, your Git host and, if
  enabled, your LLM provider.
- **No other outbound network by default.** With `helm.pullRemoteCharts: true` (off by default),
  trikor also downloads the charts your ArgoCD Applications and Flux HelmReleases name, with `helm pull`, from `https://`
  or `oci://` repositories only, for an exact version only, and without credentials: `helm pull` gets
  only `PATH`, temp-dir, proxy and CA variables from your environment (no tokens, kubeconfig or
  plugins), and empty helm and Docker configs. The repository,
  chart name and version come from cluster objects or the GitOps repo, so they're validated before helm runs (no
  leading `-`, no paths, no ranges). The charts go to a temp directory removed when the command ends.

Tokens are read from environment variables (`GITHUB_TOKEN`, `GITLAB_TOKEN`, `ANTHROPIC_API_KEY`) and
are never written to disk, logs or PR bodies.

## Known issues in bundled tools

The container image bundles the upstream `helm` and `kubectl` binaries, which trikor runs. Trivy
reports HIGH findings in them that trikor cannot fix itself, because the newest upstream releases
(helm v3.22.2, kubectl v1.38.0) still contain them. trikor's own binary has none.

| CVE | Where | Reachable from trikor |
|---|---|---|
| CVE-2026-97048, CVE-2026-97049, CVE-2026-97053 | helm (Go 1.26.11 stdlib: header parsing DoS, HTTPS-proxy exposure) | Only during `helm pull`, which runs only with `helm.pullRemoteCharts: true` (off by default) |
| CVE-2026-78661 | helm (`golang.org/x/net/html`: DoS on crafted HTML) | No: trikor's use of helm parses no HTML |
| CVE-2026-97044 | helm and kubectl (`golang.org/x/net` idna: DoS on very long Unicode hostnames) | Low: the hostnames are your own chart repositories and Kubernetes API |

They are listed, with an expiry date, in `.trivyignore`, so the CI image scan stays strict for
everything else and fails again if upstream is still unpatched at the expiry. We will update the
image as soon as patched helm and kubectl releases ship. The CLI installed with Homebrew, `go
install` or the release archives does not include these binaries.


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
  or `oci://` repositories only, for an exact version only, and without credentials. The repository,
  chart name and version come from cluster objects or the GitOps repo, so they're validated before helm runs (no
  leading `-`, no paths, no ranges). The charts go to a temp directory removed when the command ends.

Tokens are read from environment variables (`GITHUB_TOKEN`, `GITLAB_TOKEN`, `ANTHROPIC_API_KEY`) and
are never written to disk, logs or PR bodies.

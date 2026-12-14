// Command gitsize is the CLI entry point. It is the only place that wires concrete implementations.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/gitsize/gitsize/internal/cli"
	"github.com/gitsize/gitsize/internal/collector/kube"
	"github.com/gitsize/gitsize/internal/collector/prom"
	"github.com/gitsize/gitsize/internal/explain"
	"github.com/gitsize/gitsize/internal/gitops"
	"github.com/gitsize/gitsize/internal/locator"
	"github.com/gitsize/gitsize/internal/locator/argocd"
	"github.com/gitsize/gitsize/internal/locator/flux"
	"github.com/gitsize/gitsize/internal/locator/helmlabels"
	"github.com/gitsize/gitsize/internal/locator/helmprobe"
	"github.com/gitsize/gitsize/internal/locator/search"
	"github.com/gitsize/gitsize/internal/patcher/helm"
	"github.com/gitsize/gitsize/internal/patcher/kustomize"
	"github.com/gitsize/gitsize/internal/patcher/manifest"
	"github.com/gitsize/gitsize/internal/prflow"
	"github.com/gitsize/gitsize/internal/pricing"
	"github.com/gitsize/gitsize/internal/provider/github"
	"github.com/gitsize/gitsize/internal/provider/gitlab"
	"github.com/gitsize/gitsize/internal/validate"
)

// Set via -ldflags "-X main.version=..." by the Makefile / GoReleaser.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	deps := cli.Deps{
		NewInventory: newInventory,
		NewMetrics:   newMetrics,
		Rates:        clusterRates,
		PR: cli.PRDeps{
			CloneRepo:  cloneRepo,
			NewLocator: newLocator,
			NewOpener:  newOpener,
			NewExplain: newExplain,
			Patchers:   []prflow.Patcher{manifest.Patcher{}, helm.Patcher{}, kustomize.Patcher{}},
			Validator:  validate.Validator{},
		},
	}
	root := cli.NewRootCommand(cli.BuildInfo{Version: version, Commit: commit, Date: date}, deps, os.Stdout)
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func newInventory(kubeconfigPath, kubeContext string, allowed []string) (cli.Inventory, error) {
	if len(allowed) == 0 {
		allowed = kube.DefaultAllowedContexts
	}
	client, err := kube.NewClient(kubeconfigPath, kubeContext, allowed)
	if err != nil {
		return nil, err
	}
	return kube.NewInventory(client, kubeContext), nil
}

func newMetrics(promURL string) cli.MetricsSource {
	return prom.NewSource(prom.NewClient(promURL, nil), nil)
}

// clusterRates adapts kube nodes to the pricing package (the two never import each other).
// Spot flags come from kube.Node, and the provider table is chosen per node by instance-type shape.
func clusterRates(nodes []kube.Node) (cpuCoreHour, memGiBHour float64, unknown []string, err error) {
	cat, err := pricing.DefaultCatalog()
	if err != nil {
		return 0, 0, nil, err
	}
	pn := make([]pricing.Node, 0, len(nodes))
	for _, n := range nodes {
		pn = append(pn, pricing.Node{InstanceType: n.InstanceType, CPUMilli: n.CPUMilli, MemBytes: n.MemBytes, Spot: n.Spot})
	}
	r, unknown := cat.Blend(pn)
	return r.CPUCoreHour, r.MemGiBHour, unknown, nil
}

func cloneRepo(ctx context.Context, src, token string) (cli.PRRepo, error) {
	return gitops.Clone(ctx, src, token)
}

// newLocator chains ArgoCD → Flux → Helm labels → repo search (docs/architecture.md §9).
func newLocator(_ context.Context, repoDir, repoURL, kubeconfig, kubeContext string, allowed []string) (prflow.Locator, error) {
	if len(allowed) == 0 {
		allowed = kube.DefaultAllowedContexts
	}
	helm := helmprobe.ExecRenderer{}
	chain := locator.Chain{}
	if repoURL != "" {
		dyn, err := kube.NewDynamicClient(kubeconfig, kubeContext, allowed)
		if err != nil {
			return nil, err
		}
		chain = append(chain,
			&argocd.Locator{Client: dyn, RepoDir: repoDir, RepoURL: repoURL, Helm: helm},
			&flux.Locator{Client: dyn, RepoDir: repoDir, RepoURL: repoURL, Helm: helm},
		)
	}
	return append(chain,
		&helmlabels.Locator{RepoDir: repoDir, RepoURL: repoURL, Helm: helm},
		search.Locator{RepoDir: repoDir},
	), nil
}

// newOpener picks the PR/MR client from config git.provider.
func newOpener(provider, remoteURL, token string) (prflow.OpenPR, error) {
	switch provider {
	case "gitlab":
		return newGitLabOpener(remoteURL, token)
	case "github", "":
		return newGitHubOpener(remoteURL, token)
	default:
		return nil, fmt.Errorf("unsupported git.provider %q", provider)
	}
}

func newGitHubOpener(remoteURL, token string) (prflow.OpenPR, error) {
	owner, repo, err := github.ParseRepo(remoteURL)
	if err != nil {
		return nil, err
	}
	c := &github.Client{Token: token}
	return func(ctx context.Context, head, base, title, body, marker string, labels []string) (string, error) {
		pr, err := c.OpenOrUpdate(ctx, github.Request{
			Owner: owner, Repo: repo, Head: head, Base: base,
			Title: title, Body: body, Marker: marker, Labels: labels,
		})
		if err != nil {
			return "", err
		}
		return pr.URL, nil
	}, nil
}

func newGitLabOpener(remoteURL, token string) (prflow.OpenPR, error) {
	namespace, repo, err := gitlab.ParseRepo(remoteURL)
	if err != nil {
		return nil, err
	}
	c := &gitlab.Client{Token: token}
	return func(ctx context.Context, head, base, title, body, marker string, labels []string) (string, error) {
		mr, err := c.OpenOrUpdate(ctx, gitlab.Request{
			Namespace: namespace, Repo: repo, Head: head, Base: base,
			Title: title, Body: body, Marker: marker, Labels: labels,
		})
		if err != nil {
			return "", err
		}
		return mr.URL, nil
	}, nil
}

func newExplain(model string, redact bool) (prflow.Explainer, error) {
	c, err := explain.NewClient(model)
	if err != nil {
		return nil, err
	}
	return &explain.Writer{Enabled: true, Redact: redact, Complete: c}, nil
}

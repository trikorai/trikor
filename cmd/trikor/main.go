// Command trikor is the CLI entry point. It is the only place that wires concrete implementations.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"

	"github.com/trikorai/trikor/internal/cli"
	"github.com/trikorai/trikor/internal/collector/kube"
	"github.com/trikorai/trikor/internal/collector/prom"
	"github.com/trikorai/trikor/internal/explain"
	"github.com/trikorai/trikor/internal/gitops"
	"github.com/trikorai/trikor/internal/locator"
	"github.com/trikorai/trikor/internal/locator/argocd"
	"github.com/trikorai/trikor/internal/locator/flux"
	"github.com/trikorai/trikor/internal/locator/helmlabels"
	"github.com/trikorai/trikor/internal/locator/helmprobe"
	"github.com/trikorai/trikor/internal/locator/search"
	"github.com/trikorai/trikor/internal/patcher/helm"
	"github.com/trikorai/trikor/internal/patcher/kustomize"
	"github.com/trikorai/trikor/internal/patcher/manifest"
	"github.com/trikorai/trikor/internal/prflow"
	"github.com/trikorai/trikor/internal/pricing"
	"github.com/trikorai/trikor/internal/provider/github"
	"github.com/trikorai/trikor/internal/provider/gitlab"
	"github.com/trikorai/trikor/internal/validate"
)

// Set via -ldflags "-X main.version=..." by the Makefile / GoReleaser.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	deps := cli.Deps{
		NewInventory:   newInventory,
		NewMetrics:     newMetrics,
		Rates:          clusterRates,
		PricingSource:  pricing.Source,
		PricingRegions: priceRegions,
		TableRegion:    tableRegion,
		InstanceRates:  instanceRates,
		GitChanges:     gitChanges,
		PR: cli.PRDeps{
			CloneRepo:    cloneRepo,
			NewLocator:   newLocator,
			NewOpener:    newOpener,
			NewExplain:   newExplain,
			Patchers:     []prflow.Patcher{manifest.Patcher{}, helm.Patcher{}, helm.InlinePatcher{}, kustomize.Patcher{}},
			Validator:    validate.Validator{HelmRender: helmRender, ChartPull: charts.pull},
			SourceOrigin: gitops.SourceOrigin,
		},
	}
	info := cli.WithModuleInfo(cli.BuildInfo{Version: version, Commit: commit, Date: date}, debug.ReadBuildInfo)
	root := cli.NewRootCommand(info, deps, os.Stdout)
	// Ctrl-C or SIGTERM cancels the run: git, helm and HTTP calls stop, and clean-ups run. After
	// the first signal the default returns, so a second Ctrl-C exits at once.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	err := cli.Execute(ctx, root)
	stop()
	charts.cleanup() // before os.Exit, which skips deferred calls
	if err != nil {
		e, ok := errors.AsType[*cli.ExitError](err)
		if !ok || !e.Quiet {
			fmt.Fprintln(os.Stderr, "error:", err)
		}
		if ok {
			os.Exit(e.Code)
		}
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
	dyn, err := kube.NewDynamicClient(kubeconfigPath, kubeContext, allowed)
	if err != nil {
		return nil, err
	}
	return kube.NewInventory(client, dyn, kubeContext), nil
}

func newMetrics(mc cli.MetricsConfig) cli.MetricsSource {
	client := prom.NewClientWith(mc.URL, nil, prom.ClientOptions{
		Tenant: mc.Tenant, BearerToken: mc.BearerToken, Username: mc.Username, Password: mc.Password,
	})
	return prom.NewSource(prom.WithSelector(client, mc.Selector), nil).WithQueryConcurrency(mc.QueryConcurrency)
}

// clusterRates adapts kube nodes to the pricing package (the two never import each other).
// Spot flags come from kube.Node, and the provider table is chosen per node by instance-type shape.
func clusterRates(nodes []kube.Node) (cpuCoreHour, memGiBHour float64, unknown []string, err error) {
	cat, err := pricing.DefaultCatalog()
	if err != nil {
		return 0, 0, nil, err
	}
	r, unknown := cat.Blend(pricingNodes(nodes))
	return r.CPUCoreHour, r.MemGiBHour, unknown, nil
}

func pricingNodes(nodes []kube.Node) []pricing.Node {
	pn := make([]pricing.Node, 0, len(nodes))
	for _, n := range nodes {
		pn = append(pn, pricing.Node{InstanceType: n.InstanceType, CPUMilli: n.CPUMilli, MemBytes: n.MemBytes, Spot: n.Spot, Region: n.Region})
	}
	return pn
}

// priceRegions says which region's list prices priced nodes (the tables hold one region each).
func priceRegions(nodes []kube.Node) []string {
	cat, err := pricing.DefaultCatalog()
	if err != nil {
		return nil // clusterRates reports the same error
	}
	return cat.RegionNotes(pricingNodes(nodes))
}

// tableRegion names the embedded table an instance type is priced from.
func tableRegion(instanceType string) string {
	cat, err := pricing.DefaultCatalog()
	if err != nil {
		return ""
	}
	return cat.TableRegion(instanceType)
}

func cloneRepo(ctx context.Context, src, token string) (cli.PRRepo, error) {
	return gitops.Clone(ctx, src, token)
}

// newLocator chains ArgoCD → Flux → Helm labels → repo search (docs/architecture.md §9).
// pullCharts (config helm.pullRemoteCharts) lets the ArgoCD locator download remote charts.
func newLocator(_ context.Context, repoDir, repoURL, kubeconfig, kubeContext string, allowed []string, pullCharts bool) (prflow.Locator, error) {
	if len(allowed) == 0 {
		allowed = kube.DefaultAllowedContexts
	}
	helm := helmprobe.ExecRenderer{Trees: &helmprobe.TreeCache{}} // one clone: check each chart once
	idx := search.NewIndex(repoDir)                               // one walk of this clone, shared by every locator
	chain := locator.Chain{}
	if repoURL != "" {
		dyn, err := kube.NewDynamicClient(kubeconfig, kubeContext, allowed)
		if err != nil {
			return nil, err
		}
		argo := &argocd.Locator{Client: dyn, RepoDir: repoDir, RepoURL: repoURL, Helm: helm, Search: idx}
		if pullCharts {
			p, err := charts.puller()
			if err != nil {
				return nil, err
			}
			argo.Pull = p // only set when enabled: a nil interface means "off"
		}
		fl := &flux.Locator{Client: dyn, RepoDir: repoDir, RepoURL: repoURL, Helm: helm, Search: idx}
		if argo.Pull != nil {
			fl.Pull = argo.Pull // same helm.pullRemoteCharts switch and cache
		}
		chain = append(chain, argo, fl)
	}
	return append(chain,
		&helmlabels.Locator{RepoDir: repoDir, RepoURL: repoURL, Helm: helm},
		search.Locator{RepoDir: repoDir, Index: idx},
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

// instanceRates prices one instance type from the embedded tables, for `trikor check`.
// "" (or an unknown type) gives the GCP default family; known reports whether the type was found.
func instanceRates(instanceType string) (cpuCoreHour, memGiBHour float64, known bool) {
	cat, err := pricing.DefaultCatalog()
	if err != nil {
		return 0, 0, false
	}
	r, unknown := cat.Blend([]pricing.Node{{InstanceType: instanceType, CPUMilli: 1000, MemBytes: 1 << 30}})
	return r.CPUCoreHour, r.MemGiBHour, instanceType != "" && len(unknown) == 0
}

// gitChanges adapts gitops.ChangedSince (read-only) to the CLI.
func gitChanges(ctx context.Context, dir, ref string, paths []string) (cli.GitChanges, error) {
	c, err := gitops.ChangedSince(ctx, dir, ref, paths)
	if err != nil {
		return cli.GitChanges{}, err
	}
	return cli.GitChanges{MergeBase: c.MergeBase, Paths: c.Paths, Base: c.Base}, nil
}

// helmRender renders a chart for validation with the same guarded `helm template` as probing,
// in the release namespace.
func helmRender(ctx context.Context, release, namespace, chartDir string, valueFiles []string) ([]byte, error) {
	return helmprobe.ExecRenderer{}.RenderIn(ctx, release, namespace, chartDir, valueFiles, nil)
}

// charts is the process's remote-chart cache. It exists only once a command enables
// helm.pullRemoteCharts, is shared by the locator and the validator (one pull per chart
// version), and its temp directory is removed when main returns.
var charts chartCache

type chartCache struct {
	mu sync.Mutex
	p  *helmprobe.ExecPuller
}

func (c *chartCache) puller() (*helmprobe.ExecPuller, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.p == nil {
		dir, err := os.MkdirTemp("", "trikor-charts-*")
		if err != nil {
			return nil, fmt.Errorf("chart cache: %w", err)
		}
		c.p = &helmprobe.ExecPuller{CacheDir: dir}
	}
	return c.p, nil
}

// pull is the validator's ChartPull. It never enables pulling by itself.
func (c *chartCache) pull(ctx context.Context, repoURL, name, version string) (string, error) {
	c.mu.Lock()
	p := c.p
	c.mu.Unlock()
	if p == nil {
		return "", errors.New("remote charts are not enabled (helm.pullRemoteCharts is off)")
	}
	return p.Pull(ctx, repoURL, name, version)
}

func (c *chartCache) cleanup() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.p != nil {
		_ = os.RemoveAll(c.p.CacheDir)
		c.p = nil
	}
}

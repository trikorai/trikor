package kube

import (
	"fmt"
	"slices"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// DefaultAllowedContexts is the dev-phase allowlist (CLAUDE.md rule 1).
var DefaultAllowedContexts = []string{"kind-gitsize"}

// InClusterContext is the reserved context name for the pod's own service account. It works
// only when listed in the allowlist and passed explicitly, like any other context.
const InClusterContext = "in-cluster"

// inClusterConfig is a variable so tests can run outside a pod.
var inClusterConfig = rest.InClusterConfig

// CheckContext refuses an empty context (never fall back to the kubeconfig's
// current-context) and any context not in allowed.
func CheckContext(kubeContext string, allowed []string) error {
	if kubeContext == "" {
		return fmt.Errorf("kube context is required: pass --context or set TRIKOR_CONTEXT (current-context is never used)")
	}
	if !slices.Contains(allowed, kubeContext) {
		return fmt.Errorf("kube context %q is not allowed (allowed: %v)", kubeContext, allowed)
	}
	return nil
}

// Client-side rate limits. client-go's default (QPS 5, burst 10) throttles a large scan to a
// crawl: one list per kind per namespace is hundreds of calls. trikor only reads; kubectl uses
// similar limits, and the API server's priority and fairness still protects the cluster.
const (
	clientQPS   = 50
	clientBurst = 100
)

// restConfig loads an explicit, allowed context. kubeconfigPath may be empty to use the
// default loading rules ($KUBECONFIG, ~/.kube/config).
func restConfig(kubeconfigPath, kubeContext string, allowed []string) (*rest.Config, error) {
	if err := CheckContext(kubeContext, allowed); err != nil {
		return nil, err
	}
	if kubeContext == InClusterContext {
		return podConfig(kubeconfigPath)
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfigPath != "" {
		rules.ExplicitPath = kubeconfigPath
	}
	overrides := &clientcmd.ConfigOverrides{CurrentContext: kubeContext}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig context %s: %w", kubeContext, err)
	}
	cfg.UserAgent = "trikor (read-only)"
	cfg.QPS, cfg.Burst = clientQPS, clientBurst
	return cfg, nil
}

// podConfig uses the pod's service account. A --kubeconfig alongside it is refused, so it is
// never unclear which credentials trikor reads with.
func podConfig(kubeconfigPath string) (*rest.Config, error) {
	if kubeconfigPath != "" {
		return nil, fmt.Errorf("context %q uses the pod's service account; drop --kubeconfig %s", InClusterContext, kubeconfigPath)
	}
	cfg, err := inClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("context %q needs trikor running in a pod: %w", InClusterContext, err)
	}
	cfg.UserAgent = "trikor (read-only)"
	cfg.QPS, cfg.Burst = clientQPS, clientBurst
	return cfg, nil
}

// NewDynamicClient builds a dynamic client (for ArgoCD/Flux CRs) for an explicit, allowed context.
func NewDynamicClient(kubeconfigPath, kubeContext string, allowed []string) (dynamic.Interface, error) {
	cfg, err := restConfig(kubeconfigPath, kubeContext, allowed)
	if err != nil {
		return nil, err
	}
	dc, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create dynamic client for %s: %w", kubeContext, err)
	}
	return dc, nil
}

// NewClient builds a clientset for an explicit, allowed context.
func NewClient(kubeconfigPath, kubeContext string, allowed []string) (kubernetes.Interface, error) {
	restCfg, err := restConfig(kubeconfigPath, kubeContext, allowed)
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("create client for %s: %w", kubeContext, err)
	}
	return cs, nil
}

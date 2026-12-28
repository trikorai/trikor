package flux

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
)

// Every Flux object the locator lists must be granted by both shipped RBAC definitions; the
// remote-chart lookups (OCIRepository, HelmRepository) were missing and failed in-cluster.
func TestShippedRBACGrantsEveryFluxObject(t *testing.T) {
	for _, f := range []string{"../../../charts/trikor/templates/rbac.yaml", "../../../deploy/rbac/readonly-clusterrole.yaml"} {
		b, err := os.ReadFile(filepath.FromSlash(f))
		if err != nil {
			t.Fatal(err)
		}
		rules := string(b)
		for _, g := range []schema.GroupVersionResource{KustomizationGVR, HelmReleaseGVR, GitRepositoryGVR, OCIRepositoryGVR, HelmRepositoryGVR} {
			if !grants(rules, g.Group, g.Resource) {
				t.Errorf("%s does not grant list on %s.%s", f, g.Resource, g.Group)
			}
		}
	}
}

// grants reports a rule for apiGroup whose resources include resource and whose verbs include list.
func grants(rules, group, resource string) bool {
	for _, block := range strings.Split(rules, "- apiGroups:") {
		head, _, _ := strings.Cut(block, "\n")
		if !strings.Contains(head, group) {
			continue
		}
		lines := strings.Split(block, "\n")
		var res, verbs string
		for _, l := range lines {
			if strings.Contains(l, "resources:") {
				res = l
			}
			if strings.Contains(l, "verbs:") {
				verbs = l
			}
		}
		if strings.Contains(res, resource) && strings.Contains(verbs, "list") {
			return true
		}
	}
	return false
}

// Without permission to list OCIRepositories, the refusal says so instead of "not found".
func TestRemoteChartForbiddenSource(t *testing.T) {
	ks := kustomization("flux-system", "echo", "./"+echoDir, gitSource("flux-system"), nil)
	ours := gitRepo("flux-system", "flux-system", repoURL, map[string]any{"branch": "main"})
	c := client([]runtime.Object{ks, ours, echoRelease(chartRef(), nil)}...)
	c.PrependReactor("list", "ocirepositories", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "source.toolkit.fluxcd.io", Resource: "ocirepositories"}, "", nil)
	})
	l := &Locator{Client: c, RepoDir: repo(t, map[string]string{topLevelFile: topLevelRelease(ociChartRef)}), RepoURL: repoURL, Helm: topLevelHelm{}, Pull: &fakePuller{}}
	_, err := l.Locate(context.Background(), echo(echoCur))
	if err == nil || !strings.Contains(err.Error(), "no permission to list ocirepositories") {
		t.Fatalf("err = %v, want the permission message", err)
	}
}

// The same for a HelmRepository source (the other remote-chart lookup).
func TestRemoteChartForbiddenHelmRepository(t *testing.T) {
	ks := kustomization("flux-system", "echo", "./"+echoDir, gitSource("flux-system"), nil)
	ours := gitRepo("flux-system", "flux-system", repoURL, map[string]any{"branch": "main"})
	spec := chartSpec("echo", "HelmRepository", map[string]any{"version": "2.0.0", "sourceRef": map[string]any{"kind": "HelmRepository", "name": "charts", "namespace": "flux-system"}})
	c := client([]runtime.Object{ks, ours, echoRelease(spec, nil)}...)
	c.PrependReactor("list", "helmrepositories", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "source.toolkit.fluxcd.io", Resource: "helmrepositories"}, "", nil)
	})
	l := &Locator{Client: c, RepoDir: repo(t, map[string]string{topLevelFile: topLevelRelease(helmRepoSpec)}), RepoURL: repoURL, Helm: topLevelHelm{}, Pull: &fakePuller{}}
	_, err := l.Locate(context.Background(), echo(echoCur))
	if err == nil || !strings.Contains(err.Error(), "no permission to list helmrepositories") {
		t.Fatalf("err = %v, want the permission message", err)
	}
}

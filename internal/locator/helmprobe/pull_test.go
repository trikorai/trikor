package helmprobe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeHelm writes a script that records its arguments and unpacks a stub chart into --untardir.
func fakeHelm(t *testing.T) (bin, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	bin = filepath.Join(dir, "helm")
	script := `#!/bin/sh
printf '%s\n' "$@" >> "` + argsFile + `"
echo --- >> "` + argsFile + `"
dest=""; name=""
while [ $# -gt 0 ]; do
  case "$1" in --untardir) dest="$2"; shift ;; pull) name="$2"; shift ;; esac
  shift
done
name="${name##*/}"
[ -n "$dest" ] || exit 0 # helm template: nothing to unpack
mkdir -p "$dest/$name" && printf 'apiVersion: v2\nname: %s\nversion: 1.2.3\n' "$name" > "$dest/$name/Chart.yaml"
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsFile
}

func TestPull(t *testing.T) {
	bin, argsFile := fakeHelm(t)
	p := &ExecPuller{Bin: bin, CacheDir: t.TempDir()}
	ctx := context.Background()
	dir, err := p.Pull(ctx, "https://charts.example.com/stable", "podinfo", "6.5.4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Chart.yaml")); err != nil {
		t.Fatalf("chart dir %s has no Chart.yaml: %v", dir, err)
	}
	if again, err := p.Pull(ctx, "https://charts.example.com/stable", "podinfo", "6.5.4"); err != nil || again != dir {
		t.Fatalf("second pull = %s, %v; want cached %s", again, err, dir)
	}
	if _, err := p.Pull(ctx, "oci://ghcr.io/acme/charts", "api", "v2.0.0-rc.1"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(argsFile)
	calls := strings.Split(strings.TrimSuffix(string(b), "---\n"), "---\n")
	if len(calls) != 2 {
		t.Fatalf("helm ran %d times, want 2 (the second pull of podinfo is cached):\n%s", len(calls), b)
	}
	for _, want := range []string{
		"pull\npodinfo\n--repo\nhttps://charts.example.com/stable\n--version\n6.5.4\n--untar\n--untardir\n",
	} {
		if !strings.HasPrefix(calls[0], want) {
			t.Errorf("https pull args:\n%s\nwant prefix:\n%s", calls[0], want)
		}
	}
	if !strings.HasPrefix(calls[1], "pull\noci://ghcr.io/acme/charts/api\n--version\nv2.0.0-rc.1\n--untar\n--untardir\n") {
		t.Errorf("oci pull args:\n%s", calls[1])
	}
}

// Every value comes from a cluster object (the Application): nothing that could become a helm
// flag, a local path, or an unpinned version gets through.
func TestPullRefusals(t *testing.T) {
	bin, argsFile := fakeHelm(t)
	p := &ExecPuller{Bin: bin, CacheDir: t.TempDir()}
	tests := []struct{ name, repo, chart, version, want string }{
		{"version range", "https://c.example.com", "x", "^1.2.0", "exact version"},
		{"wildcard version", "https://c.example.com", "x", "1.2.*", "exact version"},
		{"latest", "https://c.example.com", "x", "latest", "exact version"},
		{"empty version", "https://c.example.com", "x", "", "exact version"},
		{"plain http", "http://c.example.com", "x", "1.0.0", "https:// or oci://"},
		{"no scheme (ambiguous OCI)", "registry-1.docker.io/bitnamicharts", "x", "1.0.0", "https:// or oci://"},
		{"local path", "file:///etc", "x", "1.0.0", "https:// or oci://"},
		{"flag as repo", "--post-renderer=/bin/sh", "x", "1.0.0", "https:// or oci://"},
		{"flag as chart", "https://c.example.com", "--post-renderer=x", "1.0.0", "chart name"},
		{"path in chart name", "https://c.example.com", "../../etc", "1.0.0", "chart name"},
		{"flag as version", "https://c.example.com", "x", "--devel", "exact version"},
		{"no host", "https://", "x", "1.0.0", "host"},
		{"credentials in URL", "https://user:pw@c.example.com", "x", "1.0.0", "credentials"},
		{"token in a query string", "https://c.example.com/charts?token=abc", "x", "1.0.0", "query"},
		{"fragment", "https://c.example.com/charts#x", "x", "1.0.0", "query"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := p.Pull(context.Background(), tt.repo, tt.chart, tt.version)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
	if b, _ := os.ReadFile(argsFile); len(b) > 0 {
		t.Errorf("helm must not run for refused input, ran with:\n%s", b)
	}
	if _, err := (&ExecPuller{Bin: bin}).Pull(context.Background(), "https://c.example.com", "x", "1.0.0"); err == nil {
		t.Error("a puller without a cache dir must refuse")
	}
}

// The real helm pulls a chart from a local HTTP chart repository (no internet needed).
func TestPullWithRealHelm(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	src := t.TempDir()
	chart := filepath.Join(src, "shop")
	if err := os.MkdirAll(filepath.Join(chart, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chart, "Chart.yaml"), []byte("apiVersion: v2\nname: shop\nversion: 1.4.2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	for _, args := range [][]string{{"package", chart, "-d", repo}, {"repo", "index", repo}} {
		if out, err := exec.Command("helm", args...).CombinedOutput(); err != nil {
			t.Fatalf("helm %v: %v\n%s", args, err, out)
		}
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(repo)))
	defer srv.Close()
	p := &ExecPuller{CacheDir: t.TempDir(), allowHTTP: true}
	dir, err := p.Pull(context.Background(), srv.URL, "shop", "1.4.2")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "Chart.yaml"))
	if err != nil || !strings.Contains(string(b), "version: 1.4.2") {
		t.Fatalf("pulled chart: %v\n%s", err, b)
	}
	if _, err := p.Pull(context.Background(), srv.URL, "shop", "9.9.9"); err == nil {
		t.Error("a version the repository does not have must fail")
	}
}

// Helm test hooks (templates/tests) are not deployed and often have random names
// (randAlphaNum): rendering skips them so renders of the same input are comparable.
func TestRenderSkipsTests(t *testing.T) {
	bin, argsFile := fakeHelm(t)
	if _, err := (ExecRenderer{Bin: bin}).Render(context.Background(), "shop", t.TempDir(), nil, nil); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(b), "\n--skip-tests\n") {
		t.Errorf("helm template args must include --skip-tests:\n%s", b)
	}
}

// The release namespace is rendered as .Release.Namespace (charts put objects there); it comes
// from cluster objects, so anything that is not a namespace name never reaches helm.
func TestRenderInNamespace(t *testing.T) {
	bin, argsFile := fakeHelm(t)
	r := ExecRenderer{Bin: bin}
	if _, err := r.RenderIn(context.Background(), "shop", "shop-prod", t.TempDir(), nil, nil); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(b), "\n--namespace\nshop-prod\n") {
		t.Errorf("args must include --namespace shop-prod:\n%s", b)
	}
	if err := os.Remove(argsFile); err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"--post-renderer=x", "-x", "Shop", "a/b", "a.b", strings.Repeat("a", 64)} {
		if _, err := r.RenderIn(context.Background(), "shop", ns, t.TempDir(), nil, nil); err == nil || !strings.Contains(err.Error(), "namespace") {
			t.Errorf("namespace %q: err = %v, want a refusal", ns, err)
		}
	}
	if b, _ := os.ReadFile(argsFile); len(b) > 0 {
		t.Errorf("helm must not run for a refused namespace:\n%s", b)
	}
	// Render (no namespace) passes no --namespace: Helm's default, as before.
	if _, err := r.Render(context.Background(), "shop", t.TempDir(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(argsFile); strings.Contains(string(b), "--namespace") {
		t.Errorf("Render must not pass --namespace:\n%s", b)
	}
}

// "No credentials" must hold even when the user is logged in: helm pull gets an empty registry
// config, repository file and Docker config inside the cache, never the user's own.
func TestPullUsesNoUserCredentials(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env")
	bin := filepath.Join(dir, "helm")
	script := `#!/bin/sh
env | grep -E '^(HELM_REGISTRY_CONFIG|HELM_REPOSITORY_CONFIG|HELM_REPOSITORY_CACHE|DOCKER_CONFIG)=' > "` + envFile + `"
[ -s "$HELM_REGISTRY_CONFIG" ] && cat "$HELM_REGISTRY_CONFIG" >> "` + envFile + `"
dest=""; name=""
while [ $# -gt 0 ]; do case "$1" in --untardir) dest="$2"; shift ;; pull) name="$2"; shift ;; esac; shift; done
name="${name##*/}"; mkdir -p "$dest/$name" && printf 'apiVersion: v2\nname: %s\nversion: 1.0.0\n' "$name" > "$dest/$name/Chart.yaml"
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HELM_REGISTRY_CONFIG", filepath.Join(home, "registry.json")) // the user's login
	t.Setenv("DOCKER_CONFIG", filepath.Join(home, ".docker"))
	cache := t.TempDir()
	if _, err := (&ExecPuller{Bin: bin, CacheDir: cache}).Pull(context.Background(), "oci://ghcr.io/acme/charts", "api", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, key := range []string{"HELM_REGISTRY_CONFIG=", "HELM_REPOSITORY_CONFIG=", "HELM_REPOSITORY_CACHE=", "DOCKER_CONFIG="} {
		i := strings.Index(got, key)
		if i < 0 {
			t.Errorf("%s not set for helm pull:\n%s", key, got)
			continue
		}
		val := strings.SplitN(got[i+len(key):], "\n", 2)[0]
		if !strings.HasPrefix(val, cache) {
			t.Errorf("%s%s is outside trikor's cache (the user's own config could be used)", key, val)
		}
	}
	if !strings.Contains(got, "{}") {
		t.Errorf("the registry config must be an empty JSON object:\n%s", got)
	}
}

// helm template follows symlinks: a chart holding one that leads outside the chart is refused
// before helm runs (probe-rendering and validation both go through RenderIn).
func TestRenderRefusesChartWithEscapingSymlink(t *testing.T) {
	bin, argsFile := fakeHelm(t)
	chart := t.TempDir()
	if err := os.MkdirAll(filepath.Join(chart, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "secret.yaml"), filepath.Join(chart, "templates", "x.yaml")); err != nil {
		t.Fatal(err)
	}
	_, err := ExecRenderer{Bin: bin}.RenderIn(context.Background(), "shop", "shop", chart, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if b, _ := os.ReadFile(argsFile); len(b) > 0 {
		t.Errorf("helm must not run on such a chart:\n%s", b)
	}
}

// helm pull gets only an allowlisted environment: no tokens, kubeconfig or helm plugin paths from
// the user's shell; proxy and CA settings pass so the network still works.
func TestPullEnvironmentIsAllowlisted(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env")
	bin := filepath.Join(dir, "helm")
	script := `#!/bin/sh
env > "` + envFile + `"
dest=""; name=""
while [ $# -gt 0 ]; do case "$1" in --untardir) dest="$2"; shift ;; pull) name="$2"; shift ;; esac; shift; done
name="${name##*/}"; mkdir -p "$dest/$name" && printf 'apiVersion: v2\nname: %s\nversion: 1.0.0\n' "$name" > "$dest/$name/Chart.yaml"
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"GITHUB_TOKEN": "gh-secret", "GITLAB_TOKEN": "gl-secret", "ANTHROPIC_API_KEY": "sk-secret",
		"KUBECONFIG": "/home/me/.kube/config", "HELM_PLUGINS": "/home/me/plugins", "AWS_SECRET_ACCESS_KEY": "aws-secret",
		"HTTPS_PROXY": "http://proxy.corp:3128", "SSL_CERT_FILE": "/etc/corp-ca.pem",
	} {
		t.Setenv(k, v)
	}
	cache := t.TempDir()
	if _, err := (&ExecPuller{Bin: bin, CacheDir: cache}).Pull(context.Background(), "oci://ghcr.io/acme/charts", "api", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, leak := range []string{"gh-secret", "gl-secret", "sk-secret", "aws-secret", "/home/me/.kube/config", "/home/me/plugins"} {
		if strings.Contains(got, leak) {
			t.Errorf("%q reached helm pull:\n%s", leak, got)
		}
	}
	for _, keep := range []string{"HTTPS_PROXY=http://proxy.corp:3128", "SSL_CERT_FILE=/etc/corp-ca.pem", "PATH="} {
		if !strings.Contains(got, keep) {
			t.Errorf("%s must pass (network settings):\n%s", keep, got)
		}
	}
	for _, key := range []string{"HELM_CONFIG_HOME=", "HELM_CACHE_HOME=", "HELM_DATA_HOME=", "HOME="} {
		i := strings.Index(got, "\n"+key)
		if i < 0 {
			t.Errorf("%s not set", key)
			continue
		}
		if v := strings.SplitN(got[i+1+len(key):], "\n", 2)[0]; !strings.HasPrefix(v, cache) {
			t.Errorf("%s%s is outside the cache", key, v)
		}
	}
}

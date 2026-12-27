package helmprobe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// Puller downloads a remote Helm chart and returns the directory it was unpacked into.
type Puller interface {
	Pull(ctx context.Context, repoURL, name, version string) (string, error)
}

// ExecPuller runs `helm pull` into CacheDir, once per repository, chart and version. Only used
// when helm.pullRemoteCharts is enabled. It sends no credentials, so private repositories fail.
type ExecPuller struct {
	Bin      string
	CacheDir string // required; one per run (a temp dir), removed by the caller

	allowHTTP bool // tests only: a local httptest chart repository

	mu     sync.Mutex
	pulled map[string]string
}

var (
	// exactVersion is a full semantic version (optionally v-prefixed), never a range.
	exactVersion = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	chartName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// Pull implements Puller.
func (p *ExecPuller) Pull(ctx context.Context, repoURL, name, version string) (string, error) {
	ref, err := p.chartRef(repoURL, name, version)
	if err != nil {
		return "", err
	}
	if p.CacheDir == "" {
		return "", errors.New("helm pull: no cache directory configured")
	}
	key := repoURL + "\x00" + name + "\x00" + version
	p.mu.Lock()
	defer p.mu.Unlock()
	if dir, ok := p.pulled[key]; ok {
		return dir, nil
	}
	sum := sha256.Sum256([]byte(key))
	dest := filepath.Join(p.CacheDir, hex.EncodeToString(sum[:8]))
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return "", fmt.Errorf("helm pull cache: %w", err)
	}
	args := append(append([]string{"pull"}, ref...), "--version", version, "--untar", "--untardir", dest)
	bin := p.Bin
	if bin == "" {
		bin = "helm"
	}
	env, err := p.anonymousEnv()
	if err != nil {
		return "", err
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("helm pull %s %s@%s (private repositories are not supported): %w: %s", repoURL, name, version, err, strings.TrimSpace(stderr.String()))
	}
	dir := filepath.Join(dest, name)
	if _, err := os.Stat(filepath.Join(dir, "Chart.yaml")); err != nil {
		return "", fmt.Errorf("helm pull %s %s@%s: no chart in %s: %w", repoURL, name, version, dir, err)
	}
	if p.pulled == nil {
		p.pulled = map[string]string{}
	}
	p.pulled[key] = dir
	return dir, nil
}

// pullEnvKeep is what helm pull inherits from the user's environment: how to find programs and
// temp space, and the network settings (proxy, CA bundle) without which the pull cannot work.
var pullEnvKeep = map[string]bool{
	"PATH": true, "TMPDIR": true, "TMP": true, "TEMP": true, "SystemRoot": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "http_proxy": true, "https_proxy": true, "no_proxy": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
}

// anonymousEnv is the environment for helm pull: an allowlist of the process's variables (no
// tokens, kubeconfig, cloud credentials or helm plugin paths), with HOME, helm's config, cache
// and data homes, its registry login, repository list and repository cache, and Docker's config
// all pointed at empty locations inside CacheDir. Without this, helm would use the user's own
// registry credentials and saved repository passwords, and see every secret in the shell.
func (p *ExecPuller) anonymousEnv() ([]string, error) {
	base := filepath.Join(p.CacheDir, "helm-anon")
	docker := filepath.Join(base, "docker")
	if err := os.MkdirAll(docker, 0o700); err != nil {
		return nil, fmt.Errorf("helm pull: %w", err)
	}
	files := map[string]string{
		filepath.Join(base, "registry.json"):     "{}",
		filepath.Join(base, "repositories.yaml"): "apiVersion: \"\"\nrepositories: []\n",
		filepath.Join(docker, "config.json"):     "{}",
	}
	for f, body := range files {
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			return nil, fmt.Errorf("helm pull: %w", err)
		}
	}
	env := []string{
		"HOME=" + base,
		"HELM_CONFIG_HOME=" + filepath.Join(base, "config"),
		"HELM_CACHE_HOME=" + filepath.Join(base, "cache"),
		"HELM_DATA_HOME=" + filepath.Join(base, "data"),
		"HELM_REGISTRY_CONFIG=" + filepath.Join(base, "registry.json"),
		"HELM_REPOSITORY_CONFIG=" + filepath.Join(base, "repositories.yaml"),
		"HELM_REPOSITORY_CACHE=" + filepath.Join(base, "repo-cache"),
		"DOCKER_CONFIG=" + docker,
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); pullEnvKeep[k] {
			env = append(env, kv)
		}
	}
	return env, nil
}

// ExactVersion reports a full semantic version (optionally v-prefixed), never a range.
func ExactVersion(v string) bool { return exactVersion.MatchString(v) }

// ValidateChartRef applies Pull's input checks without pulling: callers check before they
// depend on any Puller implementation.
func ValidateChartRef(repoURL, name, version string) error {
	_, err := (&ExecPuller{}).chartRef(repoURL, name, version)
	return err
}

// chartRef validates the cluster-supplied inputs and returns the positional pull arguments.
func (p *ExecPuller) chartRef(repoURL, name, version string) ([]string, error) {
	if !exactVersion.MatchString(version) {
		return nil, fmt.Errorf("chart %s: version %q is not an exact version (pin targetRevision, e.g. 1.2.3; ranges, * and latest are refused)", name, version)
	}
	if !chartName.MatchString(name) {
		return nil, fmt.Errorf("chart name %q is not a plain chart name", name)
	}
	u, err := url.Parse(repoURL)
	scheme := ""
	if err == nil {
		scheme = u.Scheme
	}
	okScheme := scheme == "https" || scheme == "oci" || (p.allowHTTP && scheme == "http")
	if err != nil || !okScheme || strings.HasPrefix(repoURL, "-") {
		return nil, fmt.Errorf("chart repository %q must be an https:// or oci:// URL", repoURL)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("chart repository %q has no host", repoURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("chart repository %q carries credentials; trikor never sends them", u.Redacted())
	}
	if u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return nil, fmt.Errorf("chart repository %s%s must not carry a query or fragment (they can hold tokens)", u.Host, u.Path)
	}
	if scheme == "oci" {
		return []string{strings.TrimSuffix(repoURL, "/") + "/" + name}, nil
	}
	return []string{name, "--repo", repoURL}, nil
}

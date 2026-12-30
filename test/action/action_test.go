// Package action tests the GitHub Action's shell steps (scripts/action/*.sh) with stub
// trikor, gh and release-download fakes: no network, no GitHub.
package action

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var scripts = filepath.Join("..", "..", "scripts", "action")

// run executes one script with env (plus PATH) and returns combined output and exit code.
func run(t *testing.T, script string, env map[string]string) (string, int) {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join(scripts, script))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", abs)
	cmd.Dir = env["_DIR"]
	cmd.Env = []string{"HOME=" + t.TempDir()}
	path := os.Getenv("PATH")
	for k, v := range env {
		switch k {
		case "_DIR":
		case "_PATH":
			path = v + string(os.PathListSeparator) + path
		default:
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, "PATH="+path)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

func writeExec(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ghEnv is the GitHub runner environment every step sees: output files in a temp dir.
func ghEnv(t *testing.T) map[string]string {
	t.Helper()
	d := t.TempDir()
	for _, f := range []string{"out", "path", "summary", "env"} {
		if err := os.WriteFile(filepath.Join(d, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]string{
		"GITHUB_OUTPUT": filepath.Join(d, "out"), "GITHUB_PATH": filepath.Join(d, "path"),
		"GITHUB_STEP_SUMMARY": filepath.Join(d, "summary"), "GITHUB_ENV": filepath.Join(d, "env"),
		"RUNNER_TEMP": t.TempDir(), "_DIR": t.TempDir(),
	}
}

// --- install.sh ---

// releaseServer serves trikor_<v>_<os>_<arch>.tar.gz, checksums.txt and its Sigstore bundle like
// a GitHub release.
func releaseServer(t *testing.T, version string, corrupt bool) *httptest.Server {
	return releaseServerWith(t, version, corrupt, true)
}

func releaseServerWith(t *testing.T, version string, corrupt, bundle bool) *httptest.Server {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	bin := []byte("#!/bin/sh\necho trikor " + version + "\n")
	for _, f := range []struct {
		name string
		body []byte
	}{{"LICENSE", []byte("Apache-2.0")}, {"trikor", bin}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	archive := buf.Bytes()
	name := fmt.Sprintf("trikor_%s_linux_amd64.tar.gz", version)
	sum := sha256.Sum256(archive)
	if corrupt {
		sum[0] ^= 0xff
	}
	sums := fmt.Sprintf("%x  trikor_%s_darwin_arm64.tar.gz\n%x  %s\n", sha256.Sum256(nil), version, sum, name)
	mux := http.NewServeMux()
	mux.HandleFunc("/v"+version+"/"+name, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) })
	mux.HandleFunc("/v"+version+"/checksums.txt", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(sums)) })
	if bundle {
		mux.HandleFunc("/v"+version+"/checksums.txt.sigstore.json", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"bundle":1}`)) })
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash steps")
	}
	tests := []struct {
		name, ref, version string
		os, arch           string
		corrupt            bool
		want               string // in output; "" = success with v0.3.0 installed
		wantFail           bool
	}{
		{name: "version from the action's own tag", ref: "v0.3.0", os: "Linux", arch: "X64"},
		{name: "version input wins over the ref", ref: "main", version: "0.3.0", os: "Linux", arch: "X64"},
		{name: "version input with a leading v", ref: "", version: "v0.3.0", os: "Linux", arch: "X64"},
		{name: "unpinned ref and no version: refused", ref: "main", os: "Linux", arch: "X64", want: "pin the action to a release tag", wantFail: true},
		{name: "version that is not a release: refused", version: "latest", os: "Linux", arch: "X64", want: "not a release version", wantFail: true},
		{name: "flag-like version: refused", version: "--x", os: "Linux", arch: "X64", want: "not a release version", wantFail: true},
		{name: "checksum mismatch: refused", ref: "v0.3.0", os: "Linux", arch: "X64", corrupt: true, want: "checksum mismatch", wantFail: true},
		{name: "windows runner: refused", ref: "v0.3.0", os: "Windows", arch: "X64", want: "Linux and macOS runners", wantFail: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := releaseServer(t, "0.3.0", tt.corrupt)
			env := ghEnv(t)
			env["ACTION_REF"], env["INPUT_VERSION"] = tt.ref, tt.version
			env["RUNNER_OS"], env["RUNNER_ARCH"] = tt.os, tt.arch
			env["TRIKOR_DOWNLOAD_BASE"] = srv.URL
			env["_PATH"], env["COSIGN_LOG"] = fakeCosign(t, 0)
			out, code := run(t, "install.sh", env)
			if tt.wantFail {
				if code == 0 || !strings.Contains(out, tt.want) {
					t.Fatalf("exit %d, want failure with %q:\n%s", code, tt.want, out)
				}
				if read(t, env["GITHUB_PATH"]) != "" {
					t.Error("nothing may be added to PATH after a refusal")
				}
				return
			}
			if code != 0 {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			bin := strings.TrimPrefix(strings.TrimSpace(grepLine(read(t, env["GITHUB_OUTPUT"]), "bin=")), "bin=")
			got, err := exec.Command(bin).Output()
			if err != nil || strings.TrimSpace(string(got)) != "trikor 0.3.0" {
				t.Fatalf("installed %q runs as %q, %v", bin, got, err)
			}
		})
	}
}

// fakeCosign puts a cosign on PATH that logs its arguments and exits with code.
func fakeCosign(t *testing.T, code int) (dir, log string) {
	t.Helper()
	dir = t.TempDir()
	log = filepath.Join(t.TempDir(), "cosign.log")
	writeExec(t, dir, "cosign", fmt.Sprintf("echo \"$*\" >> %q\nexit %d\n", log, code))
	return dir, log
}

// The release's checksums.txt is trusted only after cosign verifies its Sigstore bundle against
// trikor's release workflow for that exact tag.
func TestInstallVerifiesSignature(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash steps")
	}
	tests := []struct {
		name       string
		cosignExit int
		noBundle   bool
		verify     string // INPUT_VERIFY_SIGNATURE
		want       string
		wantFail   bool
		wantCalled bool
	}{
		{name: "verified", want: "checksum and signature verified", wantCalled: true},
		{name: "explicitly on", verify: "true", want: "checksum and signature verified", wantCalled: true},
		{name: "bad signature: refused", cosignExit: 1, want: "signature verification failed", wantFail: true, wantCalled: true},
		{name: "no bundle in the release: refused", noBundle: true, want: "checksums.txt.sigstore.json", wantFail: true},
		{name: "turned off: checksum only, and says so", verify: "false", want: "signature not verified"},
		{name: "invalid value: refused", verify: "maybe", want: "verify-signature must be true or false", wantFail: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := releaseServerWith(t, "0.3.0", false, !tt.noBundle)
			env := ghEnv(t)
			env["ACTION_REF"], env["RUNNER_OS"], env["RUNNER_ARCH"] = "v0.3.0", "Linux", "X64"
			env["TRIKOR_DOWNLOAD_BASE"], env["INPUT_VERIFY_SIGNATURE"] = srv.URL, tt.verify
			env["_PATH"], env["COSIGN_LOG"] = fakeCosign(t, tt.cosignExit)
			out, code := run(t, "install.sh", env)
			if (code != 0) != tt.wantFail || !strings.Contains(out, tt.want) {
				t.Fatalf("exit %d, want fail=%v with %q:\n%s", code, tt.wantFail, tt.want, out)
			}
			if tt.wantFail && read(t, env["GITHUB_PATH"]) != "" {
				t.Error("nothing may be added to PATH after a refusal")
			}
			args, _ := os.ReadFile(env["COSIGN_LOG"])
			if called := len(args) > 0; called != tt.wantCalled {
				t.Fatalf("cosign called = %v, want %v (%s)", called, tt.wantCalled, args)
			}
			if tt.wantCalled {
				for _, a := range []string{"verify-blob", "--bundle", "checksums.txt.sigstore.json",
					"--certificate-identity https://github.com/trikorai/trikor/.github/workflows/release.yml@refs/tags/v0.3.0",
					"--certificate-oidc-issuer https://token.actions.githubusercontent.com"} {
					if !strings.Contains(string(args), a) {
						t.Errorf("cosign args lack %q: %s", a, args)
					}
				}
			}
		})
	}
}

// Without cosign on the runner, a pinned cosign is downloaded and must match its pinned SHA-256.
func TestInstallCosignDownloadChecked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash steps")
	}
	srv := releaseServer(t, "0.3.0", false)
	fake := http.NewServeMux()
	fake.HandleFunc("/v3.1.7/cosign-linux-amd64", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("not cosign")) })
	cs := httptest.NewServer(fake)
	t.Cleanup(cs.Close)
	env := ghEnv(t)
	env["ACTION_REF"], env["RUNNER_OS"], env["RUNNER_ARCH"] = "v0.3.0", "Linux", "X64"
	env["TRIKOR_DOWNLOAD_BASE"], env["TRIKOR_COSIGN_DOWNLOAD_BASE"] = srv.URL, cs.URL
	out, code := run(t, "install.sh", env)
	if code == 0 || !strings.Contains(out, "cosign checksum mismatch") || read(t, env["GITHUB_PATH"]) != "" {
		t.Fatalf("a tampered cosign must be refused: exit %d\n%s", code, out)
	}
}

// A prebuilt binary (the action's own CI) skips the download.
func TestInstallPrebuiltBinary(t *testing.T) {
	env := ghEnv(t)
	bin := writeExec(t, t.TempDir(), "trikor", "echo dev\n")
	env["INPUT_BINARY"], env["RUNNER_OS"], env["RUNNER_ARCH"] = bin, "Linux", "X64"
	env["TRIKOR_DOWNLOAD_BASE"] = "http://127.0.0.1:1" // must not be used
	out, code := run(t, "install.sh", env)
	if code != 0 || !strings.Contains(read(t, env["GITHUB_OUTPUT"]), "bin="+bin) {
		t.Fatalf("exit %d, outputs %q:\n%s", code, read(t, env["GITHUB_OUTPUT"]), out)
	}
	env["INPUT_BINARY"] = filepath.Join(t.TempDir(), "missing")
	if out, code := run(t, "install.sh", env); code == 0 || !strings.Contains(out, "not an executable") {
		t.Fatalf("missing binary: exit %d:\n%s", code, out)
	}
}

func grepLine(s, prefix string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

// --- run.sh ---

// fakeTrikor records its arguments and prints a report; exits with code.
func fakeTrikor(t *testing.T, code int) (bin, argsFile string) {
	t.Helper()
	d := t.TempDir()
	argsFile = filepath.Join(d, "args")
	bin = writeExec(t, d, "trikor", fmt.Sprintf(`printf '%%s\n' "$@" >> %q; echo ---- >> %q
case " $* " in
  *" -o md "*) [ %d = 2 ] && { echo "error: read manifests: boom" >&2; exit 2; }; echo "## trikor check: fail"; echo "| a | b |" ;;
  *" -o github "*) echo "::error file=x.yaml,line=1::boom" ;;
esac
exit %d
`, argsFile, argsFile, code, code))
	return bin, argsFile
}

// gitRepo makes a checkout with origin/main pointing at the first commit.
func gitRepo(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "feature"}, {"-c", "user.name=t", "-c", "user.email=t@e", "commit", "-q", "--allow-empty", "-m", "base"},
		{"update-ref", "refs/remotes/origin/main", "HEAD"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = d
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return d
}

func calls(t *testing.T, argsFile string) []string {
	t.Helper()
	b, err := os.ReadFile(argsFile)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "----\n"), "----\n")
}

func TestRun(t *testing.T) {
	tests := []struct {
		name     string
		env      map[string]string
		code     int
		wantArgs string // first call (md), newline-separated
		wantOut  string
		wantFail string // run.sh itself refuses (exit 2 recorded, no trikor call)
	}{
		{
			name:     "pull request: base from GITHUB_BASE_REF",
			env:      map[string]string{"GITHUB_BASE_REF": "main", "INPUT_PATHS": "deploy/\napps/"},
			code:     1,
			wantArgs: "check\n--base\norigin/main\n-o\nmd\n--\ndeploy/\napps/\n",
		},
		{
			name:     "explicit base, fail-on and config",
			env:      map[string]string{"INPUT_BASE": "origin/main", "INPUT_FAIL_ON": "warn", "INPUT_CONFIG": "ci/trikor.yaml", "INPUT_PATHS": "."},
			wantArgs: "check\n--base\norigin/main\n--fail-on\nwarn\n--config\nci/trikor.yaml\n-o\nmd\n--\n.\n",
		},
		{
			name:     "rendered baseline (Helm/Kustomize)",
			env:      map[string]string{"GITHUB_BASE_REF": "main", "INPUT_BEFORE": "base.yaml", "INPUT_PATHS": "head.yaml"},
			wantArgs: "check\n--before\nbase.yaml\n-o\nmd\n--\nhead.yaml\n",
		},
		{
			name:     "push event, no baseline: rules on every workload",
			env:      map[string]string{"INPUT_PATHS": "deploy"},
			wantArgs: "check\n-o\nmd\n--\ndeploy\n",
		},
		{name: "could not run: the error goes in the report", env: map[string]string{"INPUT_PATHS": "."}, code: 2, wantOut: "could not run"},
		{name: "flag-like path refused", env: map[string]string{"INPUT_PATHS": "--repo=/"}, wantFail: "must not start with '-'"},
		{name: "flag-like base refused", env: map[string]string{"INPUT_BASE": "--upload-pack=x", "INPUT_PATHS": "."}, wantFail: "must not start with '-'"},
		{name: "base and before together refused", env: map[string]string{"INPUT_BASE": "origin/main", "INPUT_BEFORE": "b.yaml", "INPUT_PATHS": "."}, wantFail: "base or before, not both"},
		{name: "unknown base ref", env: map[string]string{"INPUT_BASE": "origin/nope", "INPUT_PATHS": "."}, wantFail: "origin/nope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := ghEnv(t)
			env["_DIR"] = gitRepo(t)
			bin, argsFile := fakeTrikor(t, tt.code)
			env["TRIKOR_BIN"] = bin
			for k, v := range tt.env {
				env[k] = v
			}
			out, code := run(t, "run.sh", env)
			if code != 0 {
				t.Fatalf("run.sh must not fail the step itself (exit %d):\n%s", code, out)
			}
			outputs := read(t, env["GITHUB_OUTPUT"])
			report := read(t, strings.TrimPrefix(grepLine(outputs, "report="), "report="))
			if tt.wantFail != "" {
				if !strings.Contains(outputs, "exit-code=2") || !strings.Contains(report, tt.wantFail) {
					t.Fatalf("want exit-code=2 and %q in the report; outputs %q, report:\n%s", tt.wantFail, outputs, report)
				}
				if c := calls(t, argsFile); len(c) > 0 {
					t.Errorf("trikor must not run for refused input, ran %q", c)
				}
				return
			}
			if !strings.Contains(outputs, fmt.Sprintf("exit-code=%d", tt.code)) {
				t.Errorf("outputs %q, want exit-code=%d", outputs, tt.code)
			}
			c := calls(t, argsFile)
			if tt.wantArgs != "" && (len(c) < 1 || c[0] != tt.wantArgs) {
				t.Errorf("md call args:\n%q\nwant:\n%q", c, tt.wantArgs)
			}
			if tt.code != 2 {
				if len(c) != 2 || !strings.Contains(c[1], "\n-o\ngithub\n") {
					t.Errorf("want a second -o github call for annotations, got %q", c)
				}
				if !strings.Contains(out, "::error file=x.yaml") {
					t.Errorf("annotations must reach the log:\n%s", out)
				}
			}
			if !strings.Contains(report, "trikor check") || !strings.Contains(read(t, env["GITHUB_STEP_SUMMARY"]), "trikor check") {
				t.Errorf("report and step summary must carry the result; report:\n%s", report)
			}
			if tt.wantOut != "" && !strings.Contains(report, tt.wantOut) {
				t.Errorf("report missing %q:\n%s", tt.wantOut, report)
			}
		})
	}
}

// --- comment.sh ---

// fakeGh answers the comments listing with list (one id per line), records every call,
// and fails writes when failWrites is set.
func fakeGh(t *testing.T, list string, failWrites bool) (dir, log string) {
	t.Helper()
	dir = t.TempDir()
	log = filepath.Join(dir, "log")
	fail := "0"
	if failWrites {
		fail = "1"
	}
	writeExec(t, dir, "gh", fmt.Sprintf(`printf '%%s\n' "$@" >> %q; echo ---- >> %q
for a in "$@"; do case "$a" in body=@*) cp "${a#body=@}" %q ;; esac; done
case " $* " in
  *" -X "*) [ %s = 1 ] && { echo "HTTP 403: Resource not accessible by integration" >&2; exit 1; }; echo '{}' ;;
  *) printf '%%b' %q ;;
esac
`, log, log, filepath.Join(dir, "body"), fail, list))
	return dir, log
}

func TestComment(t *testing.T) {
	tests := []struct {
		name       string
		env        map[string]string
		list       string
		failWrites bool
		want       string // in the gh log; "" = gh must not be called
		wantOut    string
	}{
		{name: "first run creates the comment", list: "", want: "-X\nPOST\nrepos/acme/shop/issues/7/comments\n"},
		{name: "later runs update it in place", list: "991\n", want: "-X\nPATCH\nrepos/acme/shop/issues/comments/991\n"},
		{name: "fork PR: read-only token, skipped with a notice", env: map[string]string{"HEAD_REPO": "someone/shop"}, wantOut: "::notice"},
		{name: "not a pull request", env: map[string]string{"PR_NUMBER": ""}, wantOut: "not a pull request"},
		{name: "comment: false", env: map[string]string{"INPUT_COMMENT": "false"}},
		{name: "write refused: warning, step still passes", failWrites: true, want: "POST", wantOut: "::warning"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := ghEnv(t)
			report := filepath.Join(t.TempDir(), "report.md")
			if err := os.WriteFile(report, []byte("## trikor check: fail\n"+strings.Repeat("x", 70000)), 0o644); err != nil {
				t.Fatal(err)
			}
			ghDir, log := fakeGh(t, tt.list, tt.failWrites)
			for k, v := range map[string]string{
				"_PATH": ghDir, "REPORT": report, "GITHUB_REPOSITORY": "acme/shop", "PR_NUMBER": "7",
				"HEAD_REPO": "acme/shop", "HEAD_SHA": "0123456789abcdef", "INPUT_COMMENT": "true", "GH_TOKEN": "t",
			} {
				env[k] = v
			}
			for k, v := range tt.env {
				env[k] = v
			}
			out, code := run(t, "comment.sh", env)
			if code != 0 {
				t.Fatalf("comment.sh must never fail the job (exit %d):\n%s", code, out)
			}
			got, _ := os.ReadFile(log)
			if tt.want == "" {
				if len(got) > 0 {
					t.Fatalf("gh must not be called:\n%s", got)
				}
			} else {
				if !strings.Contains(string(got), tt.want) {
					t.Fatalf("gh calls:\n%s\nwant %q", got, tt.want)
				}
				if !strings.Contains(string(got), "startswith(\"<!-- trikor-check -->\")") {
					t.Errorf("the existing comment must be found by the marker:\n%s", got)
				}
				body := read(t, filepath.Join(ghDir, "body"))
				if !strings.HasPrefix(body, "<!-- trikor-check -->\n") || !strings.Contains(body, "0123456") || len(body) > 65536 || !strings.Contains(body, "truncated") {
					t.Errorf("body must start with the marker, name the commit, and be truncated under 65536 (len %d):\n%.200s", len(body), body)
				}
			}
			if tt.wantOut != "" && !strings.Contains(out, tt.wantOut) {
				t.Errorf("output missing %q:\n%s", tt.wantOut, out)
			}
		})
	}
}

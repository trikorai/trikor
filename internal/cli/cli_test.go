package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return runWith(t, Deps{}, args...)
}

// runWith runs the CLI with stub cluster deps plus the given PR deps.
func runWith(t *testing.T, extra Deps, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	deps := Deps{NewInventory: fakeInventory, NewMetrics: fakeMetrics, Rates: fakeRates, PR: extra.PR,
		InstanceRates: extra.InstanceRates, GitChanges: extra.GitChanges, PricingRegions: extra.PricingRegions}
	if extra.NewMetrics != nil {
		deps.NewMetrics = extra.NewMetrics
	}
	cmd := NewRootCommand(BuildInfo{Version: "v0.0.1", Commit: "abc123", Date: "2026-12-01"}, deps, &out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestVersion(t *testing.T) {
	out, err := run(t, "version")
	if err != nil {
		t.Fatal(err)
	}
	want := "trikor v0.0.1 (commit abc123, built 2026-12-01)\n"
	if out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

func TestConfigValidate(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.yaml")
	bad := filepath.Join(dir, "bad.yaml")
	writeFile(t, good, "window: 7d\n")
	writeFile(t, bad, "policy:\n  cpuHeadroom: 9\n")

	tests := []struct {
		name    string
		args    []string
		wantOut string
		wantErr string
	}{
		{"explicit good file", []string{"config", "validate", "--config", good}, "window 7d", ""},
		{"explicit bad file", []string{"config", "validate", "--config", bad}, "", "cpuHeadroom"},
		{"explicit missing file", []string{"config", "validate", "--config", filepath.Join(dir, "x.yaml")}, "", "open config"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run(t, tt.args...)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || !strings.Contains(out, tt.wantOut) {
				t.Errorf("out = %q, err = %v; want %q", out, err, tt.wantOut)
			}
		})
	}
}

func TestConfigValidateDefaultFileOptional(t *testing.T) {
	t.Chdir(t.TempDir()) // no .trikor.yaml here
	out, err := run(t, "config", "validate")
	if err != nil || !strings.Contains(out, "window 14d") {
		t.Errorf("out = %q, err = %v", out, err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

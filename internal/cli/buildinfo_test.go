package cli

import (
	"runtime/debug"
	"testing"
)

// `go install ...@v0.1.0` has no -ldflags, so the version comes from the module build info.
func TestWithModuleInfo(t *testing.T) {
	mod := &debug.BuildInfo{Main: debug.Module{Version: "v0.1.0"}, Settings: []debug.BuildSetting{
		{Key: "vcs.revision", Value: "90db291"}, {Key: "vcs.time", Value: "2026-12-25T17:43:26Z"},
	}}
	tests := []struct {
		name string
		in   BuildInfo
		bi   *debug.BuildInfo
		ok   bool
		want BuildInfo
	}{
		{"ldflags win", BuildInfo{"0.1.0", "abc", "d"}, mod, true, BuildInfo{"0.1.0", "abc", "d"}},
		{"go install uses module version", BuildInfo{"dev", "none", "unknown"}, mod, true, BuildInfo{"v0.1.0", "90db291", "2026-12-25T17:43:26Z"}},
		{"go install without vcs info", BuildInfo{"dev", "none", "unknown"}, &debug.BuildInfo{Main: debug.Module{Version: "v0.1.0"}}, true, BuildInfo{"v0.1.0", "none", "unknown"}},
		{"local build stays dev", BuildInfo{"dev", "none", "unknown"}, &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, true, BuildInfo{"dev", "none", "unknown"}},
		{"no build info", BuildInfo{"dev", "none", "unknown"}, nil, false, BuildInfo{"dev", "none", "unknown"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := WithModuleInfo(tt.in, func() (*debug.BuildInfo, bool) { return tt.bi, tt.ok })
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

package cli

import "runtime/debug"

// WithModuleInfo fills a "dev" BuildInfo from the Go module build info, so `go install
// github.com/trikorai/trikor/cmd/trikor@v0.1.0` reports v0.1.0 without -ldflags. Release builds
// (ldflags set) are returned unchanged. read is debug.ReadBuildInfo outside tests.
func WithModuleInfo(b BuildInfo, read func() (*debug.BuildInfo, bool)) BuildInfo {
	if b.Version != "dev" {
		return b
	}
	bi, ok := read()
	if !ok || bi == nil || bi.Main.Version == "" || bi.Main.Version == "(devel)" {
		return b
	}
	b.Version = bi.Main.Version
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			b.Commit = s.Value
		case "vcs.time":
			b.Date = s.Value
		}
	}
	return b
}

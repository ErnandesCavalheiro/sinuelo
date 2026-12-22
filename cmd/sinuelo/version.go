package main

import (
	"runtime/debug"
	"strings"
)

// version is set by release builds with -ldflags "-X main.version=1.2.3".
// Other builds take it from the module information Go stamps into the binary:
// `go install ...@v1.2.3` reports 1.2.3, a build from a checkout reports the
// pseudo-version of its commit.
var version = ""

func init() {
	info, _ := debug.ReadBuildInfo()
	version = resolveVersion(version, info)
}

// resolveVersion prints versions without the "v", however the binary was built.
func resolveVersion(ldflags string, info *debug.BuildInfo) string {
	v := ldflags
	if v == "" && info != nil && info.Main.Version != "(devel)" {
		v = info.Main.Version
	}
	if v == "" {
		return "dev"
	}
	return strings.TrimPrefix(v, "v")
}

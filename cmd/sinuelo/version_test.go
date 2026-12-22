package main

import (
	"runtime/debug"
	"testing"
)

func TestResolveVersion(t *testing.T) {
	built := func(v string) *debug.BuildInfo { return &debug.BuildInfo{Main: debug.Module{Version: v}} }
	for _, c := range []struct {
		ldflags string
		info    *debug.BuildInfo
		want    string
	}{
		{"1.2.3", built("v9.9.9"), "1.2.3"},
		{"v1.2.3", nil, "1.2.3"},
		{"", built("v1.2.3"), "1.2.3"},
		{"", built("(devel)"), "dev"},
		{"", built(""), "dev"},
		{"", nil, "dev"},
	} {
		if got := resolveVersion(c.ldflags, c.info); got != c.want {
			t.Errorf("resolveVersion(%q, %v) = %q, want %q", c.ldflags, c.info, got, c.want)
		}
	}
}

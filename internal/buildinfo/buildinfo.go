// Package buildinfo reports the running rcdaemon build version.
package buildinfo

import (
	"runtime/debug"
)

// Version can be overridden at build time with:
//
//	go build -ldflags "-X remote-control-daemon/internal/buildinfo.Version=v1.2.3" ./cmd/rcdaemon
//
// When empty, the Git revision embedded by `go build` is used instead.
var Version = ""

// String returns a human-readable version such as "65ad6d4c1a2b (2026-12-03T16:59:18Z)".
func String() string {
	if Version != "" {
		return Version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	var rev, vcsTime string
	modified := false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.time":
			vcsTime = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if rev == "" {
		return "dev"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if modified {
		rev += "-dirty"
	}
	if vcsTime != "" {
		return rev + " (" + vcsTime + ")"
	}
	return rev
}

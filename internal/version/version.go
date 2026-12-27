// Package version is the single source of truth for EmbyBond version strings.
package version

// Version and Commit are injected at build time with -ldflags. Keep the
// defaults usable for local `go run` builds.
var (
	Version = "0.5.12"
	Commit  = "unknown"
)

// String returns a human-readable build identifier.
func String() string {
	if Commit == "" || Commit == "unknown" {
		return Version
	}
	return Version + " (" + Commit + ")"
}


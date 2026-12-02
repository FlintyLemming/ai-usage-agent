package version

import (
	"fmt"
	"runtime"
	"strings"
)

// Version is set at build time via -ldflags "-X github.com/FlintyLemming/ai-usage-agent/internal/version.Version=...".
var Version = "dev"

// Platform returns the canonical platform identifier (<goos>-<goarch>).
func Platform() string {
	return runtime.GOOS + "-" + runtime.GOARCH
}

// UserAgent returns the HTTP User-Agent string for this agent build.
func UserAgent() string {
	return fmt.Sprintf("ai-usage-reporter/%s (%s)", Version, Platform())
}

// String returns the human-readable version banner.
func String() string {
	return fmt.Sprintf("ai-usage-reporter %s (%s)", Version, Platform())
}

// Normalize strips whitespace and any leading "v" prefix from a version string.
func Normalize(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	return strings.TrimSpace(v)
}

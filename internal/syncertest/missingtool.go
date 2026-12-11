package syncertest

import (
	"os"
	"testing"
)

// SkipOrFailInCI skips the test, or fails it when the CI environment
// variable is "true". Use it when a tool an interop test needs is missing.
// A local run may lack that tool. CI must not, or the test would pass
// without checking anything.
func SkipOrFailInCI(tb testing.TB, format string, args ...any) {
	tb.Helper()
	if os.Getenv("CI") == "true" {
		tb.Fatalf(format, args...)
	}
	tb.Skipf(format, args...)
}

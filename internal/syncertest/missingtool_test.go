package syncertest

import (
	"testing"
)

type recordingTB struct {
	testing.TB

	fatal, skip bool
}

func (r *recordingTB) Helper()               {}
func (r *recordingTB) Fatalf(string, ...any) { r.fatal = true }
func (r *recordingTB) Skipf(string, ...any)  { r.skip = true }

func TestSkipOrFailInCI(t *testing.T) {
	for _, tc := range []struct {
		ci        string
		wantFatal bool
	}{
		{"true", true},
		{"", false},
		{"false", false},
	} {
		t.Run("CI="+tc.ci, func(t *testing.T) {
			t.Setenv("CI", tc.ci)
			r := &recordingTB{TB: t}
			SkipOrFailInCI(r, "tool missing")
			if r.fatal != tc.wantFatal || (!tc.wantFatal && !r.skip) {
				t.Errorf("fatal %v, skip %v: want fatal %v", r.fatal, r.skip, tc.wantFatal)
			}
		})
	}
}

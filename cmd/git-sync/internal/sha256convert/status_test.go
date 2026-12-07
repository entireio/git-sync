package sha256convert

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeClock advances by step on every reading, so each phase takes step.
func fakeClock(step time.Duration) func() time.Time {
	now := time.Unix(1700000000, 0)
	return func() time.Time {
		now = now.Add(step)
		return now
	}
}

func newTestStatus(step time.Duration) (*status, *bytes.Buffer) {
	var buf bytes.Buffer
	s := newStatus(&buf, false)
	s.now = fakeClock(step)
	return s, &buf
}

func TestStatus_PhaseLines(t *testing.T) {
	t.Parallel()
	s, buf := newTestStatus(1500 * time.Millisecond)

	s.begin("Fetching", nil).done("Fetched 3 refs from https://example.com/r.git")
	s.begin("Writing refs", nil).done("Wrote 3 refs")

	want := "✓ Fetched 3 refs from https://example.com/r.git (1.5s)\n" +
		"✓ Wrote 3 refs (1.5s)\n"
	if got := buf.String(); got != want {
		t.Errorf("output:\n%s\nwant:\n%s", got, want)
	}
}

func TestStatus_OmitsTimeForQuickPhases(t *testing.T) {
	t.Parallel()
	s, buf := newTestStatus(20 * time.Millisecond)

	s.begin("Writing refs", nil).done("Wrote 3 refs")

	if got, want := buf.String(), "✓ Wrote 3 refs\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestStatus_AbortMarksOpenPhase(t *testing.T) {
	t.Parallel()
	s, buf := newTestStatus(2 * time.Second)

	s.begin("Fetching 3 refs", nil)
	s.abort(errors.New("boom"))
	s.abort(errors.New("reported once"))

	if got, want := buf.String(), "✗ Fetching 3 refs (2.0s)\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestStatus_AbortWithoutOpenPhaseIsQuiet(t *testing.T) {
	t.Parallel()
	s, buf := newTestStatus(time.Second)

	s.begin("Fetching", nil).done("Fetched")
	buf.Reset()
	s.abort(errors.New("boom"))
	s.abort(nil)

	if buf.Len() != 0 {
		t.Errorf("abort printed %q with no open phase", buf.String())
	}
}

func TestStatus_Checks(t *testing.T) {
	t.Parallel()
	s, buf := newTestStatus(time.Second)

	s.checks([]Check{
		{Name: checkConfig, OK: true, Detail: "extensions.objectformat = sha256"},
		{Name: checkHEAD, OK: true, Skipped: true, Detail: "tags-only conversion"},
		{Name: checkFsck, OK: false, Detail: "error: bad object\nfatal: broken"},
	})

	want := "    ✓ config           extensions.objectformat = sha256\n" +
		"    ○ HEAD             tags-only conversion\n" +
		"    ✗ git fsck --full  error: bad object\n" +
		"                       fatal: broken\n"
	if got := buf.String(); got != want {
		t.Errorf("output:\n%s\nwant:\n%s", got, want)
	}
}

func TestStatus_ColorOnlyWhenEnabled(t *testing.T) {
	t.Parallel()
	s, buf := newTestStatus(time.Second)
	s.color = true

	s.begin("Fetching", nil).done("Fetched")

	if got, want := buf.String(), "\x1b[32m✓\x1b[0m Fetched \x1b[2m(1.0s)\x1b[0m\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestFormatElapsed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   time.Duration
		want string
	}{
		{1234 * time.Millisecond, "1.2s"},
		{9949 * time.Millisecond, "9.9s"},
		{42 * time.Second, "42s"},
		{3*time.Minute + 5*time.Second, "3m05s"},
		{2*time.Hour + 3*time.Minute + 4*time.Second, "2h03m04s"},
	}
	for _, tt := range tests {
		if got := formatElapsed(tt.in); got != tt.want {
			t.Errorf("formatElapsed(%s) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestFormatCount(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   int
		want string
	}{
		{0, "0"},
		{999, "999"},
		{1000, "1,000"},
		{32651, "32,651"},
		{10_000_000, "10,000,000"},
	}
	for _, tt := range tests {
		if got := formatCount(tt.in); got != tt.want {
			t.Errorf("formatCount(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestPlural(t *testing.T) {
	t.Parallel()
	if got := plural(1, "ref", "refs"); got != "1 ref" {
		t.Errorf("plural(1) = %q", got)
	}
	if got := plural(1872, "ref", "refs"); got != "1,872 refs" {
		t.Errorf("plural(1872) = %q", got)
	}
}

func TestResultLines(t *testing.T) {
	t.Parallel()
	sha1 := strings.Repeat("a", 40)
	sha256 := strings.Repeat("b", 64)
	res := Result{
		SourceURL:       "https://github.com/go-git/go-git.git",
		TargetURL:       "entire://example.test/org/repo",
		Protocol:        "v2",
		RefsConverted:   154,
		RefsPushed:      155,
		Counts:          Counts{Blobs: 13785, Trees: 14160, Commits: 4706},
		Head:            &Head{Ref: "refs/heads/main", SHA1: sha1, SHA256: sha256},
		OriginNotesRef:  "refs/notes/sha1-origin",
		SkippedPullRefs: 1872,
	}

	want := []string{
		"source   https://github.com/go-git/go-git.git (protocol v2)",
		"target   entire://example.test/org/repo",
		"objects  13,785 blobs, 14,160 trees, 4,706 commits, 0 tags",
		"refs     154 refs converted, 155 pushed",
		"HEAD     refs/heads/main",
		"         sha1    " + sha1,
		"         sha256  " + sha256,
		"notes    refs/notes/sha1-origin maps each commit to its SHA1: git notes --ref=sha1-origin show <sha256>",
		"skipped  1,872 pull/merge-request refs (refs/pull/*, refs/pull-requests/*, refs/merge-requests/*). Pass --include-pull-refs to convert them.",
	}
	if got := res.Lines(); !slices.Equal(got, want) {
		t.Errorf("Lines():\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestResultLines_FailedEarly(t *testing.T) {
	t.Parallel()
	got := Result{SourceURL: "https://example.com/r.git"}.Lines()
	if want := []string{"source  https://example.com/r.git"}; !slices.Equal(got, want) {
		t.Errorf("Lines() = %q, want %q", got, want)
	}
}

func TestRun_VerifyTipsRefusesRewriteMessages(t *testing.T) {
	t.Parallel()
	_, err := Run(t.Context(), Request{
		SourceURL:       "http://example.invalid/repo.git",
		TargetDir:       filepath.Join(t.TempDir(), "out"),
		VerifyTips:      true,
		RewriteMessages: true,
		Out:             io.Discard,
	})
	if err == nil || !strings.Contains(err.Error(), "--verify-tips") {
		t.Fatalf("Run = %v, want a refusal naming --verify-tips", err)
	}
}

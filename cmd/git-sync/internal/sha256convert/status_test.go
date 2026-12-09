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
	"unicode/utf8"

	"github.com/go-git/go-git/v6/plumbing"

	"entire.io/entire/git-sync/internal/planner"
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
		Refs:            RefCounts{Branches: 53, Tags: 100, AnnotatedTags: 2, Other: 1},
		RefsPushed:      155,
		pushRan:         true,
		Counts:          Counts{Blobs: 13785, Trees: 14160, Commits: 4706},
		Head:            &Head{Ref: "refs/heads/main", SHA1: sha1, SHA256: sha256},
		OriginNotesRef:  "refs/notes/sha1-origin",
		SkippedPullRefs: 1872,
	}

	want := []string{
		"source   https://github.com/go-git/go-git.git (protocol v2)",
		"target   entire://example.test/org/repo",
		"objects  13,785 blobs, 14,160 trees, 4,706 commits, 0 annotated tags",
		"refs     154 converted: 53 branches, 100 tags (98 lightweight, 2 annotated), 1 other ref",
		"         155 pushed",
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

func TestResultLines_NoPushRowBeforePush(t *testing.T) {
	t.Parallel()
	res := Result{
		SourceURL:     "https://example.com/r.git",
		TargetURL:     "https://example.com/new.git",
		RefsConverted: 1,
		Refs:          RefCounts{Branches: 1},
		Counts:        Counts{Blobs: 1, Trees: 1, Commits: 1},
	}
	for _, line := range res.Lines() {
		if strings.Contains(line, "pushed") {
			t.Errorf("Lines() reports a push that never ran: %q", line)
		}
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

func TestCountRefs(t *testing.T) {
	t.Parallel()
	annotated := plumbing.NewHash(strings.Repeat("1", 40))
	commit := plumbing.NewHash(strings.Repeat("2", 40))
	desired := map[plumbing.ReferenceName]planner.DesiredRef{}
	for name, h := range map[plumbing.ReferenceName]plumbing.Hash{
		"refs/heads/main":        commit,
		"refs/heads/dev":         commit,
		"refs/tags/v1":           annotated,
		"refs/tags/v0":           commit,
		"refs/tags/v0.1":         commit,
		"refs/notes/commits":     commit,
		"refs/changes/01/1/head": commit,
	} {
		desired[name] = planner.DesiredRef{SourceRef: name, TargetRef: name, SourceHash: h}
	}
	reachable := map[plumbing.Hash]plumbing.ObjectType{annotated: plumbing.TagObject, commit: plumbing.CommitObject}

	want := RefCounts{Branches: 2, Tags: 3, AnnotatedTags: 1, Other: 2}
	if got := countRefs(desired, reachable); got != want {
		t.Errorf("countRefs = %+v, want %+v", got, want)
	}
}

func TestRefCountsString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   RefCounts
		want string
	}{
		{RefCounts{Branches: 1}, "1 branch"},
		{RefCounts{Branches: 2, Tags: 1}, "2 branches, 1 tag (1 lightweight)"},
		{RefCounts{Branches: 2, Tags: 3, AnnotatedTags: 3}, "2 branches, 3 tags (3 annotated)"},
		{RefCounts{Tags: 4, AnnotatedTags: 1, Other: 3}, "4 tags (3 lightweight, 1 annotated), 3 other refs"},
	}
	for _, tt := range tests {
		if got := tt.in.String(); got != tt.want {
			t.Errorf("%+v.String() = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestRun_QuietSilencesStatus(t *testing.T) {
	t.Parallel()
	for _, quiet := range []bool{false, true} {
		var buf bytes.Buffer
		_, err := Run(t.Context(), Request{
			SourceURL: "http://example.invalid/repo.git",
			TargetURL: "http://127.0.0.1:1/target.git",
			Quiet:     quiet,
			Out:       &buf,
		})
		if err == nil {
			t.Fatalf("quiet=%v: Run reached an unreachable target", quiet)
		}
		if quiet && buf.Len() != 0 {
			t.Errorf("quiet run printed status lines:\n%s", buf.String())
		}
		if !quiet && !strings.Contains(buf.String(), "✗ Checking http://127.0.0.1:1/target.git") {
			t.Errorf("status output = %q, want the failed step", buf.String())
		}
	}
}

func TestStatus_RunningLine(t *testing.T) {
	t.Parallel()
	url := "https://example.com/" + strings.Repeat("a", 100) + ".git"
	tests := []struct {
		name   string
		width  int
		label  string
		counts string
		want   string
	}{
		{"no counts, no colon", 0, "Verifying", "", "⠋ Verifying (3.2s)"},
		{"counts", 0, "Converting", "10 / 20", "⠋ Converting: 10 / 20 (3.2s)"},
		{"fits", 40, "Pushing", "", "⠋ Pushing (3.2s)"},
		{"cut to width", 40, "Pushing to " + url, "", "⠋ Pushing to https://example.co… (3.2s)"},
		{"too narrow for the body", 10, "Pushing", "", "⠋  (3.2s)"},
	}
	for _, tt := range tests {
		s, _ := newTestStatus(time.Second)
		s.width = func() int { return tt.width }
		got := s.runningLine("⠋", tt.label, tt.counts, 3200*time.Millisecond)
		if got != tt.want {
			t.Errorf("%s: runningLine = %q, want %q", tt.name, got, tt.want)
		}
		if tt.width > 0 && utf8.RuneCountInString(got) >= tt.width {
			t.Errorf("%s: line of %d columns does not fit in %d", tt.name, utf8.RuneCountInString(got), tt.width)
		}
	}
}

func TestStatus_Note(t *testing.T) {
	t.Parallel()
	s, buf := newTestStatus(time.Second)
	s.note("signing refs/tags/converted/main")
	if got, want := buf.String(), "    signing refs/tags/converted/main\n"; got != want {
		t.Errorf("note wrote %q, want %q", got, want)
	}
}

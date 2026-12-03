package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"entire.io/entire/git-sync/unstable"
)

func TestSummarizeRuns(t *testing.T) {
	runs := []runSummary{
		{
			WallMillis: 100,
			Result: unstable.Result{
				RelayMode: "bootstrap",
				Batching:  false,
				Measurement: unstable.Measurement{
					ElapsedMillis:      90,
					PeakAllocBytes:     10,
					PeakHeapInuseBytes: 20,
					TotalAllocBytes:    30,
					GCCount:            1,
				},
			},
		},
		{
			WallMillis: 140,
			Result: unstable.Result{
				RelayMode:         "bootstrap-batch",
				Batching:          true,
				BatchCount:        3,
				PlannedBatchCount: 4,
				Measurement: unstable.Measurement{
					ElapsedMillis:      130,
					PeakAllocBytes:     50,
					PeakHeapInuseBytes: 60,
					TotalAllocBytes:    70,
					GCCount:            2,
				},
			},
		},
		{
			Error: "boom",
		},
	}

	got := summarizeRuns(runs)
	if got.SuccessfulRuns != 2 || got.FailedRuns != 1 {
		t.Fatalf("unexpected run counts: %+v", got)
	}
	if got.MinWallMillis != 100 || got.MaxWallMillis != 140 {
		t.Fatalf("unexpected wall bounds: %+v", got)
	}
	if got.AvgWallMillis != 120 {
		t.Fatalf("unexpected avg wall: %+v", got)
	}
	if got.MinSyncElapsedMillis != 90 || got.MaxSyncElapsedMillis != 130 {
		t.Fatalf("unexpected elapsed bounds: %+v", got)
	}
	if got.AvgSyncElapsedMillis != 110 {
		t.Fatalf("unexpected avg elapsed: %+v", got)
	}
	if got.BatchedRuns != 1 {
		t.Fatalf("unexpected batched run count: %+v", got)
	}
	if got.MinBatchCount != 3 || got.MaxBatchCount != 3 || got.AvgBatchCount != 3 {
		t.Fatalf("unexpected batch count summary: %+v", got)
	}
	if got.MinPlannedBatchCount != 4 || got.MaxPlannedBatchCount != 4 || got.AvgPlannedBatchCount != 4 {
		t.Fatalf("unexpected planned batch count summary: %+v", got)
	}
	if got.MaxPeakAllocBytes != 50 || got.MaxPeakHeapInuseBytes != 60 || got.MaxTotalAllocBytes != 70 || got.MaxGCCount != 2 {
		t.Fatalf("unexpected maxima: %+v", got)
	}
	if len(got.RelayModes) != 2 || got.RelayModes[0] != "bootstrap" || got.RelayModes[1] != "bootstrap-batch" {
		t.Fatalf("unexpected relay modes: %+v", got.RelayModes)
	}
}

// When every run fails there are no measurements, so the "unset" -1 sentinels
// must be cleared rather than leaking into the (JSON) report.
func TestSummarizeRunsAllFailedHasNoSentinels(t *testing.T) {
	runs := []runSummary{{Index: 1, Error: "boom"}, {Index: 2, Error: "kaboom"}}

	got := summarizeRuns(runs)
	if got.SuccessfulRuns != 0 || got.FailedRuns != 2 {
		t.Fatalf("unexpected counts: %+v", got)
	}
	if got.MinWallMillis != 0 || got.MinSyncElapsedMillis != 0 ||
		got.MinBatchCount != 0 || got.MinPlannedBatchCount != 0 {
		t.Fatalf("expected sentinels cleared to 0, got %+v", got)
	}

	data, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if bytes.Contains(data, []byte("-1")) {
		t.Fatalf("the -1 sentinel leaked into JSON: %s", data)
	}
}

func TestNormalizeRepoURL(t *testing.T) {
	got, err := normalizeRepoURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("normalizeRepoURL: %v", err)
	}
	if got != "https://example.com/repo.git" {
		t.Fatalf("unexpected url: %s", got)
	}
}

// The report is printed even when every run fails, so a credential in the
// source URL's userinfo must not reach it in either output format.
func TestRunReportDoesNotLeakCredentials(t *testing.T) {
	const secret = "s3cr3t-token-value"
	sourceURL := "http://user:" + secret + "@127.0.0.1:1/repo.git"

	tests := []struct {
		name  string
		extra []string
	}{
		{name: "text"},
		{name: "json", extra: []string{"--json"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"--source-url", sourceURL, "--work-dir", t.TempDir(), "--repeat", "1"}, tt.extra...)
			var runErr error
			stdout, stderr, err := captureOutput(func() {
				runErr = run(context.Background(), args)
			})
			if err != nil {
				t.Fatalf("capture output: %v", err)
			}
			if runErr == nil {
				t.Fatal("expected the run against an unreachable source to fail")
			}
			if !strings.Contains(stdout, "127.0.0.1:1/repo.git") {
				t.Fatalf("expected the report on stdout, got:\n%s", stdout)
			}
			stderr += fmt.Sprintf("error: %v\n", runErr)

			if strings.Contains(stdout, secret) {
				t.Errorf("stdout leaks the credential:\n%s", stdout)
			}
			if strings.Contains(stderr, secret) {
				t.Errorf("stderr leaks the credential:\n%s", stderr)
			}
		})
	}
}

// captureOutput runs fn with os.Stdout and os.Stderr redirected and returns
// what it wrote to each.
func captureOutput(fn func()) (string, string, error) {
	oldOut, oldErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		return "", "", err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		return "", "", err
	}
	os.Stdout, os.Stderr = outW, errW
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()

	var outBuf, errBuf bytes.Buffer
	outDone := make(chan error, 1)
	errDone := make(chan error, 1)
	go func() { _, err := io.Copy(&outBuf, outR); outDone <- err }()
	go func() { _, err := io.Copy(&errBuf, errR); errDone <- err }()

	fn()
	_ = outW.Close()
	_ = errW.Close()
	if err := <-outDone; err != nil {
		return "", "", err
	}
	if err := <-errDone; err != nil {
		return "", "", err
	}
	return outBuf.String(), errBuf.String(), nil
}

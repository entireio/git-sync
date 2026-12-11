package syncer

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"entire.io/entire/git-sync/internal/gitproto"
)

const (
	haveCapCheckpointRef     = "refs/heads/entire/checkpoints/v1"
	haveCapCheckpointCommits = 60
)

// A ref whose history shares nothing with main, updated on a target with
// more refs ahead of it than a fetch offers as haves. Its own old tip has to
// be among the haves, or the source sends its whole history again. Before
// the haves of changed refs went first, one new checkpoint resent every
// earlier one.
func TestRun_GitHTTPBackendSyncIndependentHistoryPastHaveCap(t *testing.T) {
	t.Parallel()
	if os.Getenv(gitHTTPBackendEnv) == "" {
		t.Skip("set GITSYNC_E2E_GIT_HTTP_BACKEND=1 to run git-http-backend integration test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available: %v", err)
	}

	for _, mode := range []string{modeSync, modeReplicate} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			sourceBare := filepath.Join(root, "source.git")
			targetBare := filepath.Join(root, "target.git")
			runGit(t, root, "init", "--bare", sourceBare)
			runGit(t, root, "init", "--bare", targetBare)
			runGit(t, targetBare, "config", "http.receivepack", "true")
			fastImport(t, sourceBare, haveCapSourceStream())

			server := newGitHTTPBackendServer(t, root)
			defer server.Close()
			cfg := Config{
				Source: Endpoint{URL: server.RepoURL("source.git")},
				Target: Endpoint{URL: server.RepoURL("target.git")},
				Mode:   mode,
			}
			if _, err := Run(context.Background(), cfg); err != nil {
				t.Fatalf("seed: %v\n%s", err, server.Stderr())
			}
			assertGitRefEqual(t, sourceBare, targetBare, haveCapCheckpointRef)

			fastImport(t, sourceBare, haveCapCheckpointStream(haveCapCheckpointCommits, 1, haveCapCheckpointRef+"^0"))
			result, err := Run(context.Background(), cfg)
			if err != nil {
				t.Fatalf("sync new checkpoint: %v\n%s", err, server.Stderr())
			}
			if result.Pushed != 1 || !result.Relay {
				t.Fatalf("result = %+v, want one ref relayed", result)
			}
			assertGitRefEqual(t, sourceBare, targetBare, haveCapCheckpointRef)

			// The new checkpoint is a commit, its tree, the 0/ subtree and
			// two blobs. The whole history would be five times as many
			// objects as there are checkpoints.
			if got := packObjectCount(t, server.LastPack(t, "target.git")); got > 5 {
				t.Fatalf("pack holds %d objects, want at most 5 for one new checkpoint", got)
			}
		})
	}
}

// haveCapSourceStream is a fast-import stream for a main branch, more
// branches than gitproto.MaxHaves whose names sort ahead of the checkpoint
// ref, each at a commit of its own, and a checkpoint history that shares
// nothing with main.
func haveCapSourceStream() string {
	var b strings.Builder
	b.WriteString("blob\nmark :1\n" + fastImportData("main\n"))
	b.WriteString("commit refs/heads/main\nmark :2\n" + fastImportCommitter(0) + fastImportData("main") + "M 100644 :1 README.md\n\n")
	for i := range gitproto.MaxHaves + 44 {
		fmt.Fprintf(&b, "commit refs/heads/a/%03d\n%s%sfrom :2\n\n", i, fastImportCommitter(i+1), fastImportData(fmt.Sprintf("branch %d", i)))
	}
	b.WriteString(haveCapCheckpointStream(0, haveCapCheckpointCommits, ""))
	return b.String()
}

// haveCapCheckpointStream adds count checkpoint commits numbered from first.
// Each has a metadata file and a transcript under 0/, both unique. The first
// commit builds on from, or starts the history when from is empty.
func haveCapCheckpointStream(first, count int, from string) string {
	var b strings.Builder
	for i := first; i < first+count; i++ {
		transcript := strings.Repeat(fmt.Sprintf("checkpoint %d line\n", i), 64)
		fmt.Fprintf(&b, "commit %s\n%s%s", haveCapCheckpointRef, fastImportCommitter(1000+i), fastImportData(fmt.Sprintf("checkpoint %d", i)))
		if i == first && from != "" {
			fmt.Fprintf(&b, "from %s\n", from)
		}
		b.WriteString("M 100644 inline metadata.json\n" + fastImportData(fmt.Sprintf(`{"checkpoint":%d}`, i)))
		b.WriteString("M 100644 inline 0/full.jsonl\n" + fastImportData(transcript) + "\n")
	}
	return b.String()
}

func fastImportCommitter(n int) string {
	return fmt.Sprintf("committer git-sync test <git-sync@example.com> %d +0000\n", 1700000000+n)
}

func fastImportData(s string) string {
	return fmt.Sprintf("data %d\n%s\n", len(s), s)
}

func fastImport(t *testing.T, gitDir, stream string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "fast-import", "--quiet")
	cmd.Dir = gitDir
	cmd.Stdin = strings.NewReader(stream)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git fast-import: %v\n%s", err, out)
	}
}

// packObjectCount reads the object count from a pack header.
func packObjectCount(t *testing.T, pack []byte) uint32 {
	t.Helper()
	if len(pack) < 12 || !bytes.HasPrefix(pack, []byte("PACK")) {
		t.Fatalf("not a pack: %q", pack[:min(len(pack), 12)])
	}
	return binary.BigEndian.Uint32(pack[8:12])
}

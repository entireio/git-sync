package syncer

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
				MaxHaves: gitproto.RecommendedMaxHaves,
				Source:   Endpoint{URL: server.RepoURL("source.git")},
				Target:   Endpoint{URL: server.RepoURL("target.git")},
				Mode:     mode,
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
// branches than gitproto.RecommendedMaxHaves whose names sort ahead of the checkpoint
// ref, each at a commit of its own, and a checkpoint history that shares
// nothing with main.
func haveCapSourceStream() string {
	var b strings.Builder
	b.WriteString("blob\nmark :1\n" + fastImportData("main\n"))
	b.WriteString("commit refs/heads/main\nmark :2\n" + fastImportCommitter(0) + fastImportData("main") + "M 100644 :1 README.md\n\n")
	for i := range gitproto.RecommendedMaxHaves + 44 {
		fmt.Fprintf(&b, "commit refs/heads/a/%03d\n%s%sfrom :2\n\n", i, fastImportCommitter(i+1), fastImportData(fmt.Sprintf("branch %d", i)))
	}
	b.WriteString(haveCapCheckpointStream(0, haveCapCheckpointCommits, ""))
	return b.String()
}

// haveCapCheckpointStream adds count commits numbered from first to the
// checkpoint ref, as checkpointStream does.
func haveCapCheckpointStream(first, count int, from string) string {
	return checkpointStream(haveCapCheckpointRef, first, count, from, 0)
}

// checkpointStream adds count checkpoint commits numbered from first to ref.
// Each has a metadata file and a transcript under 0/, both unique to ref and
// commit, and pad bytes of incompressible data under 0/ when pad is positive.
// The first commit builds on from, or starts a history of its own when from
// is empty.
func checkpointStream(ref string, first, count int, from string, pad int) string {
	var b strings.Builder
	for i := first; i < first+count; i++ {
		transcript := strings.Repeat(fmt.Sprintf("%s checkpoint %d line\n", ref, i), 64)
		fmt.Fprintf(&b, "commit %s\n%s%s", ref, fastImportCommitter(1000+i), fastImportData(fmt.Sprintf("%s checkpoint %d", ref, i)))
		if i == first && from != "" {
			fmt.Fprintf(&b, "from %s\n", from)
		}
		b.WriteString("M 100644 inline metadata.json\n" + fastImportData(fmt.Sprintf(`{"ref":%q,"checkpoint":%d}`, ref, i)))
		b.WriteString("M 100644 inline 0/full.jsonl\n" + fastImportData(transcript))
		if pad > 0 {
			b.WriteString("M 100644 inline 0/attachment.bin\n" + fastImportData(seededBlob(ref+strconv.Itoa(i), pad)))
		}
		b.WriteString("\n")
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

// Branches the target already holds at the source's hash are not wanted by
// the planning fetch. Wanting them sent the history of every one whose tip
// fell past the capped haves, which went over a small object limit before
// anything was pushed.
func TestRun_GitHTTPBackendSyncPlanningSkipsUnchangedBranches(t *testing.T) {
	t.Parallel()
	if os.Getenv(gitHTTPBackendEnv) == "" {
		t.Skip("set GITSYNC_E2E_GIT_HTTP_BACKEND=1 to run git-http-backend integration test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available: %v", err)
	}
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
		MaxHaves: gitproto.RecommendedMaxHaves,
		Source:   Endpoint{URL: server.RepoURL("source.git")},
		Target:   Endpoint{URL: server.RepoURL("target.git")},
	}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("seed: %v\n%s", err, server.Stderr())
	}

	fastImport(t, sourceBare, "commit refs/heads/main\n"+fastImportCommitter(5000)+fastImportData("main again")+
		"from refs/heads/main^0\nM 100644 inline README.md\n"+fastImportData("main again\n")+"\n")
	cfg.MaterializedMaxObjects = 10
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("sync one new commit on main: %v\n%s", err, server.Stderr())
	}
	if result.Pushed != 1 {
		t.Fatalf("result = %+v, want main pushed", result)
	}
	assertGitRefEqual(t, sourceBare, targetBare, "refs/heads/main")
}

// A merge of a branch the target already holds needs none of that branch's
// objects. Its tip has to be offered before the source decides what to
// send, even when its name sorts behind many others, or its history comes
// along again and the pack goes over the limit.
func TestRun_GitHTTPBackendSyncMergeOfHeldBranchStaysSmall(t *testing.T) {
	t.Parallel()
	if os.Getenv(gitHTTPBackendEnv) == "" {
		t.Skip("set GITSYNC_E2E_GIT_HTTP_BACKEND=1 to run git-http-backend integration test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available: %v", err)
	}
	const maxPack = 1 << 20

	for _, mode := range []string{modeSync, modeReplicate} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			sourceBare := filepath.Join(root, "source.git")
			targetBare := filepath.Join(root, "target.git")
			runGit(t, root, "init", "--bare", sourceBare)
			runGit(t, root, "init", "--bare", targetBare)
			runGit(t, targetBare, "config", "http.receivepack", "true")
			fastImport(t, sourceBare, mergeSourceStream(2*maxPack))

			server := newGitHTTPBackendServer(t, root)
			defer server.Close()
			cfg := Config{
				MaxHaves: gitproto.RecommendedMaxHaves,
				Source:   Endpoint{URL: server.RepoURL("source.git")},
				Target:   Endpoint{URL: server.RepoURL("target.git")},
				Mode:     mode,
			}
			if _, err := Run(context.Background(), cfg); err != nil {
				t.Fatalf("seed: %v\n%s", err, server.Stderr())
			}

			fastImport(t, sourceBare, "commit refs/heads/main\n"+fastImportCommitter(5000)+fastImportData("merge topic")+
				"from refs/heads/main^0\nmerge refs/heads/zz/topic^0\nM 100644 inline big.bin\n"+fastImportData(mergeTopicBlob(2*maxPack))+"\n")
			cfg.MaxPackBytes = maxPack
			if _, err := Run(context.Background(), cfg); err != nil {
				t.Fatalf("sync the merge: %v\n%s", err, server.Stderr())
			}
			assertGitRefEqual(t, sourceBare, targetBare, "refs/heads/main")
			if got := packObjectCount(t, server.LastPack(t, "target.git")); got > 3 {
				t.Fatalf("pack holds %d objects, want at most 3 for the merge commit", got)
			}
		})
	}
}

// mergeSourceStream is a fast-import stream for main, twenty branches that
// sort ahead of zz/topic, and zz/topic itself, which adds an incompressible
// blob of size bytes on top of main.
func mergeSourceStream(size int) string {
	var b strings.Builder
	b.WriteString("blob\nmark :1\n" + fastImportData("main\n"))
	b.WriteString("commit refs/heads/main\nmark :2\n" + fastImportCommitter(0) + fastImportData("main") + "M 100644 :1 README.md\n\n")
	for i := range 20 {
		fmt.Fprintf(&b, "commit refs/heads/b/%02d\n%s%sfrom :2\n\n", i, fastImportCommitter(i+1), fastImportData(fmt.Sprintf("branch %d", i)))
	}
	fmt.Fprintf(&b, "commit refs/heads/zz/topic\n%s%sfrom :2\nM 100644 inline big.bin\n%s\n",
		fastImportCommitter(100), fastImportData("topic"), fastImportData(mergeTopicBlob(size)))
	return b.String()
}

func mergeTopicBlob(size int) string {
	return seededBlob("", size)
}

// seededBlob is size bytes of incompressible data that differ for each seed.
func seededBlob(seed string, size int) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(seed))
	rng := rand.New(rand.NewPCG(1, 2^h.Sum64()))
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte(rng.Uint32())
	}
	return string(buf)
}

// A new branch builds on the source's default branch, whatever its name.
// With more branches sorting ahead of that branch than a fetch offers as
// haves, its tip has to be offered anyway, or the source sends its history
// again and the pack goes over the limit.
func TestRun_GitHTTPBackendSyncBranchOffDefaultPastHaveCap(t *testing.T) {
	t.Parallel()
	if os.Getenv(gitHTTPBackendEnv) == "" {
		t.Skip("set GITSYNC_E2E_GIT_HTTP_BACKEND=1 to run git-http-backend integration test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available: %v", err)
	}
	const maxPack = 1 << 20

	for _, mode := range []string{modeSync, modeReplicate} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			sourceBare := filepath.Join(root, "source.git")
			targetBare := filepath.Join(root, "target.git")
			runGit(t, root, "init", "--bare", sourceBare)
			runGit(t, root, "init", "--bare", targetBare)
			runGit(t, targetBare, "config", "http.receivepack", "true")
			fastImport(t, sourceBare, defaultBranchSourceStream(2*maxPack))
			runGit(t, sourceBare, "symbolic-ref", "HEAD", "refs/heads/develop")

			server := newGitHTTPBackendServer(t, root)
			defer server.Close()
			cfg := Config{
				MaxHaves: gitproto.RecommendedMaxHaves,
				Source:   Endpoint{URL: server.RepoURL("source.git")},
				Target:   Endpoint{URL: server.RepoURL("target.git")},
				Mode:     mode,
			}
			if _, err := Run(context.Background(), cfg); err != nil {
				t.Fatalf("seed: %v\n%s", err, server.Stderr())
			}

			fastImport(t, sourceBare, "commit refs/heads/feature\n"+fastImportCommitter(5000)+fastImportData("feature")+
				"from refs/heads/develop^0\nM 100644 inline feature.txt\n"+fastImportData("feature\n")+"\n")
			cfg.MaxPackBytes = maxPack
			if _, err := Run(context.Background(), cfg); err != nil {
				t.Fatalf("sync the new branch: %v\n%s", err, server.Stderr())
			}
			assertGitRefEqual(t, sourceBare, targetBare, "refs/heads/feature")
			if got := packObjectCount(t, server.LastPack(t, "target.git")); got > 3 {
				t.Fatalf("pack holds %d objects, want at most 3 for the new commit", got)
			}
		})
	}
}

// defaultBranchSourceStream is a fast-import stream with no main or master.
// More branches than gitproto.RecommendedMaxHaves sort ahead of develop, each at a small
// commit of its own, and develop adds an incompressible blob of size bytes.
func defaultBranchSourceStream(size int) string {
	var b strings.Builder
	b.WriteString("blob\nmark :1\n" + fastImportData("root\n"))
	b.WriteString("commit refs/heads/a/root\nmark :2\n" + fastImportCommitter(0) + fastImportData("root") + "M 100644 :1 README.md\n\n")
	for i := range gitproto.RecommendedMaxHaves + 44 {
		fmt.Fprintf(&b, "commit refs/heads/a/%03d\n%s%sfrom :2\n\n", i, fastImportCommitter(i+1), fastImportData(fmt.Sprintf("branch %d", i)))
	}
	fmt.Fprintf(&b, "commit refs/heads/develop\n%s%sfrom :2\nM 100644 inline big.bin\n%s\n",
		fastImportCommitter(1000), fastImportData("develop"), fastImportData(mergeTopicBlob(size)))
	return b.String()
}

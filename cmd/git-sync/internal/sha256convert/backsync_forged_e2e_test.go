package sha256convert

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	gitsync "entire.io/entire/git-sync"
)

type forgedNoteRepos struct {
	origin, canonical, dev string
	// unrelated is a SHA1 commit the target holds that no converted commit
	// translates to.
	unrelated string
	client    *gitsync.Client
	req       gitsync.SyncRequest
}

// newForgedNoteRepos converts a SHA1 repository holding main and an
// unrelated branch, and clones the SHA256 result into dev.
func newForgedNoteRepos(t *testing.T) forgedNoteRepos {
	t.Helper()
	if os.Getenv(gitHTTPBackendEnv) == "" {
		t.Skipf("set %s=1 to run the SHA256 to SHA1 back-sync end-to-end test", gitHTTPBackendEnv)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git binary not available: %v", err)
	}

	const token = "back-sync-token"
	root := t.TempDir()
	r := forgedNoteRepos{
		origin:    filepath.Join(root, "origin.git"),
		canonical: filepath.Join(root, "canonical.git"),
		dev:       filepath.Join(root, "dev"),
	}
	seed := filepath.Join(root, "seed")
	gitAt(t, root, "", "init", "--bare", "--object-format=sha1", "--initial-branch=main", r.origin)
	gitAt(t, r.origin, "", "config", "http.receivepack", "true")
	configIdentity(t, r.origin)
	gitAt(t, root, "", "init", "-b", "main", seed)
	configIdentity(t, seed)
	mustWrite(t, filepath.Join(seed, "README"), "hello\n")
	gitAt(t, seed, "1700000000 +0000", "add", "README")
	gitAt(t, seed, "1700000000 +0000", "commit", "-m", "initial")
	gitAt(t, seed, "", "checkout", "-q", "--orphan", "other")
	mustWrite(t, filepath.Join(seed, "README"), "unrelated\n")
	gitAt(t, seed, "1700000100 +0000", "commit", "-qam", "unrelated")
	gitAt(t, seed, "", "push", r.origin, "main", "other")
	r.unrelated = revParse(t, r.origin, "refs/heads/other")

	srv := newReadOnlyOriginServer(t, gitBin, root, "origin.git", token)
	t.Cleanup(srv.Close)
	if _, err := Run(context.Background(), Request{SourceURL: srv.URL + "/origin.git", TargetDir: r.canonical, Out: io.Discard}); err != nil {
		t.Fatalf("convert-sha256: %v", err)
	}
	gitAt(t, r.canonical, "", "config", "http.receivepack", "true")
	configIdentity(t, r.canonical)
	gitAt(t, root, "", "clone", r.canonical, r.dev)
	configIdentity(t, r.dev)

	r.client = gitsync.New(gitsync.Options{
		HTTPClient: srv.Client(),
		Auth:       gitsync.StaticAuthProvider{Target: gitsync.EndpointAuth{Username: "git-sync", Token: token}},
	})
	r.req = gitsync.SyncRequest{
		Source: gitsync.Endpoint{URL: srv.URL + "/canonical.git"},
		Target: gitsync.Endpoint{URL: srv.URL + "/origin.git"},
		Policy: gitsync.SyncPolicy{Protocol: gitsync.ProtocolAuto},
	}
	return r
}

func (r forgedNoteRepos) pushFeature(t *testing.T, date string) {
	t.Helper()
	gitAt(t, r.dev, "", "checkout", "-q", "-B", "feature", "origin/main")
	mustWrite(t, filepath.Join(r.dev, "feature.txt"), "feature "+date+"\n")
	gitAt(t, r.dev, date, "add", "feature.txt")
	gitAt(t, r.dev, date, "commit", "-qm", "feature")
	gitAt(t, r.dev, "", "push", "-q", "origin", "feature")
}

func parentOf(t *testing.T, repo, rev string) string {
	t.Helper()
	return revParse(t, repo, rev+"^")
}

// TestBackSync_ForgedSourceNote has someone who can write the SHA256
// repository point the sha1-origin note of main at an unrelated SHA1 commit
// the target holds. The sync must not build new commits on that commit.
func TestBackSync_ForgedSourceNote(t *testing.T) {
	t.Parallel()
	r := newForgedNoteRepos(t)
	main256 := revParse(t, r.canonical, "refs/heads/main")
	gitAt(t, r.canonical, "", "notes", "--ref=refs/notes/sha1-origin", "add", "-f", "-m", r.unrelated, main256)
	r.pushFeature(t, "1700001000 +0000")

	req := r.req
	req.Scope = gitsync.RefScope{Branches: []string{"feature"}}
	_, err := r.client.Sync(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "does not convert back") {
		t.Fatalf("back-sync over a forged note: got %v, want a refusal naming the note", err)
	}
	assertRefAbsent(t, r.origin, "refs/heads/feature")

	req.Policy.TrustOriginNotes = true
	if _, err := r.client.Sync(context.Background(), req); err != nil {
		t.Fatalf("back-sync trusting the notes: %v", err)
	}
	if got := parentOf(t, r.origin, "refs/heads/feature"); got != r.unrelated {
		t.Fatalf("feature parent with TrustOriginNotes: got %s, want the noted %s", got, r.unrelated)
	}
}

// TestBackSync_ForgedTargetNote has someone who can write the SHA1
// repository move the sha256-origin note of a synced commit onto an
// unrelated commit. The sync translates that commit again instead.
func TestBackSync_ForgedTargetNote(t *testing.T) {
	t.Parallel()
	r := newForgedNoteRepos(t)
	mustWrite(t, filepath.Join(r.dev, "README"), "hello\nagain\n")
	gitAt(t, r.dev, "1700001000 +0000", "commit", "-qam", "post-cutover")
	gitAt(t, r.dev, "", "push", "-q", "origin", "main")
	req := r.req
	req.Scope = gitsync.RefScope{Branches: []string{"main"}}
	if _, err := r.client.Sync(context.Background(), req); err != nil {
		t.Fatalf("first back-sync: %v", err)
	}
	synced := revParse(t, r.origin, "refs/heads/main")
	synced256 := revParse(t, r.canonical, "refs/heads/main")
	gitAt(t, r.origin, "", "notes", "--ref=refs/notes/sha256-origin", "remove", synced)
	gitAt(t, r.origin, "", "notes", "--ref=refs/notes/sha256-origin", "add", "-f", "-m", synced256, r.unrelated)

	r.pushFeature(t, "1700002000 +0000")
	req.Scope = gitsync.RefScope{Branches: []string{"feature"}}
	if _, err := r.client.Sync(context.Background(), req); err != nil {
		t.Fatalf("back-sync over a forged target note: %v", err)
	}
	if got := parentOf(t, r.origin, "refs/heads/feature"); got != synced {
		t.Fatalf("feature parent: got %s, want %s, the translation of its SHA256 parent", got, synced)
	}
}

// TestBackSync_ForgedTargetNoteOnTip has someone who can write the SHA1
// repository note the target's main as the translation of the new SHA256
// tip. The sync must not take main as up to date.
func TestBackSync_ForgedTargetNoteOnTip(t *testing.T) {
	t.Parallel()
	r := newForgedNoteRepos(t)
	stale := revParse(t, r.origin, "refs/heads/main")
	mustWrite(t, filepath.Join(r.dev, "README"), "hello\nagain\n")
	gitAt(t, r.dev, "1700001000 +0000", "commit", "-qam", "post-cutover")
	gitAt(t, r.dev, "", "push", "-q", "origin", "main")
	tip256 := revParse(t, r.canonical, "refs/heads/main")
	gitAt(t, r.origin, "", "notes", "--ref=refs/notes/sha256-origin", "add", "-f", "-m", tip256, stale)

	req := r.req
	req.Scope = gitsync.RefScope{Branches: []string{"main"}}
	if _, err := r.client.Sync(context.Background(), req); err != nil {
		t.Fatalf("back-sync over a forged target note: %v", err)
	}
	if got := revParse(t, r.origin, "refs/heads/main"); got == stale {
		t.Fatalf("main stayed at %s, which the forged note names as the translation of %s", stale, tip256)
	}
	if got := parentOf(t, r.origin, "refs/heads/main"); got != stale {
		t.Fatalf("main parent: got %s, want %s", got, stale)
	}
}

// TestBackSync_ForgedSourceNoteOnTip has someone who can write the SHA256
// repository note its new main as the target's main. The sync must refuse
// the note and not report main as up to date.
func TestBackSync_ForgedSourceNoteOnTip(t *testing.T) {
	t.Parallel()
	r := newForgedNoteRepos(t)
	stale := revParse(t, r.origin, "refs/heads/main")
	mustWrite(t, filepath.Join(r.dev, "README"), "hello\nagain\n")
	gitAt(t, r.dev, "1700001000 +0000", "commit", "-qam", "post-cutover")
	gitAt(t, r.dev, "", "push", "-q", "origin", "main")
	tip256 := revParse(t, r.canonical, "refs/heads/main")
	gitAt(t, r.canonical, "", "notes", "--ref=refs/notes/sha1-origin", "add", "-f", "-m", stale, tip256)

	req := r.req
	req.Scope = gitsync.RefScope{Branches: []string{"main"}}
	_, err := r.client.Sync(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "does not convert back") {
		t.Fatalf("back-sync over a forged source note on the tip: got %v, want a refusal naming the note", err)
	}
}

// TestBackSync_ForgedSourceNoteOnGitlink has someone who can write the
// SHA256 repository note a submodule commit as a SHA1 commit the target
// holds. The sync must not write that commit as the gitlink of a new
// commit.
func TestBackSync_ForgedSourceNoteOnGitlink(t *testing.T) {
	t.Parallel()
	r := newForgedNoteRepos(t)
	sub := strings.Repeat("7", 64)
	gitAt(t, r.canonical, "", "notes", "--ref=refs/notes/sha1-origin", "add", "-f", "-m", r.unrelated, sub)
	gitAt(t, r.dev, "", "checkout", "-q", "-B", "feature", "origin/main")
	gitAt(t, r.dev, "", "update-index", "--add", "--cacheinfo", "160000,"+sub+",vendor")
	gitAt(t, r.dev, "1700001000 +0000", "commit", "-qm", "vendor")
	gitAt(t, r.dev, "", "push", "-q", "origin", "feature")

	req := r.req
	req.Scope = gitsync.RefScope{Branches: []string{"feature"}}
	_, err := r.client.Sync(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "does not convert back") {
		t.Fatalf("back-sync over a forged gitlink note: got %v, want a refusal naming the note", err)
	}
	assertRefAbsent(t, r.origin, "refs/heads/feature")
}

// TestBackSync_ForgedSourceNoteOnDivergedTip has someone who can write the
// SHA256 repository note an old converted commit as a commit written to the
// SHA1 repository directly. The old commit is a grandparent of the newest
// synced commit, so neither the translation nor the check of the seeds it
// uses reaches it. The sync must not take the direct commit as a
// translation and overwrite it.
func TestBackSync_ForgedSourceNoteOnDivergedTip(t *testing.T) {
	t.Parallel()
	r := newForgedNoteRepos(t)
	initial256 := revParse(t, r.canonical, "refs/heads/main")
	mustWrite(t, filepath.Join(r.dev, "README"), "hello\nagain\n")
	gitAt(t, r.dev, "1700001000 +0000", "commit", "-qam", "post-cutover")
	mustWrite(t, filepath.Join(r.dev, "README"), "hello\nagain\nonce more\n")
	gitAt(t, r.dev, "1700001500 +0000", "commit", "-qam", "post-cutover again")
	gitAt(t, r.dev, "", "push", "-q", "origin", "main")
	req := r.req
	req.Scope = gitsync.RefScope{Branches: []string{"main"}}
	if _, err := r.client.Sync(context.Background(), req); err != nil {
		t.Fatalf("first back-sync: %v", err)
	}

	tree := revParse(t, r.origin, "refs/heads/main^{tree}")
	direct := strings.TrimSpace(mustGitOutput(t, r.origin, "commit-tree", tree, "-p", "refs/heads/main", "-m", "written to the SHA1 repository"))
	gitAt(t, r.origin, "", "update-ref", "refs/heads/main", direct)
	mustWrite(t, filepath.Join(r.dev, "README"), "hello\nagain\nonce more\nand again\n")
	gitAt(t, r.dev, "1700002000 +0000", "commit", "-qam", "later")
	gitAt(t, r.dev, "", "push", "-q", "origin", "main")
	gitAt(t, r.canonical, "", "notes", "--ref=refs/notes/sha1-origin", "add", "-f", "-m", direct, initial256)

	if _, err := r.client.Sync(context.Background(), req); err == nil {
		t.Fatal("back-sync over a forged note on the target's diverged main: got no error, want a refusal")
	}
	if got := revParse(t, r.origin, "refs/heads/main"); got != direct {
		t.Fatalf("main: got %s, want the commit written directly, %s, left in place", got, direct)
	}
}

// TestBackSync_ForgedTargetNoteAliasesTip has someone who can write the
// SHA1 repository note the target's main as the translation of a blob. The
// source's notes still record main's real SHA256 commit. The sync must drop
// the forged note and update main.
func TestBackSync_ForgedTargetNoteAliasesTip(t *testing.T) {
	t.Parallel()
	r := newForgedNoteRepos(t)
	stale := revParse(t, r.origin, "refs/heads/main")
	blob := revParse(t, r.canonical, "refs/heads/main:README")
	gitAt(t, r.origin, "", "notes", "--ref=refs/notes/sha256-origin", "add", "-f", "-m", blob, stale)
	mustWrite(t, filepath.Join(r.dev, "README"), "hello\nagain\n")
	gitAt(t, r.dev, "1700001000 +0000", "commit", "-qam", "post-cutover")
	gitAt(t, r.dev, "", "push", "-q", "origin", "main")

	req := r.req
	req.Scope = gitsync.RefScope{Branches: []string{"main"}}
	if _, err := r.client.Sync(context.Background(), req); err != nil {
		t.Fatalf("back-sync over a forged target note on main: %v", err)
	}
	if got := parentOf(t, r.origin, "refs/heads/main"); got != stale {
		t.Fatalf("main parent: got %s, want %s", got, stale)
	}
}

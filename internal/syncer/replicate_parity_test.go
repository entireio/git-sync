package syncer

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Compare the wire work on identical target histories. In particular,
// creating a branch on a populated target is an ordinary incremental push,
// even when an empty target would have entered batched bootstrap.
func TestReplicateIncrementalParity(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("requires git")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	t.Setenv("GIT_AUTHOR_DATE", "1700000000 +0000")
	t.Setenv("GIT_COMMITTER_DATE", "1700000000 +0000")
	root := t.TempDir()
	source := filepath.Join(root, "source")
	runGit(t, root, "init", "-b", "main", source)
	runGit(t, source, "config", "uploadpack.allowFilter", "true")
	writeFile(t, filepath.Join(source, "file"), "seed")
	runGit(t, source, "add", "file")
	runGit(t, source, "commit", "-m", "seed")
	server := newGitHTTPBackendServer(t, root)
	defer server.Close()
	type route struct {
		threshold int
		resume    bool
	}
	routes := []route{{0, false}, {1, false}, {1024, true}}
	for i := range routes {
		name := fmt.Sprintf("target%d", i)
		runGit(t, root, "clone", "--bare", "--no-local", source, name)
		runGit(t, filepath.Join(root, name), "config", "http.receivepack", "true")
	}
	check := func(step string) {
		t.Helper()
		type work struct {
			requests, packBytes int
			sent, received      int64
			mode, reason        string
			pushed, deleted     int
		}
		var want work
		for i, r := range routes {
			name := fmt.Sprintf("target%d", i)
			cfg := Config{
				Source: Endpoint{URL: server.RepoURL("source")}, Target: Endpoint{URL: server.RepoURL(name)},
				Mode: modeReplicate, Prune: true, AllRefs: true, IncludeTags: true, ShowStats: true,
				BootstrapBatchThreshold: r.threshold, ResumePartialBootstrap: r.resume,
				OnProgress: func(ProgressEvent) { t.Error("unexpected bootstrap event") },
			}
			server.mu.Lock()
			delete(server.lastPack, name)
			server.mu.Unlock()
			got, err := Run(t.Context(), cfg)
			if err != nil {
				t.Fatalf("%s route=%+v: %v", step, r, err)
			}
			w := work{mode: got.RelayMode, reason: got.RelayReason, pushed: got.Pushed, deleted: got.Deleted}
			server.mu.Lock()
			w.packBytes = len(server.lastPack[name])
			server.mu.Unlock()
			for _, item := range got.Stats.Items {
				w.requests += item.Requests
				w.sent += item.RequestBytes
				w.received += item.ResponseBytes
			}
			if w.requests == 0 || got.Batching || got.Planning.BranchesTotal != 0 {
				t.Fatalf("%s: unexpected execution %+v", step, w)
			}
			if i == 0 {
				want = w
				t.Logf("%s %+v", step, w)
			} else if w != want {
				t.Fatalf("%s route=%+v got %+v want %+v", step, r, w, want)
			}
			refs := func(dir string) string { return runGit(t, dir, "for-each-ref", "--format=%(refname) %(objectname)") }
			if refs(source) != refs(filepath.Join(root, name)) {
				t.Fatalf("%s: refs differ on %s", step, name)
			}
		}
	}
	check("noop")
	writeFile(t, filepath.Join(source, "file"), "next")
	runGit(t, source, "commit", "-am", "next")
	check("advance")
	runGit(t, source, "branch", "feature")
	check("branch")
	runGit(t, source, "tag", "v1")
	check("tag")
	runGit(t, source, "branch", "-D", "feature")
	check("prune")
	runGit(t, source, "update-ref", "refs/heads/main", "main~1")
	runGit(t, source, "branch", "feature/child")
	runGit(t, source, "tag", "-d", "v1")
	check("mixed rewind, create and delete")
	check("converged")
}

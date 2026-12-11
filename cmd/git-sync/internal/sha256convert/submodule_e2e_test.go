package sha256convert

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"

	"entire.io/entire/git-sync/internal/syncertest"
)

// TestRun_RefusesSubmodule converts a repository whose only submodule sits
// on a side branch. The run fails naming it and leaves the target as it was.
func TestRun_RefusesSubmodule(t *testing.T) {
	if os.Getenv(gitHTTPBackendEnv) == "" {
		t.Skipf("set %s=1 to run the submodule end-to-end test", gitHTTPBackendEnv)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		syncertest.SkipOrFailInCI(t, "git binary not available: %v", err)
	}

	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	work := filepath.Join(root, "work")
	origin := filepath.Join(root, "origin.git")

	gitAt(t, root, "", "init", "-b", "main", sub)
	configIdentity(t, sub)
	gitAt(t, sub, "1700000000 +0000", "commit", "--allow-empty", "-m", "sub")
	subCommit := revParse(t, sub, "HEAD")

	gitAt(t, root, "", "init", "-b", "main", work)
	configIdentity(t, work)
	mustWrite(t, filepath.Join(work, "README"), "hello\n")
	gitAt(t, work, "1700000000 +0000", "add", "README")
	gitAt(t, work, "1700000000 +0000", "commit", "-m", "initial")
	gitAt(t, work, "", "switch", "-c", "feature")
	gitAt(t, work, "", "-c", "protocol.file.allow=always", "submodule", "add", sub, "vendor/sub")
	gitAt(t, work, "1700000100 +0000", "commit", "-m", "add submodule")
	vendorTree := revParse(t, work, "feature:vendor")
	gitAt(t, root, "", "clone", "--bare", "-q", work, origin)

	srv := newReadOnlyOriginServer(t, gitBin, root, "origin.git", "unused")
	defer srv.Close()

	created := filepath.Join(root, "created.git")
	precreated := filepath.Join(root, "precreated.git")
	if err := os.Mkdir(precreated, 0o755); err != nil {
		t.Fatal(err)
	}
	want := SubmoduleError{Tree: plumbing.NewHash(vendorTree), Name: "sub", Commit: plumbing.NewHash(subCommit)}

	for _, target := range []string{created, precreated} {
		_, err := Run(context.Background(), Request{SourceURL: srv.URL + "/origin.git", TargetDir: target, Out: io.Discard})
		var subErr *SubmoduleError
		if !errors.As(err, &subErr) {
			t.Fatalf("%s: got %v, want a SubmoduleError", target, err)
		}
		if *subErr != want {
			t.Errorf("%s: got %+v, want %+v", target, *subErr, want)
		}
	}
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Errorf("failed run left %s behind: %v", created, err)
	}
	if entries, err := os.ReadDir(precreated); err != nil || len(entries) != 0 {
		t.Errorf("failed run changed the precreated target: entries %v, err %v", entries, err)
	}
}

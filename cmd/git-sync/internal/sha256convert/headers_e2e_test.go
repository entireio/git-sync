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
	"entire.io/entire/git-sync/internal/syncertest"
	"entire.io/entire/git-sync/internal/translate"
)

// TestRun_CommitHeaders converts commits carrying headers git does not
// convert, and syncs a new one back. A copied header keeps its bytes and a
// translated one maps its object ID, so the history converts back to the
// original SHA1 commits.
func TestRun_CommitHeaders(t *testing.T) {
	t.Parallel()
	if os.Getenv(gitHTTPBackendEnv) == "" {
		t.Skipf("set %s=1 to run the commit header end-to-end test", gitHTTPBackendEnv)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		syncertest.SkipOrFailInCI(t, "git binary not available: %v", err)
	}

	const token = "back-sync-token"
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	canonical := filepath.Join(root, "canonical.git")
	oracle := filepath.Join(root, "oracle.git")

	gitAt(t, root, "", "init", "--bare", "--object-format=sha1", "--initial-branch=main", origin)
	gitAt(t, origin, "", "config", "http.receivepack", "true")
	blob := writeRawObject(t, origin, "blob", []byte("hello\n"))
	tree := writeRawObject(t, origin, "tree", treeEntry("100644", "f", blob))
	base := commitTreeAt(t, origin, "1700000000 +0000", tree, "", "base")
	jj := writeRawObject(t, origin, "commit", rawCommit(tree, base,
		"change-id ltkuklnnylqlqvsoytoztxmpxsmnlkuo\n", "jj"))
	meta := writeRawObject(t, origin, "commit", rawCommit(tree, jj,
		"x-base "+base+"\nx-meta first\n second\n", "meta"))
	gitAt(t, origin, "", "update-ref", "refs/heads/main", meta)
	gitAt(t, root, "", "clone", "--bare", origin, oracle)

	srv := newReadOnlyOriginServer(t, gitBin, root, "origin.git", token)
	defer srv.Close()
	req := Request{SourceURL: srv.URL + "/origin.git", TargetDir: canonical, Out: io.Discard}

	_, err = Run(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "--translate-commit-header x-base") {
		t.Fatalf("convert without header flags: got %v, want the x-base hint", err)
	}
	if _, statErr := os.Stat(canonical); !os.IsNotExist(statErr) {
		t.Fatalf("failed conversion left %s behind: %v", canonical, statErr)
	}

	headers := translate.Headers{Copy: []string{"x-meta"}, Translate: []string{"x-base"}}
	req.CommitHeaders = headers
	if _, err := Run(context.Background(), req); err != nil {
		t.Fatalf("convert with header flags: %v", err)
	}
	assertFsckStrict(t, canonical)
	base256 := revParse(t, canonical, "main~2")
	meta256 := mustGitOutput(t, canonical, "cat-file", "commit", "main")
	if !strings.Contains(meta256, "x-base "+base256+"\nx-meta first\n second\n") {
		t.Errorf("converted meta commit lost its headers:\n%s", meta256)
	}
	if jj256 := mustGitOutput(t, canonical, "cat-file", "commit", "main~1"); !strings.Contains(jj256, "change-id ltkuklnnylqlqvsoytoztxmpxsmnlkuo\n") {
		t.Errorf("converted jj commit lost change-id:\n%s", jj256)
	}

	blob256 := writeRawObject(t, canonical, "blob", []byte("hello\n"))
	tree256 := writeRawObject(t, canonical, "tree", treeEntry("100644", "f", blob256))
	next256 := writeRawObject(t, canonical, "commit", rawCommit(tree256, revParse(t, canonical, "main"),
		"change-id zzzzkkkkzzzzkkkkzzzzkkkkzzzzkkkk\nx-base "+base256+"\n", "after cutover"))
	gitAt(t, canonical, "", "update-ref", "refs/heads/main", next256)
	want := writeRawObject(t, oracle, "commit", rawCommit(tree, meta,
		"change-id zzzzkkkkzzzzkkkkzzzzkkkkzzzzkkkk\nx-base "+base+"\n", "after cutover"))

	client := gitsync.New(gitsync.Options{
		HTTPClient: srv.Client(),
		Auth: gitsync.StaticAuthProvider{
			Target: gitsync.EndpointAuth{Username: "git-sync", Token: token},
		},
	})
	sync := gitsync.SyncRequest{
		Source: gitsync.Endpoint{URL: srv.URL + "/canonical.git"},
		Target: gitsync.Endpoint{URL: srv.URL + "/origin.git"},
		Scope:  gitsync.RefScope{Branches: []string{"main"}},
		Policy: gitsync.SyncPolicy{Protocol: gitsync.ProtocolAuto},
	}
	if _, err := client.Sync(context.Background(), sync); err == nil || !strings.Contains(err.Error(), "x-base") {
		t.Fatalf("back-sync without header flags: got %v, want an error naming x-base", err)
	}
	sync.Policy.CopyCommitHeaders = []string{"x-meta", "x-base"}
	if _, err := client.Sync(context.Background(), sync); err == nil || !strings.Contains(err.Error(), "the source was converted with") {
		t.Fatalf("back-sync copying a header the conversion translated: got %v, want the recorded lists named", err)
	}
	if got := revParse(t, origin, "refs/heads/main"); got != meta {
		t.Fatalf("main after refused back-syncs: got %s, want %s", got, meta)
	}
	sync.Policy.CopyCommitHeaders = headers.Copy
	sync.Policy.TranslateCommitHeaders = headers.Translate
	if _, err := client.Sync(context.Background(), sync); err != nil {
		t.Fatalf("back-sync: %v", err)
	}
	if got := revParse(t, origin, "refs/heads/main"); got != want {
		t.Fatalf("main: got %s, want %s", got, want)
	}
	assertFsckStrict(t, origin)
}

func rawCommit(tree, parent, headers, msg string) []byte {
	return []byte("tree " + tree + "\nparent " + parent + "\n" +
		"author a <a@example.com> 1700000000 +0000\n" +
		"committer a <a@example.com> 1700000000 +0000\n" +
		headers + "\n" + msg + "\n")
}

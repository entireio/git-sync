package sha256convert

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	gitsync "entire.io/entire/git-sync"
	"entire.io/entire/git-sync/internal/gitproto"
	"entire.io/entire/git-sync/internal/syncertest"
)

// TestRun_PushToRemote converts a SHA1 repository straight into a remote
// SHA256 one, then checks the result with git alone. Every source ref and
// every reachable object must reach the remote, and git's own conversion
// (extensions.compatObjectFormat) must turn each pushed object back into the
// source's SHA1 object, so the conversion is reversible.
func TestRun_PushToRemote(t *testing.T) {
	if os.Getenv(gitHTTPBackendEnv) == "" {
		t.Skipf("set %s=1 to run the convert-sha256 push end-to-end test", gitHTTPBackendEnv)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		syncertest.SkipOrFailInCI(t, "git binary not available: %v", err)
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		syncertest.SkipOrFailInCI(t, "ssh-keygen not available: %v", err)
	}
	requireCompatGit(t)

	const token = "convert-push-token"
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	target := filepath.Join(root, "target.git")
	sha1Target := filepath.Join(root, "sha1.git")

	gitAt(t, root, "", "init", "--bare", "--object-format=sha1", "--initial-branch=main", origin)
	buildVariedHistory(t, root, origin)

	gitAt(t, root, "", "init", "--bare", "--object-format=sha256", "--initial-branch=main", target)
	gitAt(t, target, "", "config", "http.receivepack", "true")
	foreign := seedForeignRef(t, root, target)

	gitAt(t, root, "", "init", "--bare", "--object-format=sha1", sha1Target)
	gitAt(t, sha1Target, "", "config", "http.receivepack", "true")

	srv := newReadOnlyOriginServer(t, gitBin, root, "target.git", token)
	defer srv.Close()
	req := Request{
		SourceURL:   srv.URL + "/origin.git",
		TargetURL:   srv.URL + "/target.git",
		TargetAuth:  gitsync.EndpointAuth{Username: "git-sync", Token: token},
		AllRefs:     true,
		Check:       true,
		VerifyTips:  true,
		MappingFile: filepath.Join(root, "mapping.tsv"),
		Out:         io.Discard,
	}

	refused := req
	refused.TargetURL = srv.URL + "/sha1.git"
	if _, err := Run(context.Background(), refused); err == nil || !strings.Contains(err.Error(), "want sha256") {
		t.Fatalf("push to a SHA1 repository: got %v, want a refusal naming sha256", err)
	}
	unauthorized := req
	unauthorized.TargetAuth = gitsync.EndpointAuth{}
	if _, err := Run(context.Background(), unauthorized); err == nil {
		t.Fatal("push without the target token succeeded")
	}
	if got := mustGitOutput(t, target, "for-each-ref", "--format=%(refname)"); strings.TrimSpace(got) != "refs/gittuf/policy" {
		t.Fatalf("refused runs changed the target refs:\n%s", got)
	}

	var progress strings.Builder
	req.Out = &progress
	res, err := Run(context.Background(), req)
	if err != nil {
		t.Fatalf("convert-sha256 push: %v", err)
	}
	tipsChecked := false
	for _, c := range res.Checks {
		if !c.OK {
			t.Errorf("check %s failed: %s", c.Name, c.Detail)
		}
		tipsChecked = tipsChecked || c.Name == checkTips
	}
	if !tipsChecked {
		t.Errorf("--verify-tips did not run, checks: %+v", res.Checks)
	}
	for _, want := range []string{"✓ Converted ", "✓ Verified the converted repository", "✓ Pushed "} {
		if !strings.Contains(progress.String(), want) {
			t.Errorf("status output lacks %q:\n%s", want, progress.String())
		}
	}
	if res.TargetDir != "" {
		t.Errorf("temporary conversion %s reported after a successful push", res.TargetDir)
	}

	sourceRefs := refMapWithout(refMap(t, origin), "refs/pull/1/head")
	targetRefs := refMap(t, target)
	wantNames := slices.Sorted(maps.Keys(sourceRefs))
	wantNames = append(wantNames, "refs/gittuf/policy", "refs/notes/sha1-origin")
	slices.Sort(wantNames)
	if got := slices.Sorted(maps.Keys(targetRefs)); !slices.Equal(got, wantNames) {
		t.Fatalf("target refs:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantNames, "\n"))
	}
	if res.RefsPushed != len(sourceRefs)+1 {
		t.Errorf("RefsPushed = %d, want %d", res.RefsPushed, len(sourceRefs)+1)
	}
	if targetRefs["refs/gittuf/policy"] != foreign {
		t.Errorf("the push changed a target ref it does not own: refs/gittuf/policy = %s, want %s", targetRefs["refs/gittuf/policy"], foreign)
	}
	assertFsckStrict(t, target)

	roundtrip := copyIntoCompatRepo(t, root, target)
	backToSHA1 := func(hashes []string) []string {
		args := append([]string{"rev-parse", "--output-object-format=sha1"}, hashes...)
		out := strings.Fields(mustGitOutput(t, roundtrip, args...))
		for i, h := range out {
			if len(h) != 40 {
				t.Fatalf("git did not convert %s to sha1, got %s", hashes[i], h)
			}
		}
		return out
	}

	for name, sha1 := range sourceRefs {
		if got := backToSHA1([]string{targetRefs[name]})[0]; got != sha1 {
			t.Errorf("%s converts back to %s, want the source's %s", name, got, sha1)
		}
	}
	if res.Head == nil || res.Head.SHA1 != sourceRefs[res.Head.Ref] || res.Head.SHA256 != targetRefs[res.Head.Ref] {
		t.Errorf("Head = %+v, want the source and target tips of the same branch", res.Head)
	}

	sourceObjects := reachableObjects(t, origin, "--exclude=refs/pull/*")
	pushedObjects := reachableObjects(t, target, "--exclude=refs/notes/sha1-origin", "--exclude=refs/gittuf/*")
	reversed := backToSHA1(pushedObjects)
	slices.Sort(reversed)
	if !slices.Equal(reversed, sourceObjects) {
		t.Fatalf("objects on the target convert back to %d SHA1 objects, want the source's %d\nmissing: %v\nextra: %v",
			len(reversed), len(sourceObjects), difference(sourceObjects, reversed), difference(reversed, sourceObjects))
	}

	mapping := readMapping(t, req.MappingFile)
	if len(mapping) != len(sourceObjects) {
		t.Errorf("mapping has %d entries, want %d", len(mapping), len(sourceObjects))
	}
	for sha1, sha256 := range mapping {
		if got := backToSHA1([]string{sha256})[0]; got != sha1 {
			t.Errorf("mapping %s -> %s, but git converts %s back to %s", sha1, sha256, sha256, got)
		}
	}

	mainNote := strings.TrimSpace(mustGitOutput(t, target, "notes", "--ref=sha1-origin", "show", "refs/heads/main"))
	if mainNote != sourceRefs["refs/heads/main"] {
		t.Errorf("sha1-origin note for main = %q, want %s", mainNote, sourceRefs["refs/heads/main"])
	}

	kept := req
	kept.TargetDir = filepath.Join(root, "kept.git")
	res, err = Run(context.Background(), kept)
	if err != nil {
		t.Fatalf("rerun: %v", err)
	}
	if res.RefsPushed != 0 {
		t.Errorf("rerun pushed %d refs, want none: the conversion is deterministic", res.RefsPushed)
	}
	if res.TargetDir != kept.TargetDir {
		t.Errorf("rerun TargetDir = %q, want %q", res.TargetDir, kept.TargetDir)
	}
	if got := refMap(t, kept.TargetDir); !maps.Equal(got, refMapWithout(targetRefs, "refs/gittuf/policy")) {
		t.Errorf("local conversion refs differ from the pushed ones:\n%v\nwant:\n%v", got, targetRefs)
	}

	assertConflictRefused(t, req, target)
}

// assertConflictRefused moves a target tag, and checks that a run refuses to
// replace it, pushes nothing, and keeps its conversion on disk.
func assertConflictRefused(t *testing.T, req Request, target string) {
	t.Helper()
	gitAt(t, target, "", "update-ref", "refs/tags/v1.0", "refs/heads/main")
	before := refMap(t, target)
	gitAt(t, target, "", "update-ref", "-d", "refs/heads/topic")
	before = refMapWithout(before, "refs/heads/topic")

	res, err := Run(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "target already has refs/tags/v1.0") {
		t.Fatalf("push over a moved tag: got %v, want a refusal naming refs/tags/v1.0", err)
	}
	if res.TargetDir == "" {
		t.Fatal("a failed push must keep its conversion on disk and report it")
	}
	t.Cleanup(func() { _ = os.RemoveAll(res.TargetDir) })
	if _, err := os.Stat(filepath.Join(res.TargetDir, "HEAD")); err != nil {
		t.Errorf("kept conversion %s: %v", res.TargetDir, err)
	}
	if got := refMap(t, target); !maps.Equal(got, before) {
		t.Errorf("a refused push changed the target refs:\n%v\nwant:\n%v", got, before)
	}
}

// buildVariedHistory pushes to origin every object shape the conversion
// rewrites: exec, symlink and subdirectory tree entries, a signed commit, a
// commit with an encoding header, a merge carrying a signed mergetag, signed,
// plain and lightweight tags, a tag of a tag, tags of a tree and a blob, a
// notes ref, a custom namespace, and a pull ref the conversion must skip.
func buildVariedHistory(t *testing.T, root, origin string) {
	t.Helper()
	seed := filepath.Join(root, "seed")
	key := filepath.Join(root, "signing-key")
	keygen := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key)
	if out, err := keygen.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v\n%s", err, out)
	}

	gitAt(t, root, "", "init", "-b", "main", seed)
	configIdentity(t, seed)
	gitAt(t, seed, "", "config", "gpg.format", "ssh")
	gitAt(t, seed, "", "config", "user.signingkey", key)

	mustWrite(t, filepath.Join(seed, "README"), "hello\n")
	mustWrite(t, filepath.Join(seed, "run.sh"), "#!/bin/sh\necho hi\n")
	if err := os.Chmod(filepath.Join(seed, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("README", filepath.Join(seed, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seed, "dir", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(seed, "dir", "sub", "deep.txt"), "deep\n")
	gitAt(t, seed, "1700000000 +0000", "add", ".")
	gitAt(t, seed, "1700000000 +0000", "commit", "-m", "initial")
	gitAt(t, seed, "1700000100 +0000", "tag", "-a", "v1.0", "-m", "release 1.0")
	gitAt(t, seed, "1700000150 +0000", "tag", "-a", "v1.0-outer", "-m", "tag of a tag", "v1.0")
	gitAt(t, seed, "", "tag", "tree-lw", "HEAD^{tree}")
	gitAt(t, seed, "1700000160 +0000", "tag", "-a", "blob-tag", "-m", "tag of a blob", "HEAD:README")

	gitAt(t, seed, "1700000200 +0000", "commit", "-S", "--allow-empty", "-m", "signed commit")
	gitAt(t, seed, "1700000300 +0000", "-c", "i18n.commitEncoding=ISO-8859-1", "commit", "--allow-empty", "-m", "latin-1 commit")

	gitAt(t, seed, "", "checkout", "-q", "-b", "topic")
	mustWrite(t, filepath.Join(seed, "topic.txt"), "topic\n")
	gitAt(t, seed, "1700000400 +0000", "add", "topic.txt")
	gitAt(t, seed, "1700000400 +0000", "commit", "-m", "topic work")
	gitAt(t, seed, "1700000500 +0000", "tag", "-s", "topic-1", "-m", "signed topic tag")
	gitAt(t, seed, "", "checkout", "-q", "main")
	gitAt(t, seed, "1700000600 +0000", "merge", "--no-ff", "-m", "merge signed tag", "topic-1")
	gitAt(t, seed, "", "tag", "v2.0-lw")

	gitAt(t, seed, "1700000700 +0000", "notes", "add", "-m", "a note", "HEAD~1")
	gitAt(t, seed, "", "update-ref", "refs/custom/pinned", "HEAD~2")
	gitAt(t, seed, "", "update-ref", "refs/pull/1/head", "topic")

	for _, shape := range []struct{ object, header string }{
		{"main", "\nmergetag object "},
		{"main~1", "\nencoding ISO-8859-1"},
		{"main~2", "\ngpgsig "},
		{"topic-1", "-----BEGIN SSH SIGNATURE-----"},
		{"v1.0-outer", "\ntype tag\n"},
	} {
		if raw := mustGitOutput(t, seed, "cat-file", "-p", shape.object); !strings.Contains(raw, shape.header) {
			t.Fatalf("%s lacks %q, so the test no longer covers it:\n%s", shape.object, shape.header, raw)
		}
	}

	gitAt(t, seed, "", "push", "-q", origin, "refs/heads/*:refs/heads/*", "refs/tags/*:refs/tags/*",
		"refs/notes/*:refs/notes/*", "refs/custom/*:refs/custom/*", "refs/pull/*:refs/pull/*")
}

// seedForeignRef gives the SHA256 target a ref of its own, as an Entire
// repository has refs/gittuf/*, and returns the object it points at.
func seedForeignRef(t *testing.T, root, target string) string {
	t.Helper()
	other := filepath.Join(root, "foreign")
	gitAt(t, root, "", "init", "-q", "--object-format=sha256", other)
	configIdentity(t, other)
	gitAt(t, other, "1700000000 +0000", "commit", "--allow-empty", "-m", "policy")
	gitAt(t, other, "", "push", "-q", target, "HEAD:refs/gittuf/policy")
	return revParse(t, target, "refs/gittuf/policy")
}

// copyIntoCompatRepo writes every object of repo into a new SHA256
// repository with extensions.compatObjectFormat = sha1, where git computes
// the SHA1 form of each object it writes. Git converts an object only once
// the objects it names are written, so objects whose dependencies are still
// missing are retried in the next round.
func copyIntoCompatRepo(t *testing.T, root, repo string) string {
	t.Helper()
	dir := filepath.Join(root, "roundtrip-"+filepath.Base(repo))
	gitAt(t, root, "", "init", "-q", "--bare", "--object-format=sha256", dir)
	gitAt(t, dir, "", "config", "core.repositoryformatversion", "1")
	gitAt(t, dir, "", "config", "extensions.compatObjectFormat", "sha1")

	pending := strings.Split(strings.TrimSpace(mustGitOutput(t, repo,
		"cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")), "\n")
	for len(pending) > 0 {
		var retry []string
		var lastErr string
		for _, line := range pending {
			hash, typ, _ := strings.Cut(line, " ")
			content := mustGitOutput(t, repo, "cat-file", typ, hash)
			cmd := exec.CommandContext(t.Context(), "git", "-C", dir, "hash-object", "-w", "-t", typ, "--stdin")
			cmd.Stdin = strings.NewReader(content)
			out, err := cmd.Output()
			switch {
			case err != nil:
				retry = append(retry, line)
				lastErr = err.Error()
			case strings.TrimSpace(string(out)) != hash:
				t.Fatalf("rewriting %s %s gave %s", typ, hash, out)
			}
		}
		if len(retry) == len(pending) {
			t.Fatalf("git cannot convert %d objects, such as %s: %s", len(retry), retry[0], lastErr)
		}
		pending = retry
	}
	return dir
}

// requireCompatGit skips the test when git cannot compute the SHA1 form of
// the objects in a SHA256 repository. It fails the test in CI.
func requireCompatGit(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	gitAt(t, dir, "", "init", "-q", "--object-format=sha256", ".")
	gitAt(t, dir, "", "config", "extensions.compatObjectFormat", "sha1")
	configIdentity(t, dir)
	gitAt(t, dir, "", "commit", "-q", "--allow-empty", "-m", "probe")
	out, err := exec.CommandContext(t.Context(), "git", "-C", dir, "rev-parse", "--output-object-format=sha1", "HEAD").CombinedOutput()
	if err != nil || len(strings.TrimSpace(string(out))) != 40 {
		syncertest.SkipOrFailInCI(t, "git does not support extensions.compatObjectFormat: %v\n%s", err, out)
	}
}

func refMap(t *testing.T, repo string) map[string]string {
	t.Helper()
	refs := map[string]string{}
	for line := range strings.Lines(mustGitOutput(t, repo, "for-each-ref", "--format=%(refname) %(objectname)")) {
		name, hash, _ := strings.Cut(strings.TrimSpace(line), " ")
		refs[name] = hash
	}
	return refs
}

func refMapWithout(refs map[string]string, name string) map[string]string {
	out := maps.Clone(refs)
	delete(out, name)
	return out
}

// reachableObjects returns, sorted, every object the refs of repo reach,
// annotated tags included.
func reachableObjects(t *testing.T, repo string, exclude ...string) []string {
	t.Helper()
	args := append([]string{"rev-list", "--objects"}, exclude...)
	args = append(args, "--all")
	seen := map[string]struct{}{}
	for line := range strings.Lines(mustGitOutput(t, repo, args...)) {
		hash, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		seen[hash] = struct{}{}
	}
	return slices.Sorted(maps.Keys(seen))
}

func readMapping(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	mapping := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "#") {
			continue
		}
		sha1, sha256, _ := strings.Cut(sc.Text(), "\t")
		mapping[sha1] = sha256
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return mapping
}

func assertFsckStrict(t *testing.T, repo string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", "-C", repo, "fsck", "--full", "--strict").CombinedOutput()
	if err != nil {
		t.Errorf("git fsck --strict on %s: %v\n%s", repo, err, out)
	}
}

func difference(a, b []string) []string {
	var out []string
	for _, s := range a {
		if _, found := slices.BinarySearch(b, s); !found {
			out = append(out, s)
		}
	}
	return out
}

// TestRun_PushThroughRemoteHelper pushes the conversion to an entire://
// target through installFakeEntireHelper. It swaps
// gitproto.RemoteHelperLookPath, so it does not run in parallel.
func TestRun_PushThroughRemoteHelper(t *testing.T) {
	if os.Getenv(gitHTTPBackendEnv) == "" {
		t.Skipf("set %s=1 to run the convert-sha256 push end-to-end test", gitHTTPBackendEnv)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		syncertest.SkipOrFailInCI(t, "git binary not available: %v", err)
	}

	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	target := filepath.Join(root, "target.git")
	seed := filepath.Join(root, "seed")
	gitAt(t, root, "", "init", "--bare", "--object-format=sha1", origin)
	gitAt(t, root, "", "init", "-b", "main", seed)
	configIdentity(t, seed)
	mustWrite(t, filepath.Join(seed, "README"), "hello\n")
	gitAt(t, seed, "1700000000 +0000", "add", "README")
	gitAt(t, seed, "1700000000 +0000", "commit", "-m", "initial")
	gitAt(t, seed, "1700000100 +0000", "tag", "-a", "v1", "-m", "first tag")
	gitAt(t, seed, "", "push", "-q", origin, "main", "v1")
	gitAt(t, root, "", "init", "--bare", "--object-format=sha256", target)
	gitAt(t, target, "", "config", "http.receivepack", "true")

	srv := newReadOnlyOriginServer(t, gitBin, root, "origin.git", "unused")
	defer srv.Close()

	installFakeEntireHelper(t, gitBin, root, target)

	res, err := Run(context.Background(), Request{
		SourceURL: srv.URL + "/origin.git",
		TargetURL: "entire://example.test/org/target",
		Out:       io.Discard,
	})
	if err != nil {
		t.Fatalf("convert-sha256 push through a helper: %v", err)
	}
	if res.RefsPushed != 3 {
		t.Errorf("RefsPushed = %d, want 3 (main, v1, refs/notes/sha1-origin)", res.RefsPushed)
	}
	sourceRefs := refMap(t, origin)
	targetRefs := refMap(t, target)
	for _, name := range []string{"refs/heads/main", "refs/tags/v1", "refs/notes/sha1-origin"} {
		if _, ok := targetRefs[name]; !ok {
			t.Errorf("%s missing on the target", name)
		}
	}
	if note := strings.TrimSpace(mustGitOutput(t, target, "notes", "--ref=sha1-origin", "show", "refs/heads/main")); note != sourceRefs["refs/heads/main"] {
		t.Errorf("sha1-origin note for main = %q, want %s", note, sourceRefs["refs/heads/main"])
	}
	assertFsckStrict(t, target)
}

// TestRun_PushSignedRerun reruns a signed push, over HTTP and through a
// remote helper. Each run signs the branch tip anew, so the target keeps the
// attestation tag the first run pushed, but only while that tag still tags
// the same commit. It sets environment variables and swaps
// gitproto.RemoteHelperLookPath, so it does not run in parallel.
func TestRun_PushSignedRerun(t *testing.T) {
	if os.Getenv(gitHTTPBackendEnv) == "" {
		t.Skipf("set %s=1 to run the convert-sha256 push end-to-end test", gitHTTPBackendEnv)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		syncertest.SkipOrFailInCI(t, "git binary not available: %v", err)
	}
	sshKeygenBin, err := exec.LookPath("ssh-keygen")
	if err != nil {
		syncertest.SkipOrFailInCI(t, "ssh-keygen not available: %v", err)
	}

	root := t.TempDir()
	configureSSHSigning(t, sshKeygenBin, root)
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	gitAt(t, root, "", "init", "--bare", "--object-format=sha1", origin)
	gitAt(t, root, "", "init", "-b", "main", seed)
	configIdentity(t, seed)
	mustWrite(t, filepath.Join(seed, "README"), "hello\n")
	gitAt(t, seed, "1700000000 +0000", "add", "README")
	gitAt(t, seed, "1700000000 +0000", "commit", "-m", "initial")
	gitAt(t, seed, "", "push", "-q", origin, "main")

	srv := newReadOnlyOriginServer(t, gitBin, root, "none.git", "unused")
	defer srv.Close()

	for _, transport := range []string{"http", "helper"} {
		t.Run(transport, func(t *testing.T) {
			target := filepath.Join(root, transport+".git")
			gitAt(t, root, "", "init", "--bare", "--object-format=sha256", target)
			gitAt(t, target, "", "config", "http.receivepack", "true")
			targetURL := srv.URL + "/" + transport + ".git"
			if transport == "helper" {
				installFakeEntireHelper(t, gitBin, root, target)
				targetURL = "entire://example.test/org/target"
			}
			assertSignedRerun(t, Request{
				SourceURL: srv.URL + "/origin.git",
				TargetURL: targetURL,
				SignMode:  SignModeTips,
				Out:       io.Discard,
			}, target)
		})
	}
}

func assertSignedRerun(t *testing.T, req Request, target string) {
	t.Helper()
	const tag = "refs/tags/converted/main"

	// The tagger date sets the signed tag apart between runs, as the clock
	// does between real runs.
	t.Setenv("GIT_COMMITTER_DATE", "1700000000 +0000")
	if _, err := Run(context.Background(), req); err != nil {
		t.Fatalf("first run: %v", err)
	}
	first := refMap(t, target)[tag]
	if first == "" {
		t.Fatalf("first run did not push %s", tag)
	}

	t.Setenv("GIT_COMMITTER_DATE", "1700000100 +0000")
	res, err := Run(context.Background(), req)
	if err != nil {
		t.Fatalf("rerun: %v", err)
	}
	if res.RefsPushed != 0 || !slices.Equal(res.KeptTags, []string{tag}) {
		t.Errorf("rerun pushed %d refs and kept %v, want none pushed and %s kept", res.RefsPushed, res.KeptTags, tag)
	}
	if got := refMap(t, target)[tag]; got != first {
		t.Errorf("rerun moved %s from %s to %s", tag, first, got)
	}
	if lines := strings.Join(res.Lines(), "\n"); !strings.Contains(lines, "kept instead: "+tag) {
		t.Errorf("summary does not say the earlier tag was kept:\n%s", lines)
	}

	tree := strings.TrimSpace(mustGitOutput(t, target, "rev-parse", "refs/heads/main^{tree}"))
	other := strings.TrimSpace(mustGitOutput(t, target, "commit-tree", tree, "-m", "another commit"))
	mainTip := strings.TrimSpace(mustGitOutput(t, target, "rev-parse", "refs/heads/main"))
	for _, forge := range [][]string{
		{"tag", "-f", "-a", "-m", "tags another commit", "converted/main", other},
		{"update-ref", tag, mainTip},
	} {
		gitAt(t, target, "", forge...)
		if _, err := Run(context.Background(), req); err == nil || !strings.Contains(err.Error(), "target already has "+tag) {
			t.Errorf("after git %s: rerun = %v, want a refusal of %s", forge[0], err, tag)
		}
	}
}

// installFakeEntireHelper makes entire:// URLs reach the bare repository
// target. git-remote-http proxies only upload-pack over stateless-connect,
// so a script stands in for git-remote-entire: it accepts stateless-connect
// for git-receive-pack, and for git-upload-pack over protocol v2 as the real
// helper does, sends the advertisement, and hands the request, if any, to a
// local git. A v2 response ends with a response-end packet, as the real
// helper sends. It swaps gitproto.RemoteHelperLookPath until the test ends.
func installFakeEntireHelper(t *testing.T, gitBin, root, target string) {
	t.Helper()
	helper := filepath.Join(root, "git-remote-entire")
	script := fmt.Sprintf(`#!/bin/sh
read -r _
printf 'stateless-connect\n\n'
read -r _ service
case "$service" in
git-receive-pack) ;;
git-upload-pack) GIT_PROTOCOL=version=2; export GIT_PROTOCOL ;;
*) printf 'fallback\n'; exit 1 ;;
esac
printf '\n'
%[1]q "${service#git-}" --stateless-rpc --advertise-refs %[2]q
cat > %[3]q
test -s %[3]q || exit 0
test "$service" = git-receive-pack && exec %[1]q receive-pack --stateless-rpc %[2]q < %[3]q
%[1]q upload-pack --stateless-rpc %[2]q < %[3]q || exit
printf 0002
`, gitBin, target, filepath.Join(root, "helper-request"))
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
		t.Fatalf("write helper: %v", err)
	}
	prev := gitproto.RemoteHelperLookPath
	gitproto.RemoteHelperLookPath = func(scheme string) (string, bool) {
		return helper, scheme == "entire"
	}
	t.Cleanup(func() { gitproto.RemoteHelperLookPath = prev })
}

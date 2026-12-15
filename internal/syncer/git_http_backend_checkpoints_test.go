package syncer

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"

	"entire.io/entire/git-sync/internal/gitproto"
	"entire.io/entire/git-sync/internal/planner"
)

// manyCheckpointRefs is more checkpoint refs than a capped fetch offers as
// haves.
const manyCheckpointRefs = gitproto.RecommendedMaxHaves + 44

func checkpointRefName(i int) string {
	return fmt.Sprintf("refs/entire/checkpoints/%04d", i)
}

// manyCheckpointsSourceStream is a fast-import stream for a main branch and
// refs checkpoint refs, each a history of commits checkpoints that shares
// nothing with main or with any other checkpoint ref.
func manyCheckpointsSourceStream(refs, commits, pad int) string {
	var b strings.Builder
	b.WriteString("commit refs/heads/main\n" + fastImportCommitter(0) + fastImportData("main") +
		"M 100644 inline README.md\n" + fastImportData("main\n") + "\n")
	for i := range refs {
		b.WriteString(checkpointStream(checkpointRefName(i), 0, commits, "", pad))
	}
	return b.String()
}

type checkpointRepos struct {
	root, sourceBare, targetBare string
	server                       *gitHTTPBackendServer
}

func newCheckpointRepos(t *testing.T, stream string) *checkpointRepos {
	t.Helper()
	root := t.TempDir()
	r := &checkpointRepos{
		root:       root,
		sourceBare: filepath.Join(root, "source.git"),
		targetBare: filepath.Join(root, "target.git"),
	}
	runGit(t, root, "init", "--bare", r.sourceBare)
	runGit(t, root, "init", "--bare", r.targetBare)
	runGit(t, r.targetBare, "config", "http.receivepack", "true")
	fastImport(t, r.sourceBare, stream)
	runGit(t, r.sourceBare, "symbolic-ref", "HEAD", "refs/heads/main")
	// Batched bootstrap plans with tree:0 fetches.
	runGit(t, r.sourceBare, "config", "uploadpack.allowFilter", "true")
	r.server = newGitHTTPBackendServer(t, root)
	t.Cleanup(r.server.Close)
	return r
}

// config returns a run with the haves capped, which is what these tests are
// about.
func (r *checkpointRepos) config(mode string) Config {
	return Config{
		Source:   Endpoint{URL: r.server.RepoURL("source.git")},
		Target:   Endpoint{URL: r.server.RepoURL("target.git")},
		Mode:     mode,
		AllRefs:  true,
		MaxHaves: gitproto.RecommendedMaxHaves,
	}
}

func skipWithoutGitHTTPBackend(t *testing.T) {
	t.Helper()
	if os.Getenv(gitHTTPBackendEnv) == "" {
		t.Skip("set GITSYNC_E2E_GIT_HTTP_BACKEND=1 to run git-http-backend integration test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available: %v", err)
	}
}

// assertSameGitRefs fails unless source and target hold the same refs at the
// same hashes.
func assertSameGitRefs(t *testing.T, sourceBare, targetBare string) {
	t.Helper()
	list := func(repo string) string {
		return runGit(t, repo, "for-each-ref", "--format=%(refname) %(objectname)")
	}
	if source, target := list(sourceBare), list(targetBare); source != target {
		t.Fatalf("refs differ:\nsource:\n%s\ntarget:\n%s", source, target)
	}
}

// A target holding more checkpoint refs than a capped fetch offers as haves,
// each a history of its own. A sync that changes a few refs must still send
// only their new commits, with the cap and without it. With the cap, each
// changed ref's old tip has to be offered, and the idle checkpoint refs must
// not crowd out the branch the new history builds on.
func TestRun_GitHTTPBackendSyncManyCheckpointRefs(t *testing.T) {
	t.Parallel()
	skipWithoutGitHTTPBackend(t)

	// A checkpoint commit is the commit, its tree, the 0/ subtree and two
	// blobs. A commit on main is the commit, its tree and one blob.
	const checkpointObjects, mainObjects = 5, 3
	last := checkpointRefName(manyCheckpointRefs - 1)
	tests := []struct {
		name        string
		change      string
		wantPushed  int
		wantObjects uint32
	}{
		{
			name:        "one checkpoint ref advances",
			change:      checkpointStream(last, 2, 1, last+"^0", 0),
			wantPushed:  1,
			wantObjects: checkpointObjects,
		},
		{
			name:        "new checkpoint ref",
			change:      checkpointStream(checkpointRefName(manyCheckpointRefs), 0, 1, "", 0),
			wantPushed:  1,
			wantObjects: checkpointObjects,
		},
		{
			name: "main advances",
			change: "commit refs/heads/main\n" + fastImportCommitter(5000) + fastImportData("main again") +
				"from refs/heads/main^0\nM 100644 inline README.md\n" + fastImportData("main again\n") + "\n",
			wantPushed:  1,
			wantObjects: mainObjects,
		},
		{
			name: "every checkpoint ref advances",
			change: func() string {
				var b strings.Builder
				for i := range manyCheckpointRefs {
					ref := checkpointRefName(i)
					b.WriteString(checkpointStream(ref, 2, 1, ref+"^0", 0))
				}
				return b.String()
			}(),
			wantPushed:  manyCheckpointRefs,
			wantObjects: manyCheckpointRefs * checkpointObjects,
		},
	}
	type variant struct {
		mode     string
		maxHaves int
	}
	var variants []variant
	for _, mode := range []string{modeSync, modeReplicate} {
		variants = append(variants, variant{mode, 0}, variant{mode, gitproto.RecommendedMaxHaves})
	}
	for _, tt := range tests {
		for _, v := range variants {
			mode := v.mode
			t.Run(fmt.Sprintf("%s/%s/max-haves-%d", tt.name, mode, v.maxHaves), func(t *testing.T) {
				t.Parallel()
				r := newCheckpointRepos(t, manyCheckpointsSourceStream(manyCheckpointRefs, 2, 0))
				cfg := r.config(mode)
				cfg.MaxHaves = v.maxHaves
				if _, err := Run(context.Background(), cfg); err != nil {
					t.Fatalf("seed: %v\n%s", err, r.server.Stderr())
				}
				assertSameGitRefs(t, r.sourceBare, r.targetBare)

				seeded := len(r.server.Packs("target.git"))
				fastImport(t, r.sourceBare, tt.change)
				// Sync updates a ref outside refs/heads/ and refs/tags/ only
				// with a lease.
				cfg.ForceWithLease = mode == modeSync
				result, err := Run(context.Background(), cfg)
				if err != nil {
					t.Fatalf("sync the change: %v\n%s", err, r.server.Stderr())
				}
				assertSameGitRefs(t, r.sourceBare, r.targetBare)
				if result.Pushed != tt.wantPushed {
					t.Errorf("pushed %d refs, want %d", result.Pushed, tt.wantPushed)
				}
				var got uint32
				for _, pack := range r.server.Packs("target.git")[seeded:] {
					got += packObjectCount(t, pack)
				}
				if got != tt.wantObjects {
					t.Errorf("packs hold %d objects, want %d for the new commits alone", got, tt.wantObjects)
				}
			})
		}
	}
}

// A fresh target, and more checkpoint refs than one push may carry: each
// history fits under the target's request body limit, all of them together
// do not. The refs have to reach the target in pushes that fit.
func TestBootstrap_GitHTTPBackendManyCheckpointRefsPastPushLimit(t *testing.T) {
	t.Parallel()
	skipWithoutGitHTTPBackend(t)
	const (
		pad       = 8 << 10
		pushLimit = 1 << 20
	)

	for _, mode := range []string{modeSync, modeReplicate} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			r := newCheckpointRepos(t, manyCheckpointsSourceStream(manyCheckpointRefs, 1, pad))
			r.server.maxPushBody.Store(pushLimit)

			result, err := Run(context.Background(), r.config(mode))
			t.Logf("relay mode %q, reason %q, pushed %d, batches %d", result.RelayMode, result.RelayReason, result.Pushed, result.BatchCount)
			if err != nil {
				t.Fatalf("bootstrap: %v\n%s", err, r.server.Stderr())
			}
			assertSameGitRefs(t, r.sourceBare, r.targetBare)
			runGit(t, r.targetBare, "fsck", "--connectivity-only")
		})
	}
}

// A bootstrap cut short after the trunk landed leaves the trunk and the
// checkpoint refs on the target, and the other branches missing. When the
// target then refuses the replicate pack, the batched bootstrap plans the
// missing branches against the target's refs. The trunk has to be among the
// haves it offers, however many checkpoint tips the target holds, or the
// source sends the trunk's history again and every branch plans commits the
// target already has.
func TestReplicate_GitHTTPBackendResumePastCheckpointRefs(t *testing.T) {
	t.Parallel()
	skipWithoutGitHTTPBackend(t)
	const (
		// Enough checkpoint tips that the trunk's hash almost surely sorts
		// past the cap. The content is fixed, so the hashes are too.
		checkpointRefs = 3000
		trunkCommits   = 20
		forks          = 3
		forkBlob       = 400_000
		pushLimit      = 1_000_000
	)

	var b strings.Builder
	b.WriteString(manyCheckpointsSourceStream(checkpointRefs, 1, 0))
	for i := 1; i < trunkCommits; i++ {
		fmt.Fprintf(&b, "commit refs/heads/main\n%s%sM 100644 inline README.md\n%s\n",
			fastImportCommitter(i), fastImportData(fmt.Sprintf("trunk %d", i)), fastImportData(fmt.Sprintf("trunk %d\n", i)))
	}
	for i := range forks {
		fmt.Fprintf(&b, "commit refs/heads/feature-%d\n%s%sfrom refs/heads/main\nM 100644 inline feature.bin\n%s\n",
			i, fastImportCommitter(5000+i), fastImportData(fmt.Sprintf("feature %d", i)), fastImportData(seededBlob(strconv.Itoa(i), forkBlob)))
	}
	r := newCheckpointRepos(t, b.String())
	runGit(t, r.sourceBare, "push", "-q", r.targetBare, "refs/heads/main", "refs/entire/checkpoints/*:refs/entire/checkpoints/*")
	r.server.maxPushBody.Store(pushLimit)
	trunk := plumbing.NewHash(strings.TrimSpace(runGit(t, r.sourceBare, "rev-parse", "refs/heads/main")))

	result, err := Run(context.Background(), r.config(modeReplicate))
	if err != nil {
		t.Fatalf("replicate: %v\n%s", err, r.server.Stderr())
	}
	if result.RelayMode != relayModeBootstrapBatch || result.RelayReason != planner.ReasonReplicatePackRejected {
		t.Fatalf("relay = %q (%q), want %q (%q)", result.RelayMode, result.RelayReason, relayModeBootstrapBatch, planner.ReasonReplicatePackRejected)
	}
	assertSameGitRefs(t, r.sourceBare, r.targetBare)

	planning := r.server.commitGraphFetchHaves(t)
	if len(planning) == 0 {
		t.Fatal("no commit-graph fetch ran")
	}
	for i, haves := range planning {
		if !slices.Contains(haves, trunk) {
			t.Errorf("commit-graph fetch %d offered %d haves without the trunk", i+1, len(haves))
		}
	}
}

// A mapping that renames the trunk, on a target with more branches named
// ahead of the renamed trunk than a fetch offers as haves. The resumed
// bootstrap only knows the trunk by its source name, so it has to be told the
// target name to offer it first.
func TestReplicate_GitHTTPBackendResumeMappedTrunk(t *testing.T) {
	t.Parallel()
	skipWithoutGitHTTPBackend(t)
	const (
		trunkCommits = 20
		forks        = 3
		forkBlob     = 400_000
		pushLimit    = 1_000_000
		mirroredMain = "refs/heads/mirror/main"
	)
	aheadRef := func(i int) string { return fmt.Sprintf("refs/heads/a/%03d", i) }

	var b strings.Builder
	for i := range trunkCommits {
		fmt.Fprintf(&b, "commit refs/heads/main\n%s%sM 100644 inline README.md\n%s\n",
			fastImportCommitter(i), fastImportData(fmt.Sprintf("trunk %d", i)), fastImportData(fmt.Sprintf("trunk %d\n", i)))
	}
	for i := range manyCheckpointRefs {
		b.WriteString(checkpointStream(aheadRef(i), 0, 1, "", 0))
	}
	mappings := []RefMapping{{Source: "refs/heads/main", Target: mirroredMain}}
	for i := range forks {
		ref := fmt.Sprintf("refs/heads/feature-%d", i)
		fmt.Fprintf(&b, "commit %s\n%s%sfrom refs/heads/main\nM 100644 inline feature.bin\n%s\n",
			ref, fastImportCommitter(5000+i), fastImportData(fmt.Sprintf("feature %d", i)), fastImportData(seededBlob(strconv.Itoa(i), forkBlob)))
		mappings = append(mappings, RefMapping{Source: ref, Target: ref})
	}
	r := newCheckpointRepos(t, b.String())
	runGit(t, r.sourceBare, "push", "-q", r.targetBare, "refs/heads/main:"+mirroredMain, "refs/heads/a/*:refs/heads/a/*")
	r.server.maxPushBody.Store(pushLimit)
	trunk := plumbing.NewHash(strings.TrimSpace(runGit(t, r.sourceBare, "rev-parse", "refs/heads/main")))

	cfg := r.config(modeReplicate)
	cfg.AllRefs = false
	cfg.Mappings = mappings
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("replicate: %v\n%s", err, r.server.Stderr())
	}
	if result.RelayMode != relayModeBootstrapBatch || result.RelayReason != planner.ReasonReplicatePackRejected {
		t.Fatalf("relay = %q (%q), want %q (%q)", result.RelayMode, result.RelayReason, relayModeBootstrapBatch, planner.ReasonReplicatePackRejected)
	}
	for _, m := range mappings {
		source := runGit(t, r.sourceBare, "rev-parse", m.Source)
		if target := runGit(t, r.targetBare, "rev-parse", m.Target); target != source {
			t.Errorf("%s = %s, want %s", m.Target, strings.TrimSpace(target), strings.TrimSpace(source))
		}
	}

	planning := r.server.commitGraphFetchHaves(t)
	if len(planning) == 0 {
		t.Fatal("no commit-graph fetch ran")
	}
	for i, haves := range planning {
		if !slices.Contains(haves, trunk) {
			t.Errorf("commit-graph fetch %d offered %d haves without the trunk", i+1, len(haves))
		}
	}
}

// commitGraphFetchHaves returns the haves of each tree:0 fetch, the fetches a
// batched bootstrap plans with, in order.
func (s *gitHTTPBackendServer) commitGraphFetchHaves(t *testing.T) [][]plumbing.Hash {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][]plumbing.Hash
	for _, body := range s.fetchBodies {
		lines := pktLines(t, body)
		if !slices.Contains(lines, "filter tree:0") {
			continue
		}
		var haves []plumbing.Hash
		for _, line := range lines {
			if hex, ok := strings.CutPrefix(line, "have "); ok {
				haves = append(haves, plumbing.NewHash(hex))
			}
		}
		out = append(out, haves)
	}
	return out
}

// pktLines returns the payloads of body's pkt-lines, without trailing
// newlines, skipping flush, delimiter and response-end packets.
func pktLines(t *testing.T, body []byte) []string {
	t.Helper()
	var out []string
	for len(body) >= 4 {
		n, err := strconv.ParseUint(string(body[:4]), 16, 16)
		if err != nil {
			t.Fatalf("pkt-line length %q: %v", body[:4], err)
		}
		if n < 4 {
			body = body[4:]
			continue
		}
		if int(n) > len(body) {
			t.Fatalf("pkt-line of %d bytes, %d left", n, len(body))
		}
		out = append(out, strings.TrimSuffix(string(body[4:n]), "\n"))
		body = body[n:]
	}
	return out
}

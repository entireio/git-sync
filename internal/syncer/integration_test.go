package syncer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"entire.io/entire/git-sync/internal/auth"
	"entire.io/entire/git-sync/internal/gitproto"
	"entire.io/entire/git-sync/internal/planner"
	"entire.io/entire/git-sync/internal/syncertest"
	billy "github.com/go-git/go-billy/v6"
	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp/sideband"
	"github.com/go-git/go-git/v6/plumbing/revlist"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage/memory"
)

const (
	testBranch                   = "master"
	reasonEmptyTargetManagedRefs = planner.ReasonEmptyTargetManagedRefs
	reasonBootstrapResumeMarker  = planner.ReasonBootstrapResumeMarker
	relayModeIncremental         = "incremental"
	relayModeBootstrap           = "bootstrap"
	relayModeBootstrapBatch      = "bootstrap-batch"
)

func TestRun_IntegrationInitialSyncToEmptyTarget(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 6)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	})
	if err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	if result.Pushed != 1 || result.Blocked != 0 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if !result.Relay {
		t.Fatalf("expected sync to auto-switch to relay bootstrap on empty target")
	}
	if result.RelayReason != reasonEmptyTargetManagedRefs {
		t.Fatalf("expected bootstrap relay reason, got %+v", result)
	}

	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)

	if sourceServer.BytesOut(serviceUploadPack, metricPack) == 0 {
		t.Fatalf("expected source upload-pack response bytes")
	}
	if targetServer.Count(serviceReceivePack, metricPack) != 1 {
		t.Fatalf("expected one receive-pack POST, got %d", targetServer.Count(serviceReceivePack, metricPack))
	}
	if targetServer.BytesIn(serviceReceivePack, metricPack) == 0 {
		t.Fatalf("expected receive-pack request bytes")
	}
	if targetServer.Count(serviceUploadPack, metricPack) != 0 {
		t.Fatalf("expected no target upload-pack POSTs, got %d", targetServer.Count(serviceUploadPack, metricPack))
	}
}

func TestRun_IntegrationInitialSyncAutoFallsBackToBatchedBootstrapOnTargetBodyLimit(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 100, 5_000)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackBodyLimit = 300_000
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
	})
	if err != nil {
		t.Fatalf("initial sync with auto-batch fallback failed: %v", err)
	}
	if result.Pushed != 1 || result.Blocked != 0 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if !result.Relay || result.RelayMode != relayModeBootstrapBatch || !result.Batching {
		t.Fatalf("expected batched relay fallback result, got %+v", result)
	}
	if result.BatchCount < 2 {
		t.Fatalf("expected multiple batches after size-limit fallback, got %+v", result)
	}

	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)

	if targetServer.Count(serviceReceivePack, metricPack) < 2 {
		t.Fatalf("expected fallback to retry after initial rejected push, got %d receive-pack POSTs", targetServer.Count(serviceReceivePack, metricPack))
	}
}

func TestRun_IntegrationMaterializedLimitFailsClearly(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}
	makeCommits(t, sourceRepo, sourceFS, 1)

	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("release"), sourceHead.Hash())); err != nil {
		t.Fatalf("set source release branch: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	// Force=true disables incremental relay (and bootstrap), so the sync
	// has to materialize the closure. With MaterializedMaxObjects=1 the
	// limit fires and the test verifies the error message is clear.
	//
	// The limit is now enforced as the pack streams into the store rather
	// than on the closure afterwards, so this surfaces during the fetch and
	// carries the ErrObjectLimit sentinel.
	_, err = Run(context.Background(), Config{
		Source:                 Endpoint{URL: sourceServer.RepoURL()},
		Target:                 Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode:           protocolModeAuto,
		ForceWithLease:         true,
		MaterializedMaxObjects: 1,
	})
	if err == nil {
		t.Fatal("expected materialized limit failure")
	}
	if !errors.Is(err, ErrObjectLimit) {
		t.Fatalf("expected an error satisfying errors.Is(err, ErrObjectLimit), got %v", err)
	}
	// The message has to tell the operator what to do about it.
	if !strings.Contains(err.Error(), "materialized object limit") ||
		!strings.Contains(err.Error(), "--materialized-max-objects") {
		t.Fatalf("expected an actionable limit message, got %v", err)
	}
}

// TestRun_IntegrationIncrementalRelayCreatesNewBranchWithExistingTarget verifies
// that when target already has a managed ref (so bootstrap is ineligible) and
// source adds a new branch, the sync takes the incremental relay path rather
// than falling through to materialized. The relay uses target refs as haves,
// so the source pack is minimal and self-contained.
func TestRun_IntegrationIncrementalRelayCreatesNewBranchWithExistingTarget(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}

	// Add a new branch on source pointing at the same commit target already
	// has via master. With the old planner this forced materialized and
	// produced a thin push that some receive-pack servers reject; now it
	// should relay with all target refs as haves.
	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}
	releaseRef := plumbing.NewBranchReferenceName("release")
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(releaseRef, sourceHead.Hash())); err != nil {
		t.Fatalf("set source release branch: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
	})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if !result.Relay || result.RelayMode != relayModeIncremental {
		t.Fatalf("expected incremental relay, got mode=%q reason=%q relay=%v", result.RelayMode, result.RelayReason, result.Relay)
	}
	if result.Pushed != 1 {
		t.Fatalf("expected 1 ref pushed (release create), got %d", result.Pushed)
	}

	gotRelease, err := targetRepo.Reference(releaseRef, true)
	if err != nil {
		t.Fatalf("resolve target release ref: %v", err)
	}
	if gotRelease.Hash() != sourceHead.Hash() {
		t.Fatalf("target release hash = %s, want %s", gotRelease.Hash(), sourceHead.Hash())
	}
}

// TestRun_IntegrationSkipsLocalFetchOnRelayOnlySync verifies the
// double-fetch optimization: when every desired ref is a skip or a create
// (no FF check needed, no force, no prune), the upfront FetchToStore that
// populates the in-memory store is skipped entirely. The incremental relay
// still does its own FetchPack to stream to target, so we end up with one
// source upload-pack call instead of two.
func TestRun_IntegrationSkipsLocalFetchOnRelayOnlySync(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}

	// Source adds a new branch reachable from master (which target already
	// has). All plans are skip (master) or create (release) — no FF check
	// is needed and incremental relay handles the push directly.
	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}
	releaseRef := plumbing.NewBranchReferenceName("release")
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(releaseRef, sourceHead.Hash())); err != nil {
		t.Fatalf("set source release branch: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
	})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if !result.Relay || result.RelayMode != relayModeIncremental {
		t.Fatalf("expected incremental relay, got mode=%q reason=%q relay=%v", result.RelayMode, result.RelayReason, result.Relay)
	}

	// Wants accumulated across upload-pack fetch POSTs. Pre-fix flow did
	// two fetches: FetchToStore (1 want — master and release dedupe to
	// the same hash) plus the relay's FetchPack (1 want for the release
	// plan), totalling 2. Post-fix only the relay fetches, totalling 1 —
	// anything ≥ 2 means the upfront FetchToStore wasn't skipped.
	if got := sourceServer.Wants(serviceUploadPack, metricPack); got != 1 {
		t.Fatalf("expected 1 want total (single relay fetch), got %d — likely indicates the upfront FetchToStore was not skipped", got)
	}
}

// TestRun_IntegrationKeepsLocalFetchWhenAncestryNeeded ensures the fetch is
// still performed for a fast-forward update where BuildPlans calls
// CheckAncestry on the local store. Skipping it would crash the planner.
func TestRun_IntegrationKeepsLocalFetchWhenAncestryNeeded(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	targetRepo, _ := newSourceRepo(t)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	cfg := Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}

	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	// Advance source so the resync plans an FF update.
	makeCommits(t, sourceRepo, sourceFS, 1)

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("resync: %v", err)
	}
	if !result.Relay || result.RelayMode != relayModeIncremental {
		t.Fatalf("expected incremental relay, got mode=%q reason=%q", result.RelayMode, result.RelayReason)
	}
	if result.Pushed != 1 {
		t.Fatalf("expected 1 ref pushed, got %+v", result)
	}
}

// TestRunSyncLazyFetchOnRelayRejection forces the rare case where
// needsLocalSourceClosure returns false (skip + create plans only) but
// CanIncrementalRelay still rejects, so the materialized fallback is
// reached without an upfront fetch. Triggering it from the network path
// is essentially impossible — packp.AdvRefs always parses with non-nil
// Capabilities, so RelayTargetPolicy.CapabilitiesKnown is always true in
// practice — but we synthesize the policy directly by reaching into a
// constructed syncSession. Without the lazy fetch, materialized runs
// against an empty store and silently produces a pack that's missing
// the new commit's objects; the target's receive-pack then rejects the
// push with "missing necessary objects". This test exercises that path
// and asserts the push still succeeds — only possible if fetchClosure
// ran before executeMaterialized.
func TestRunSyncLazyFetchOnRelayRejection(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	// Snapshot the baseline target state before source advances.
	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}

	// Add a new commit on source and point a fresh "release" branch at
	// it, then reset master back to the baseline so master is a no-op
	// skip and release is the only push plan. Target genuinely doesn't
	// have the new commit, so the materialized push only succeeds if
	// the lazy fetch ran first.
	baselineHead, err := targetRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve target master: %v", err)
	}
	makeCommits(t, sourceRepo, sourceFS, 1)
	releaseHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}
	releaseRef := plumbing.NewBranchReferenceName("release")
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(releaseRef, releaseHead.Hash())); err != nil {
		t.Fatalf("set source release branch: %v", err)
	}
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(testBranch), baselineHead.Hash())); err != nil {
		t.Fatalf("reset source master: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	cfg := Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
	}
	sess, err := newSession(context.Background(), cfg, true)
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}

	// Force the materialized fallback by claiming the target's
	// capabilities are unknown to the planner. Plans (master skip +
	// release create) keep needsLocalSourceClosure false, so without
	// the lazy fetch the materialized branch would run on an empty store.
	sess.target.policy.CapabilitiesKnown = false

	result, err := sess.runSync(context.Background())
	if err != nil {
		t.Fatalf("runSync: %v", err)
	}
	if result.Relay {
		t.Fatalf("expected materialized fallback (relay rejected by synthetic policy), got relay mode=%q", result.RelayMode)
	}
	if result.Pushed != 1 {
		t.Fatalf("expected 1 ref pushed via materialized fallback, got %d (lazy fetch likely did not fire)", result.Pushed)
	}

	gotRelease, err := targetRepo.Reference(releaseRef, true)
	if err != nil {
		t.Fatalf("resolve target release ref: %v", err)
	}
	if gotRelease.Hash() != releaseHead.Hash() {
		t.Fatalf("target release hash = %s, want %s", gotRelease.Hash(), releaseHead.Hash())
	}

	// The ref-set assertion above can pass even when the materialized
	// push delivered an empty pack — the storer happily records refs
	// pointing at missing objects. The lazy fetch is what guarantees the
	// commit and its closure actually land on target.
	if _, err := targetRepo.CommitObject(releaseHead.Hash()); err != nil {
		t.Fatalf("target missing release commit object %s: %v (lazy fetch likely did not fire before materialized)", releaseHead.Hash(), err)
	}
}

// TestRun_IntegrationIncrementalRelayCreatesNewBranchOnNoThinTarget covers the
// no-thin variant of the above: the relay asks the source for a thin pack
// only when the target accepts one (planner.ThinPackAllowed), so a no-thin
// receive-pack gets a self-contained pack and accepts it just fine.
func TestRun_IntegrationIncrementalRelayCreatesNewBranchOnNoThinTarget(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}

	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}
	releaseRef := plumbing.NewBranchReferenceName("release")
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(releaseRef, sourceHead.Hash())); err != nil {
		t.Fatalf("set source release branch: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackNoThin = true
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
	})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if !result.Relay || result.RelayMode != relayModeIncremental {
		t.Fatalf("expected incremental relay on no-thin target, got mode=%q reason=%q relay=%v", result.RelayMode, result.RelayReason, result.Relay)
	}
}

func TestRun_IntegrationV2FetchMalformedMidStreamFails(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}
	makeCommits(t, sourceRepo, sourceFS, 1)

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	sourceServer.uploadPackV2FetchRaw = func(w http.ResponseWriter, _ v2TestCommandRequest, body []byte) bool {
		var buf bytes.Buffer
		if _, err := pktline.WriteString(&buf, "packfile\n"); err != nil {
			t.Fatalf("write packfile prelude: %v", err)
		}
		buf.WriteString("zzzz")
		w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", serviceUploadPack))
		if _, err := w.Write(buf.Bytes()); err != nil {
			t.Fatalf("write malformed v2 fetch response: %v", err)
		}
		sourceServer.recordMetric(serviceUploadPack, metricPack, int64(len(body)), int64(buf.Len()), 1, 1)
		return true
	}
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	_, err = Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeV2,
	})
	if err == nil {
		t.Fatal("expected malformed mid-stream v2 fetch to fail")
	}
}

func TestRun_IntegrationV2FetchCanceledMidStreamFails(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}
	makeCommits(t, sourceRepo, sourceFS, 1)

	release := make(chan struct{})
	started := make(chan struct{}, 1)

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	sourceServer.uploadPackV2FetchRaw = func(w http.ResponseWriter, _ v2TestCommandRequest, body []byte) bool {
		w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", serviceUploadPack))
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("expected flusher")
		}
		if _, err := pktline.WriteString(w, "packfile\n"); err != nil {
			t.Fatalf("write packfile prelude: %v", err)
		}
		flusher.Flush()
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		if _, err := io.WriteString(w, "zzzz"); err != nil && !isConnectionCloseError(err) {
			t.Fatalf("write interrupted packet tail: %v", err)
		}
		sourceServer.recordMetric(serviceUploadPack, metricPack, int64(len(body)), 0, 1, 1)
		return true
	}
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, Config{
			Source:       Endpoint{URL: sourceServer.RepoURL()},
			Target:       Endpoint{URL: targetServer.RepoURL()},
			ProtocolMode: protocolModeV2,
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("expected v2 fetch response to start before cancellation")
	}
	cancel()
	close(release)

	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected run to return after cancellation")
	}
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestRun_IntegrationV1FetchMalformedMidStreamFails(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}
	makeCommits(t, sourceRepo, sourceFS, 1)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	sourceServer.uploadPackRaw = func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
		w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", serviceUploadPack))
		if _, err := io.WriteString(w, "0008NAK\nzzzz"); err != nil {
			t.Fatalf("write malformed v1 fetch response: %v", err)
		}
		sourceServer.recordMetric(serviceUploadPack, metricPack, int64(len(body)), int64(len("0008NAK\nzzzz")), 1, 1)
		return true
	}
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	_, err = Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeV1,
	})
	if err == nil {
		t.Fatal("expected malformed mid-stream v1 fetch to fail")
	}
}

func TestRun_IntegrationV1FetchCanceledMidStreamFails(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}
	makeCommits(t, sourceRepo, sourceFS, 1)

	release := make(chan struct{})
	started := make(chan struct{}, 1)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	sourceServer.uploadPackRaw = func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
		w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", serviceUploadPack))
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("expected flusher")
		}
		if _, err := io.WriteString(w, "0008NAK\n"); err != nil {
			t.Fatalf("write v1 NAK prelude: %v", err)
		}
		flusher.Flush()
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		if _, err := io.WriteString(w, "zzzz"); err != nil && !isConnectionCloseError(err) {
			t.Fatalf("write interrupted v1 packet tail: %v", err)
		}
		sourceServer.recordMetric(serviceUploadPack, metricPack, int64(len(body)), 0, 1, 1)
		return true
	}
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, Config{
			Source:       Endpoint{URL: sourceServer.RepoURL()},
			Target:       Endpoint{URL: targetServer.RepoURL()},
			ProtocolMode: protocolModeV1,
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("expected v1 fetch response to start before cancellation")
	}
	cancel()
	close(release)

	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected run to return after cancellation")
	}
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestBootstrap_IntegrationPushCanceledMidStreamFails(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 2, 200_000)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	started := make(chan struct{}, 1)
	release := make(chan struct{})

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackRaw = func(_ http.ResponseWriter, r *http.Request) bool {
		defer r.Body.Close()
		buf := make([]byte, 32)
		n, err := r.Body.Read(buf)
		if n == 0 && err != nil {
			t.Fatalf("expected streamed push body bytes before cancellation, got err=%v", err)
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		_, _ = r.Body.Read(buf) //nolint:errcheck // drain after cancellation; error is expected
		return true
	}
	defer sourceServer.Close()
	defer targetServer.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Bootstrap(ctx, Config{
			Source: Endpoint{URL: sourceServer.RepoURL()},
			Target: Endpoint{URL: targetServer.RepoURL()},
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("expected receive-pack body consumption before cancellation")
	}
	cancel()
	close(release)

	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected bootstrap to return after cancellation")
	}
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestBootstrap_IntegrationPushConnectionDroppedMidStreamFails(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 2, 200_000)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	started := make(chan struct{}, 1)

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackRaw = func(w http.ResponseWriter, r *http.Request) bool {
		defer r.Body.Close()
		buf := make([]byte, 32)
		n, err := r.Body.Read(buf)
		if n == 0 && err != nil {
			t.Fatalf("expected streamed push body bytes before disconnect, got err=%v", err)
		}
		select {
		case started <- struct{}{}:
		default:
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("expected hijacker")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Fatalf("hijack receive-pack connection: %v", err)
		}
		_ = conn.Close()
		return true
	}
	defer sourceServer.Close()
	defer targetServer.Close()

	done := make(chan error, 1)
	go func() {
		_, err := Bootstrap(context.Background(), Config{
			Source: Endpoint{URL: sourceServer.RepoURL()},
			Target: Endpoint{URL: targetServer.RepoURL()},
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("expected receive-pack body consumption before disconnect")
	}

	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected bootstrap to return after dropped connection")
	}
	if err == nil {
		t.Fatal("expected push failure after dropped connection")
	}
}

func TestRun_IntegrationPlanSuggestsBootstrapOnEmptyTarget(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		DryRun:       true,
		ProtocolMode: protocolModeAuto,
	})
	if err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	if !result.DryRun || !result.BootstrapSuggested {
		t.Fatalf("expected bootstrap suggestion, got %+v", result)
	}
	if result.RelayReason != reasonEmptyTargetManagedRefs {
		t.Fatalf("expected bootstrap suggestion reason, got %+v", result)
	}
	if result.Relay {
		t.Fatalf("dry-run plan should not execute relay")
	}
}

func TestProbe_ContextCanceled(t *testing.T) {
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		_, err := Probe(ctx, Config{
			Source: Endpoint{URL: server.URL + "/repo.git"},
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("probe request did not reach server before timeout")
	}
	cancel()

	var err error
	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("probe did not return after cancellation")
	}
	if err == nil {
		t.Fatal("expected context cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestBootstrap_IntegrationInitialSyncToEmptyTarget(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 4)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Bootstrap(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		ShowStats:    true,
	})
	if err != nil {
		t.Fatalf("bootstrap failed: %v", err)
	}
	if result.Pushed != 1 || result.Blocked != 0 || len(result.Plans) != 1 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.Plans[0].Action != ActionCreate {
		t.Fatalf("expected create plan, got %+v", result.Plans[0])
	}

	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)

	if sourceServer.BytesOut(serviceUploadPack, metricPack) == 0 {
		t.Fatalf("expected source upload-pack response bytes")
	}
	if targetServer.Count(serviceReceivePack, metricPack) != 1 {
		t.Fatalf("expected one receive-pack POST, got %d", targetServer.Count(serviceReceivePack, metricPack))
	}
}

func TestBootstrap_IntegrationFailsWhenTargetRefExists(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	targetRepo, targetFS := newSourceRepo(t)
	makeCommits(t, targetRepo, targetFS, 1)

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	_, err := Bootstrap(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
	})
	if err == nil {
		t.Fatalf("expected bootstrap failure when target ref exists")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected existing-ref error, got %v", err)
	}
	if targetServer.Count(serviceReceivePack, metricPack) != 0 {
		t.Fatalf("expected no receive-pack POSTs, got %d", targetServer.Count(serviceReceivePack, metricPack))
	}
}

func TestBootstrap_IntegrationBatchedResumeMismatchClearsAndRetries(t *testing.T) {
	// When a temp ref from a previous run doesn't match any planned checkpoint
	// (e.g., the user changed --target-max-pack-bytes between runs), bootstrap
	// should delete the stale temp ref and start the branch fresh rather than
	// failing with a resume mismatch error.
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 100, 5_000)

	unrelatedRepo, unrelatedFS := newSourceRepo(t)
	makeCommits(t, unrelatedRepo, unrelatedFS, 1)
	unrelatedHead, err := unrelatedRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve unrelated head: %v", err)
	}

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(unrelatedRepo.Storer, targetRepo.Storer, nil); err != nil {
		t.Fatalf("copy unrelated objects: %v", err)
	}
	tempRef := planner.BootstrapTempRef(plumbing.NewBranchReferenceName(testBranch))
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(tempRef, unrelatedHead.Hash())); err != nil {
		t.Fatalf("set stale temp ref: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Bootstrap(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 350_000,
	})
	if err != nil {
		t.Fatalf("expected bootstrap to clear stale temp ref and succeed, got: %v", err)
	}
	if !result.Batching {
		t.Fatalf("expected batched bootstrap, got %+v", result)
	}
	if result.Pushed == 0 {
		t.Fatalf("expected pushed > 0, got %+v", result)
	}

	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)

	// Stale temp ref should have been cleaned up.
	if _, err := targetRepo.Reference(tempRef, true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("expected stale temp ref to be deleted, got err=%v", err)
	}
}

func TestBootstrap_IntegrationBatchedResumeAtFinalTipCutsOver(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 5, 200_000)
	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, nil); err != nil {
		t.Fatalf("copy source objects: %v", err)
	}
	tempRef := planner.BootstrapTempRef(plumbing.NewBranchReferenceName(testBranch))
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(tempRef, sourceHead.Hash())); err != nil {
		t.Fatalf("set temp ref: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Bootstrap(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 350_000,
	})
	if err != nil {
		t.Fatalf("batched bootstrap final-tip cutover failed: %v", err)
	}
	if !result.Relay || result.RelayMode != relayModeBootstrapBatch {
		t.Fatalf("expected batched bootstrap result, got %+v", result)
	}
	targetHead, err := targetRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve target head: %v", err)
	}
	if targetHead.Hash() != sourceHead.Hash() {
		t.Fatalf("expected target head %s, got %s", sourceHead.Hash(), targetHead.Hash())
	}
	if _, err := targetRepo.Reference(tempRef, true); err == nil {
		t.Fatalf("expected temp ref %s to be deleted", tempRef)
	}
}

func TestBootstrap_IntegrationBatchedResumeAfterCutoverOnlyDeletesTempRef(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 5, 200_000)
	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, nil); err != nil {
		t.Fatalf("copy source objects: %v", err)
	}
	targetRef := plumbing.NewBranchReferenceName(testBranch)
	tempRef := planner.BootstrapTempRef(targetRef)
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(targetRef, sourceHead.Hash())); err != nil {
		t.Fatalf("set target ref: %v", err)
	}
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(tempRef, sourceHead.Hash())); err != nil {
		t.Fatalf("set temp ref: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Bootstrap(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 350_000,
	})
	if err != nil {
		t.Fatalf("batched bootstrap cleanup rerun failed: %v", err)
	}
	if !result.Relay || result.RelayMode != relayModeBootstrapBatch {
		t.Fatalf("expected batched bootstrap result, got %+v", result)
	}
	targetHead, err := targetRepo.Reference(targetRef, true)
	if err != nil {
		t.Fatalf("resolve target head: %v", err)
	}
	if targetHead.Hash() != sourceHead.Hash() {
		t.Fatalf("expected target head %s, got %s", sourceHead.Hash(), targetHead.Hash())
	}
	if _, err := targetRepo.Reference(tempRef, true); err == nil {
		t.Fatalf("expected temp ref %s to be deleted", tempRef)
	}
}

func TestBootstrap_IntegrationBatchedDeleteFailureRecoversOnRetry(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 5, 200_000)
	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, nil); err != nil {
		t.Fatalf("copy source objects: %v", err)
	}
	targetRef := plumbing.NewBranchReferenceName(testBranch)
	tempRef := planner.BootstrapTempRef(targetRef)
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(tempRef, sourceHead.Hash())); err != nil {
		t.Fatalf("set temp ref: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	failDeleteOnce := true
	targetServer.commandHook = func(req *packp.UpdateRequests) *packp.ReportStatus {
		if !failDeleteOnce || len(req.Commands) != 1 {
			return nil
		}
		cmd := req.Commands[0]
		if cmd.Name != tempRef || !cmd.New.IsZero() {
			return nil
		}
		failDeleteOnce = false
		report := &packp.ReportStatus{}
		report.UnpackStatus = "ok"
		report.CommandStatuses = append(report.CommandStatuses, &packp.CommandStatus{
			ReferenceName: cmd.Name,
			Status:        "simulated temp-ref delete failure",
		})
		return report
	}

	cfg := Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 350_000,
	}

	if _, err := Bootstrap(context.Background(), cfg); err == nil {
		t.Fatal("expected first bootstrap retry to fail on temp-ref delete")
	}
	targetHead, err := targetRepo.Reference(targetRef, true)
	if err != nil {
		t.Fatalf("resolve target head after failed delete: %v", err)
	}
	if targetHead.Hash() != sourceHead.Hash() {
		t.Fatalf("expected target head %s after failed delete, got %s", sourceHead.Hash(), targetHead.Hash())
	}
	if _, err := targetRepo.Reference(tempRef, true); err != nil {
		t.Fatalf("expected temp ref %s to remain after failed delete: %v", tempRef, err)
	}

	result, err := Bootstrap(context.Background(), cfg)
	if err != nil {
		t.Fatalf("bootstrap retry after delete failure failed: %v", err)
	}
	if !result.Relay || result.RelayMode != relayModeBootstrapBatch {
		t.Fatalf("expected batched bootstrap result, got %+v", result)
	}
	if _, err := targetRepo.Reference(tempRef, true); err == nil {
		t.Fatalf("expected temp ref %s to be deleted after retry", tempRef)
	}
}

func TestBootstrap_IntegrationBatchedPackFailureResumesOnRetry(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 80, 5_000)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	cfg := Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 350_000,
	}

	targetRef := plumbing.NewBranchReferenceName(testBranch)
	tempRef := planner.BootstrapTempRef(targetRef)
	failedAfterProgress := false
	targetServer.receivePackHook = func(req *packp.UpdateRequests, hasPack bool) *packp.ReportStatus {
		if !hasPack || len(req.Commands) == 0 || req.Commands[0].Name != tempRef {
			return nil
		}
		if failedAfterProgress {
			return nil
		}
		if _, err := targetRepo.Reference(tempRef, true); err != nil {
			return nil
		}
		if _, err := targetRepo.Reference(targetRef, true); err == nil {
			return nil
		}
		failedAfterProgress = true
		report := &packp.ReportStatus{}
		report.UnpackStatus = "ok"
		for _, cmd := range req.Commands {
			report.CommandStatuses = append(report.CommandStatuses, &packp.CommandStatus{
				ReferenceName: cmd.Name,
				Status:        "simulated checkpoint pack failure",
			})
		}
		return report
	}

	if _, err := Bootstrap(context.Background(), cfg); err == nil {
		t.Fatal("expected first bootstrap attempt to fail on checkpoint pack push")
	}

	targetTemp, err := targetRepo.Reference(tempRef, true)
	if err != nil {
		t.Fatalf("resolve temp ref after failed checkpoint push: %v", err)
	}
	if targetTemp.Hash().IsZero() {
		t.Fatalf("expected non-zero temp ref after failed checkpoint push")
	}
	if _, err := targetRepo.Reference(targetRef, true); err == nil {
		t.Fatalf("expected target ref %s to remain absent after failed checkpoint push", targetRef)
	}

	result, err := Bootstrap(context.Background(), cfg)
	if err != nil {
		t.Fatalf("bootstrap retry after checkpoint pack failure failed: %v", err)
	}
	if !result.Relay || result.RelayMode != relayModeBootstrapBatch {
		t.Fatalf("expected batched bootstrap result, got %+v", result)
	}
	targetHead, err := targetRepo.Reference(targetRef, true)
	if err != nil {
		t.Fatalf("resolve target ref after retry: %v", err)
	}
	sourceHead, err := sourceRepo.Reference(targetRef, true)
	if err != nil {
		t.Fatalf("resolve source head after retry: %v", err)
	}
	if targetHead.Hash() != sourceHead.Hash() {
		t.Fatalf("expected target head %s after retry, got %s", sourceHead.Hash(), targetHead.Hash())
	}
	if _, err := targetRepo.Reference(tempRef, true); err == nil {
		t.Fatalf("expected temp ref %s to be deleted after retry", tempRef)
	}
}

func TestBootstrap_IntegrationBatchedLightweightTagCreatesWithoutExtraPack(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 80, 5_000)
	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewTagReferenceName("v1"), sourceHead.Hash())); err != nil {
		t.Fatalf("set lightweight tag: %v", err)
	}

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Bootstrap(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode:       protocolModeAuto,
		IncludeTags:        true,
		TargetMaxPackBytes: 350_000,
	})
	if err != nil {
		t.Fatalf("batched bootstrap with lightweight tag failed: %v", err)
	}
	if result.Pushed != 2 || !result.Batching || result.RelayMode != relayModeBootstrapBatch {
		t.Fatalf("unexpected result: %+v", result)
	}
	tagRef, err := targetRepo.Reference(plumbing.NewTagReferenceName("v1"), true)
	if err != nil {
		t.Fatalf("resolve target tag: %v", err)
	}
	if tagRef.Hash() != sourceHead.Hash() {
		t.Fatalf("expected target tag %s, got %s", sourceHead.Hash(), tagRef.Hash())
	}
}

func TestBootstrap_IntegrationBranchMapping(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Bootstrap(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		Mappings:     []RefMapping{{Source: "master", Target: "stable"}},
	})
	if err != nil {
		t.Fatalf("bootstrap mapping failed: %v", err)
	}
	if result.Pushed != 1 || len(result.Plans) != 1 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.Plans[0].TargetRef != plumbing.NewBranchReferenceName("stable") {
		t.Fatalf("expected stable target ref, got %+v", result.Plans[0])
	}

	sourceRef, err := sourceRepo.Reference(plumbing.NewBranchReferenceName("master"), true)
	if err != nil {
		t.Fatalf("resolve source ref: %v", err)
	}
	targetRef, err := targetRepo.Reference(plumbing.NewBranchReferenceName("stable"), true)
	if err != nil {
		t.Fatalf("resolve target ref: %v", err)
	}
	if sourceRef.Hash() != targetRef.Hash() {
		t.Fatalf("mapped target mismatch: source=%s target=%s", sourceRef.Hash(), targetRef.Hash())
	}
}

func TestBootstrap_IntegrationTags(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	head, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("source head: %v", err)
	}
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewTagReferenceName("v1"), head.Hash())); err != nil {
		t.Fatalf("set source tag: %v", err)
	}

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Bootstrap(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		IncludeTags:  true,
	})
	if err != nil {
		t.Fatalf("bootstrap tags failed: %v", err)
	}
	if result.Pushed != 2 || len(result.Plans) != 2 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if _, err := targetRepo.Reference(plumbing.NewTagReferenceName("v1"), true); err != nil {
		t.Fatalf("expected v1 tag on target: %v", err)
	}
}

func TestBootstrap_IntegrationPackLimit(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	_, err = Bootstrap(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		MaxPackBytes: 32,
	})
	if err == nil {
		t.Fatalf("expected bootstrap failure when pack exceeds threshold")
	}
	if !strings.Contains(err.Error(), "max-pack-bytes") {
		t.Fatalf("expected max-pack-bytes error, got %v", err)
	}
	if _, err := targetRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("expected target branch to remain absent, got %v", err)
	}
}

func TestRun_IntegrationResyncFetchesLessFromSource(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 10)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	if _, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}); err != nil {
		t.Fatalf("seed sync failed: %v", err)
	}

	fullSourcePackBytes := sourceServer.BytesOut(serviceUploadPack, metricPack)
	if fullSourcePackBytes == 0 {
		t.Fatalf("expected initial source upload-pack bytes")
	}
	if sourceServer.Haves(serviceUploadPack, metricPack) != 0 {
		t.Fatalf("expected no source haves on initial sync, got %d", sourceServer.Haves(serviceUploadPack, metricPack))
	}

	sourceServer.ResetMetrics()
	targetServer.ResetMetrics()

	makeCommits(t, sourceRepo, sourceFS, 1)

	result, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	})
	if err != nil {
		t.Fatalf("resync failed: %v", err)
	}
	if result.Pushed != 1 || result.Blocked != 0 {
		t.Fatalf("unexpected resync result: %+v", result)
	}

	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)

	deltaSourcePackBytes := sourceServer.BytesOut(serviceUploadPack, metricPack)
	if deltaSourcePackBytes == 0 {
		t.Fatalf("expected delta source upload-pack bytes")
	}
	if sourceServer.Wants(serviceUploadPack, metricPack) == 0 {
		t.Fatalf("expected source wants on resync")
	}
	if sourceServer.Haves(serviceUploadPack, metricPack) == 0 {
		t.Fatalf("expected source fetch to advertise haves on resync")
	}

	if targetServer.Count(serviceReceivePack, metricPack) != 1 {
		t.Fatalf("expected one receive-pack POST, got %d", targetServer.Count(serviceReceivePack, metricPack))
	}
	if targetServer.Count(serviceUploadPack, metricPack) != 0 {
		t.Fatalf("expected no target upload-pack POSTs, got %d", targetServer.Count(serviceUploadPack, metricPack))
	}
}

// TestRun_IntegrationIncrementalPushFailureRecoversOnRetry covers the
// failure-and-retry contract for the incremental relay path. When the
// receive-pack rejects the push (here, a one-shot "ng" status), the run
// must surface an error and leave the target unchanged — receive-pack
// only commits refs that the server itself reports as ok. A retry against
// the same source/target must then drive the incremental relay to
// completion, leaving the target at the new source head.
func TestRun_IntegrationIncrementalPushFailureRecoversOnRetry(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)
	targetRepo, _ := newSourceRepo(t)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	cfg := Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}

	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	branchRef := plumbing.NewBranchReferenceName(testBranch)
	preRetryHead, err := targetRepo.Reference(branchRef, true)
	if err != nil {
		t.Fatalf("target head after seed: %v", err)
	}

	// Advance source so the next sync produces a fast-forward update plan,
	// the only branch shape that takes the incremental relay path.
	makeCommits(t, sourceRepo, sourceFS, 1)
	sourceHead, err := sourceRepo.Reference(branchRef, true)
	if err != nil {
		t.Fatalf("source head: %v", err)
	}

	var pushAttempts int
	targetServer.receivePackHook = func(req *packp.UpdateRequests, _ bool) *packp.ReportStatus {
		pushAttempts++
		if pushAttempts > 1 {
			return nil
		}
		report := &packp.ReportStatus{}
		report.UnpackStatus = "ok"
		for _, cmd := range req.Commands {
			report.CommandStatuses = append(report.CommandStatuses, &packp.CommandStatus{
				ReferenceName: cmd.Name,
				Status:        "simulated incremental push failure",
			})
		}
		return report
	}

	if _, err := Run(context.Background(), cfg); err == nil {
		t.Fatal("expected first incremental sync to fail under injected push rejection")
	}

	afterFail, err := targetRepo.Reference(branchRef, true)
	if err != nil {
		t.Fatalf("target head after failed sync: %v", err)
	}
	if afterFail.Hash() != preRetryHead.Hash() {
		t.Fatalf("target advanced despite rejected push: pre=%s post=%s", preRetryHead.Hash(), afterFail.Hash())
	}

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("retry after incremental failure: %v", err)
	}
	if !result.Relay || result.RelayMode != relayModeIncremental {
		t.Fatalf("expected incremental relay on retry, got %+v", result)
	}
	if result.Pushed != 1 {
		t.Fatalf("expected exactly one pushed ref on retry, got %+v", result)
	}
	if pushAttempts != 2 {
		t.Fatalf("expected exactly two receive-pack attempts (fail + retry), got %d", pushAttempts)
	}

	finalHead, err := targetRepo.Reference(branchRef, true)
	if err != nil {
		t.Fatalf("target head after retry: %v", err)
	}
	if finalHead.Hash() != sourceHead.Hash() {
		t.Fatalf("target head not at source after retry: target=%s source=%s", finalHead.Hash(), sourceHead.Hash())
	}
}

func TestRun_IntegrationBranchMappingAndStats(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	targetRepo, _ := newSourceRepo(t)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:    Endpoint{URL: sourceServer.RepoURL()},
		Target:    Endpoint{URL: targetServer.RepoURL()},
		Mappings:  []RefMapping{{Source: "master", Target: "stable"}},
		ShowStats: true,
	})
	if err != nil {
		t.Fatalf("mapped sync failed: %v", err)
	}

	sourceRef, err := sourceRepo.Reference(plumbing.NewBranchReferenceName("master"), true)
	if err != nil {
		t.Fatalf("resolve source ref: %v", err)
	}
	targetRef, err := targetRepo.Reference(plumbing.NewBranchReferenceName("stable"), true)
	if err != nil {
		t.Fatalf("resolve target ref: %v", err)
	}
	if sourceRef.Hash() != targetRef.Hash() {
		t.Fatalf("mapped target mismatch: source=%s target=%s", sourceRef.Hash(), targetRef.Hash())
	}
	if !result.Stats.Enabled || len(result.Stats.Items) == 0 {
		t.Fatalf("expected stats to be populated")
	}
}

func TestRun_IntegrationDryRunPlansWithoutPush(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		DryRun:       true,
		ShowStats:    true,
	})
	if err != nil {
		t.Fatalf("dry-run plan failed: %v", err)
	}
	if !result.DryRun {
		t.Fatalf("expected dry-run result")
	}
	if result.Pushed != 0 {
		t.Fatalf("expected no pushed refs, got %+v", result)
	}
	if len(result.Plans) == 0 {
		t.Fatalf("expected at least one plan")
	}
	if targetServer.Count(serviceReceivePack, metricPack) != 0 {
		t.Fatalf("expected no receive-pack POSTs during dry-run, got %d", targetServer.Count(serviceReceivePack, metricPack))
	}
	if _, err := targetRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("expected target branch to remain absent, got %v", err)
	}
}

func TestRun_IntegrationUsesGitCredentialHelperFallback(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	const username = "oauth2"
	const password = "helper-secret"

	sourceServer := newAuthenticatedSmartHTTPRepoServer(t, sourceRepo, username, password)
	targetServer := newAuthenticatedSmartHTTPRepoServer(t, targetRepo, username, password)
	defer sourceServer.Close()
	defer targetServer.Close()

	originalCred := auth.GitCredentialCommand
	t.Cleanup(func() {
		auth.GitCredentialCommand = originalCred
	})
	auth.GitCredentialCommand = func(_ context.Context, op auth.CredentialOp, input string) ([]byte, error) {
		if !strings.Contains(input, "protocol=http\n") {
			t.Fatalf("expected protocol in credential input, got %q", input)
		}
		if !strings.Contains(input, "host=") {
			t.Fatalf("expected host in credential input, got %q", input)
		}
		if !strings.Contains(input, "path=repo.git\n") {
			t.Fatalf("expected repo path in credential input, got %q", input)
		}
		switch op {
		case auth.CredentialOpFill:
			return []byte("username=" + username + "\npassword=" + password + "\n\n"), nil
		case auth.CredentialOpApprove, auth.CredentialOpReject:
			return nil, nil
		default:
			t.Fatalf("unexpected git credential op %q", op)
			return nil, nil
		}
	}

	result, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	})
	if err != nil {
		t.Fatalf("sync with credential helper failed: %v", err)
	}
	if result.Pushed != 1 || result.Blocked != 0 {
		t.Fatalf("unexpected result: %+v", result)
	}

	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

func TestRun_IntegrationProtocolV2Source(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 4)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeV2,
	})
	if err != nil {
		t.Fatalf("initial v2 sync failed: %v", err)
	}
	if result.Protocol != protocolModeV2 {
		t.Fatalf("expected protocol v2, got %s", result.Protocol)
	}

	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)

	sourceServer.ResetMetrics()
	makeCommits(t, sourceRepo, sourceFS, 1)

	result, err = Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeV2,
	})
	if err != nil {
		t.Fatalf("resync v2 failed: %v", err)
	}
	if result.Protocol != protocolModeV2 {
		t.Fatalf("expected protocol v2 on resync, got %s", result.Protocol)
	}
	if sourceServer.Haves(serviceUploadPack, metricPack) == 0 {
		t.Fatalf("expected protocol v2 fetch to advertise haves on resync")
	}
}

func TestProbe_IntegrationProtocolV2Source(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)
	head, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("source head: %v", err)
	}
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewTagReferenceName("v1"), head.Hash())); err != nil {
		t.Fatalf("set source tag: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	defer sourceServer.Close()

	result, err := Probe(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		ProtocolMode: protocolModeV2,
		IncludeTags:  true,
		ShowStats:    true,
	})
	if err != nil {
		t.Fatalf("probe failed: %v", err)
	}

	if result.Protocol != protocolModeV2 {
		t.Fatalf("expected protocol v2, got %s", result.Protocol)
	}
	if len(result.RefPrefixes) != 2 || result.RefPrefixes[0] != "refs/heads/" || result.RefPrefixes[1] != "refs/tags/" {
		t.Fatalf("unexpected ref prefixes: %#v", result.RefPrefixes)
	}
	if len(result.Capabilities) == 0 {
		t.Fatalf("expected capabilities")
	}
	if len(result.Refs) < 2 {
		t.Fatalf("expected refs, got %#v", result.Refs)
	}
	if !result.Stats.Enabled || len(result.Stats.Items) == 0 {
		t.Fatalf("expected stats")
	}
}

func TestProbe_IntegrationTargetCapabilities(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 1)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Probe(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		ShowStats:    true,
	})
	if err != nil {
		t.Fatalf("probe with target failed: %v", err)
	}
	if result.TargetURL != targetServer.RepoURL() {
		t.Fatalf("unexpected target url %q", result.TargetURL)
	}
	if len(result.TargetCaps) == 0 {
		t.Fatalf("expected target capabilities")
	}
}

func TestFetch_IntegrationProtocolV2Source(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 4)

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	defer sourceServer.Close()

	result, err := Fetch(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		ProtocolMode: protocolModeV2,
		Branches:     []string{testBranch},
		ShowStats:    true,
	}, nil, nil)
	if err != nil {
		t.Fatalf("fetch failed: %v", err)
	}
	if result.Protocol != protocolModeV2 {
		t.Fatalf("expected protocol v2, got %s", result.Protocol)
	}
	if len(result.Wants) != 1 {
		t.Fatalf("expected one wanted ref, got %#v", result.Wants)
	}
	if result.FetchedObjects == 0 {
		t.Fatalf("expected fetched objects")
	}
	if !result.Stats.Enabled || len(result.Stats.Items) == 0 {
		t.Fatalf("expected stats")
	}

	sourceServer.ResetMetrics()
	result, err = Fetch(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		ProtocolMode: protocolModeV2,
		Branches:     []string{testBranch},
		ShowStats:    true,
	}, []string{testBranch}, nil)
	if err != nil {
		t.Fatalf("fetch with haves failed: %v", err)
	}
	if len(result.Haves) != 1 {
		t.Fatalf("expected one have, got %#v", result.Haves)
	}
	if sourceServer.Haves(serviceUploadPack, metricPack) == 0 {
		t.Fatalf("expected source fetch to advertise haves")
	}
}

func TestRun_IntegrationTagsPruneAndForce(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)
	targetRepo, targetFS := newSourceRepo(t)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	if _, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}); err != nil {
		t.Fatalf("seed sync failed: %v", err)
	}

	head, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("source head: %v", err)
	}
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewTagReferenceName("v1"), head.Hash())); err != nil {
		t.Fatalf("set source tag: %v", err)
	}
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewTagReferenceName("old"), head.Hash())); err != nil {
		t.Fatalf("set source old tag: %v", err)
	}

	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewTagReferenceName("stale"), head.Hash())); err != nil {
		t.Fatalf("set stale target tag: %v", err)
	}

	if _, err := Run(context.Background(), Config{
		Source:      Endpoint{URL: sourceServer.RepoURL()},
		Target:      Endpoint{URL: targetServer.RepoURL()},
		IncludeTags: true,
		Prune:       true,
	}); err != nil {
		t.Fatalf("tag sync failed: %v", err)
	}

	if _, err := targetRepo.Reference(plumbing.NewTagReferenceName("v1"), true); err != nil {
		t.Fatalf("expected v1 tag on target: %v", err)
	}
	if _, err := targetRepo.Reference(plumbing.NewTagReferenceName("stale"), true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("expected stale tag to be pruned, got %v", err)
	}

	makeCommits(t, sourceRepo, sourceFS, 1)
	makeCommits(t, targetRepo, targetFS, 1)

	if _, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}); err == nil {
		t.Fatalf("expected divergent sync without force to fail")
	}

	if _, err := Run(context.Background(), Config{
		Source:         Endpoint{URL: sourceServer.RepoURL()},
		Target:         Endpoint{URL: targetServer.RepoURL()},
		ForceWithLease: true,
	}); err != nil {
		t.Fatalf("expected forced sync to succeed: %v", err)
	}

	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

// TestRun_IntegrationPrunePreservesUnrelatedTargetBranchUnderFilter is the
// end-to-end counterpart to TestBuildPlansPrunePreservesUnrelatedBranchesUnderFilter
// in internal/planner. Once a user filters source refs with --branch or --map,
// --prune must only prune within that scope; branches that exist solely on the
// target are out of scope and must survive.
func TestRun_IntegrationPrunePreservesUnrelatedTargetBranchUnderFilter(t *testing.T) {
	const orphanBranch = "release"

	tests := []struct {
		name     string
		cfg      func(sourceURL, targetURL string) Config
		wantRefs []plumbing.ReferenceName
	}{
		{
			name: "branch filter --branch main --prune",
			cfg: func(sourceURL, targetURL string) Config {
				return Config{
					Source:   Endpoint{URL: sourceURL},
					Target:   Endpoint{URL: targetURL},
					Branches: []string{testBranch},
					Prune:    true,
				}
			},
			wantRefs: []plumbing.ReferenceName{
				plumbing.NewBranchReferenceName(testBranch),
				plumbing.NewBranchReferenceName(orphanBranch),
			},
		},
		{
			name: "rename mapping --map main:stable --prune",
			cfg: func(sourceURL, targetURL string) Config {
				return Config{
					Source:   Endpoint{URL: sourceURL},
					Target:   Endpoint{URL: targetURL},
					Mappings: []RefMapping{{Source: testBranch, Target: "stable"}},
					Prune:    true,
				}
			},
			wantRefs: []plumbing.ReferenceName{
				plumbing.NewBranchReferenceName("stable"),
				plumbing.NewBranchReferenceName(orphanBranch),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sourceRepo, sourceFS := newSourceRepo(t)
			makeCommits(t, sourceRepo, sourceFS, 2)
			targetRepo, _ := newSourceRepo(t)

			sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
			targetServer := newSmartHTTPRepoServer(t, targetRepo)
			targetServer.receivePackThinCap = true
			defer sourceServer.Close()
			defer targetServer.Close()

			if _, err := Run(context.Background(), Config{
				Source: Endpoint{URL: sourceServer.RepoURL()},
				Target: Endpoint{URL: targetServer.RepoURL()},
			}); err != nil {
				t.Fatalf("seed sync: %v", err)
			}

			targetHead, err := targetRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
			if err != nil {
				t.Fatalf("target head after seed: %v", err)
			}
			orphanRef := plumbing.NewBranchReferenceName(orphanBranch)
			if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(orphanRef, targetHead.Hash())); err != nil {
				t.Fatalf("seed orphan branch: %v", err)
			}

			if _, err := Run(context.Background(), tt.cfg(sourceServer.RepoURL(), targetServer.RepoURL())); err != nil {
				t.Fatalf("Run: %v", err)
			}

			for _, ref := range tt.wantRefs {
				if _, err := targetRepo.Reference(ref, true); err != nil {
					t.Fatalf("expected ref %s on target after filtered prune, got err=%v", ref, err)
				}
			}

			orphanAfter, err := targetRepo.Reference(orphanRef, true)
			if err != nil {
				t.Fatalf("orphan branch missing after filtered prune: %v", err)
			}
			if orphanAfter.Hash() != targetHead.Hash() {
				t.Fatalf("orphan branch hash changed: pre=%s post=%s", targetHead.Hash(), orphanAfter.Hash())
			}
		})
	}
}

func TestRun_IntegrationTagsPruneDeletesTargetLocalTag(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)
	targetRepo, targetFS := newSourceRepo(t)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	if _, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}); err != nil {
		t.Fatalf("seed sync failed: %v", err)
	}

	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("source head: %v", err)
	}
	sourceTag := plumbing.NewTagReferenceName("v1")
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(sourceTag, sourceHead.Hash())); err != nil {
		t.Fatalf("set source tag: %v", err)
	}

	makeCommits(t, targetRepo, targetFS, 1)
	targetOnlyHead, err := targetRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("target-only head: %v", err)
	}
	targetLocalTag := plumbing.NewTagReferenceName("prod-rollback")
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(targetLocalTag, targetOnlyHead.Hash())); err != nil {
		t.Fatalf("set target-local tag: %v", err)
	}
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(testBranch), sourceHead.Hash())); err != nil {
		t.Fatalf("reset target branch after target-local tag setup: %v", err)
	}

	result, err := Run(context.Background(), Config{
		Source:      Endpoint{URL: sourceServer.RepoURL()},
		Target:      Endpoint{URL: targetServer.RepoURL()},
		IncludeTags: true,
		Prune:       true,
	})
	if err != nil {
		t.Fatalf("tag prune sync failed: %v", err)
	}
	if result.Deleted != 1 {
		t.Fatalf("expected exactly one deleted ref, got %+v", result)
	}
	if _, err := targetRepo.Reference(sourceTag, true); err != nil {
		t.Fatalf("expected source tag on target: %v", err)
	}
	if _, err := targetRepo.Reference(targetLocalTag, true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("expected target-local tag to be pruned, got %v", err)
	}
}

// TestRun_IntegrationSyncPruneDeletesOrphanedBranch fills the gap between the
// existing tag-prune coverage (TestRun_IntegrationTagsPruneAndForce) and the
// replicate-mode branch-prune coverage (TestRun_IntegrationReplicatePruneDeletesOrphanedManagedRef):
// neither exercises sync-mode branch prune end-to-end. Without a filter,
// --prune must delete orphan target branches while leaving in-scope refs alone.
func TestRun_IntegrationSyncPruneDeletesOrphanedBranch(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)
	targetRepo, _ := newSourceRepo(t)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	if _, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	targetHead, err := targetRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("target head after seed: %v", err)
	}
	orphanRef := plumbing.NewBranchReferenceName("release")
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(orphanRef, targetHead.Hash())); err != nil {
		t.Fatalf("seed orphan branch: %v", err)
	}

	result, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
		Prune:  true,
	})
	if err != nil {
		t.Fatalf("sync --prune: %v", err)
	}
	if result.Deleted != 1 {
		t.Fatalf("expected exactly one deleted ref, got %+v", result)
	}

	if _, err := targetRepo.Reference(orphanRef, true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("expected orphan branch pruned, got err=%v", err)
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

// TestRun_IntegrationSyncPrunePreservesTargetTagWithoutIncludeTags pins the
// scope of --prune in sync mode: tags are only in scope when the user also
// passes --tags (IncludeTags). A tag that the target gained on its own —
// e.g. a release marker pushed after a previous sync — must survive a
// branch-only --prune run.
func TestRun_IntegrationSyncPrunePreservesTargetTagWithoutIncludeTags(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)
	targetRepo, _ := newSourceRepo(t)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	if _, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	targetHead, err := targetRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("target head after seed: %v", err)
	}
	targetTag := plumbing.NewTagReferenceName("deployed")
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(targetTag, targetHead.Hash())); err != nil {
		t.Fatalf("seed target-only tag: %v", err)
	}

	result, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
		Prune:  true,
	})
	if err != nil {
		t.Fatalf("sync --prune: %v", err)
	}
	if result.Deleted != 0 {
		t.Fatalf("expected no deletes when --tags is unset, got %+v", result)
	}

	tagAfter, err := targetRepo.Reference(targetTag, true)
	if err != nil {
		t.Fatalf("target-only tag missing after sync --prune: %v", err)
	}
	if tagAfter.Hash() != targetHead.Hash() {
		t.Fatalf("target-only tag hash changed: pre=%s post=%s", targetHead.Hash(), tagAfter.Hash())
	}
}

// TestRun_IntegrationSyncPruneTagsPreservesTagCreatedDuringSync simulates a
// race: the target gains a brand-new tag after git-sync has snapshotted its
// refs but before the receive-pack push lands. Even with --tags --prune, the
// new tag must survive — the prune set is built from the planning snapshot
// only, and the receive-pack protocol only acts on refs that appear in the
// command list. The injection point is the receive-pack hook on the test
// server: by the time it fires, target ref discovery is already complete and
// git-sync's plans are fixed.
func TestRun_IntegrationSyncPruneTagsPreservesTagCreatedDuringSync(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("source head: %v", err)
	}
	staleTag := plumbing.NewTagReferenceName("stale")
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(staleTag, sourceHead.Hash())); err != nil {
		t.Fatalf("set source stale tag: %v", err)
	}

	targetRepo, _ := newSourceRepo(t)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	if _, err := Run(context.Background(), Config{
		Source:      Endpoint{URL: sourceServer.RepoURL()},
		Target:      Endpoint{URL: targetServer.RepoURL()},
		IncludeTags: true,
	}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	// Drop the tag from source so the next sync produces a delete plan for it.
	if err := sourceRepo.Storer.RemoveReference(staleTag); err != nil {
		t.Fatalf("remove source stale tag: %v", err)
	}

	raceTag := plumbing.NewTagReferenceName("deployed")
	var once sync.Once
	targetServer.receivePackHook = func(_ *packp.UpdateRequests, _ bool) *packp.ReportStatus {
		// Fires after target ref discovery and after the planner has fixed
		// the delete set, but before the test server applies the commands.
		// This is the race window: the new tag is invisible to the snapshot
		// the planner already used, so it must not appear in any command.
		once.Do(func() {
			if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(raceTag, sourceHead.Hash())); err != nil {
				t.Fatalf("inject race tag: %v", err)
			}
		})
		return nil
	}

	result, err := Run(context.Background(), Config{
		Source:      Endpoint{URL: sourceServer.RepoURL()},
		Target:      Endpoint{URL: targetServer.RepoURL()},
		IncludeTags: true,
		Prune:       true,
	})
	if err != nil {
		t.Fatalf("sync --prune --tags: %v", err)
	}
	if result.Deleted != 1 {
		t.Fatalf("expected exactly one deleted ref (stale), got %+v", result)
	}

	if _, err := targetRepo.Reference(staleTag, true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("expected stale tag pruned, got err=%v", err)
	}
	tagAfter, err := targetRepo.Reference(raceTag, true)
	if err != nil {
		t.Fatalf("race-created tag missing after sync: %v", err)
	}
	if tagAfter.Hash() != sourceHead.Hash() {
		t.Fatalf("race-created tag hash changed: pre=%s post=%s", sourceHead.Hash(), tagAfter.Hash())
	}
}

func TestRun_IntegrationReplicateAgainstNoThinTarget(t *testing.T) {
	// Replicate must tolerate targets that advertise no-thin. For them the
	// relay never asks the source for a thin pack (planner.ThinPackAllowed),
	// so the relayed pack is self-contained and acceptable to a no-thin
	// receive-pack. go-git's own receive-pack advertises no-thin, and so does
	// any server built on it (e.g. entire-server).
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackNoThin = true
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
		Mode:   modeReplicate,
	})
	if err != nil {
		t.Fatalf("replicate against no-thin target failed: %v", err)
	}
	if result.OperationMode != modeReplicate {
		t.Fatalf("expected operation_mode=replicate, got %q", result.OperationMode)
	}
	if !result.Relay {
		t.Fatalf("expected relay execution against no-thin target, got %+v", result)
	}

	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

func TestPruneDeletesNothingInScopeRejectsPruneDeletes(t *testing.T) {
	s := &syncSession{
		cfg: Config{
			Prune: true,
		},
		target: &targetSession{
			refMap: map[plumbing.ReferenceName]plumbing.Hash{
				plumbing.NewBranchReferenceName("stale"): plumbing.NewHash("1111111111111111111111111111111111111111"),
			},
		},
	}
	desired := map[plumbing.ReferenceName]planner.DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("2222222222222222222222222222222222222222"),
			Kind:       planner.RefKindBranch,
		},
	}
	// The route composes this with desiredTargetRefsAbsent; here the in-scope
	// stale branch alone must disqualify the emptiness heuristic.
	if s.pruneDeletesNothingInScope(desired) {
		t.Fatal("expected bootstrap shortcut to be disabled when prune would delete managed refs")
	}
}

func TestReplicateBootstrapRoute(t *testing.T) {
	mainRef := plumbing.NewBranchReferenceName("main")
	markerRef := planner.BootstrapTempRef(mainRef)
	staleRef := plumbing.NewBranchReferenceName("stale")
	h1 := plumbing.NewHash("1111111111111111111111111111111111111111")
	h2 := plumbing.NewHash("2222222222222222222222222222222222222222")

	desired := map[plumbing.ReferenceName]planner.DesiredRef{
		mainRef: {
			SourceRef:  mainRef,
			TargetRef:  mainRef,
			SourceHash: h2,
			Kind:       planner.RefKindBranch,
		},
	}

	cases := []struct {
		name         string
		targetRefs   map[plumbing.ReferenceName]plumbing.Hash
		noPrune      bool
		nonBatchable bool
		want         bool
		wantReason   string
	}{
		{
			// ENT-2054: the interrupted-bootstrap artifact must select the
			// strategy that can resume it, not disqualify it.
			name:       "resume marker with branch absent routes to bootstrap",
			targetRefs: map[plumbing.ReferenceName]plumbing.Hash{markerRef: h1},
			want:       true,
			wantReason: reasonBootstrapResumeMarker,
		},
		{
			// The bootstrap planner refuses targets whose desired refs exist,
			// so a marker next to its completed branch (a leftover from a
			// failed temp-ref delete) must stay on the replicate path, where
			// prune removes it.
			name:       "marker with desired branch present stays on replicate",
			targetRefs: map[plumbing.ReferenceName]plumbing.Hash{markerRef: h1, mainRef: h2},
			want:       false,
		},
		{
			// The marker is a positive signal on its own: an additional stray
			// ref (aborted push, branch deleted upstream mid-bootstrap) must
			// not re-wedge the repo the way it disqualifies the emptiness
			// heuristic.
			name:       "marker plus stray undesired branch still routes to bootstrap",
			targetRefs: map[plumbing.ReferenceName]plumbing.Hash{markerRef: h1, staleRef: h1},
			want:       true,
			wantReason: reasonBootstrapResumeMarker,
		},
		{
			name:       "stray branch without marker stays on replicate",
			targetRefs: map[plumbing.ReferenceName]plumbing.Hash{staleRef: h1},
			want:       false,
		},
		{
			// An orphan marker (its branch deleted upstream mid-bootstrap) is
			// stale, not resume state: replicate creates the desired branches
			// and prunes the orphan in one pass, exactly as it did before the
			// resume route existed.
			name: "orphan marker for undesired branch stays on replicate",
			targetRefs: map[plumbing.ReferenceName]plumbing.Hash{
				planner.BootstrapTempRef(plumbing.NewBranchReferenceName("gone")): h1,
			},
			want: false,
		},
		{
			name:       "empty target routes via emptiness heuristic",
			targetRefs: map[plumbing.ReferenceName]plumbing.Hash{},
			want:       true,
			wantReason: reasonEmptyTargetManagedRefs,
		},
		{
			// A resume must be labeled as one even when the emptiness
			// heuristic would also pass (without prune there is no walk for
			// the marker to disqualify).
			name:       "marker without prune still labeled as resume",
			targetRefs: map[plumbing.ReferenceName]plumbing.Hash{markerRef: h1},
			noPrune:    true,
			want:       true,
			wantReason: reasonBootstrapResumeMarker,
		},
		{
			// A source that cannot batch would turn the resume into a
			// one-shot full pack — worse than replicate's marker-anchored
			// delta. The marker route stands down; the prune walk then also
			// yields to replicate, which keeps the marker as a fetch have.
			name:         "marker with non-batchable source falls back to replicate",
			targetRefs:   map[plumbing.ReferenceName]plumbing.Hash{markerRef: h1},
			nonBatchable: true,
			want:         false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &syncSession{
				cfg:    Config{Prune: !tc.noPrune, AllRefs: true},
				target: &targetSession{refMap: tc.targetRefs},
			}
			got, reason := s.replicateBootstrapRoute(desired, !tc.nonBatchable)
			if got != tc.want || reason != tc.wantReason {
				t.Fatalf("replicateBootstrapRoute = (%t, %q), want (%t, %q)", got, reason, tc.want, tc.wantReason)
			}
		})
	}
}

func TestRun_IntegrationReplicateOverwritesDivergentBranch(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	targetRepo, _ := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	// Seed: both sides at the latest commit.
	if _, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}); err != nil {
		t.Fatalf("seed sync failed: %v", err)
	}

	head, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("source head: %v", err)
	}
	headCommit, err := sourceRepo.CommitObject(head.Hash())
	if err != nil {
		t.Fatalf("load head commit: %v", err)
	}
	if len(headCommit.ParentHashes) == 0 {
		t.Fatalf("expected head to have a parent")
	}
	olderHash := headCommit.ParentHashes[0]

	// Rewind source's branch to an earlier commit. All objects still exist on
	// both sides, but the refs now disagree in a non-fast-forward way from the
	// target's perspective.
	branchRef := plumbing.NewBranchReferenceName(testBranch)
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(branchRef, olderHash)); err != nil {
		t.Fatalf("rewind source branch: %v", err)
	}

	// Baseline: plain sync refuses the non-fast-forward rewind without force.
	if _, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}); err == nil {
		t.Fatal("expected plain sync to refuse non-fast-forward overwrite without force")
	}

	result, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
		Mode:   modeReplicate,
	})
	if err != nil {
		t.Fatalf("replicate failed: %v", err)
	}
	if result.OperationMode != modeReplicate {
		t.Fatalf("expected operation_mode=replicate, got %q", result.OperationMode)
	}
	if result.Pushed != 1 || result.Blocked != 0 || result.Deleted != 0 {
		t.Fatalf("unexpected result counts: %+v", result)
	}
	if !result.Relay || result.RelayMode != "replicate" || result.RelayReason != "replicate-overwrite-relay" {
		t.Fatalf("expected replicate relay execution, got %+v", result)
	}

	got, err := targetRepo.Reference(branchRef, true)
	if err != nil {
		t.Fatalf("read target branch: %v", err)
	}
	if got.Hash() != olderHash {
		t.Fatalf("expected target branch retargeted to %s, got %s", olderHash, got.Hash())
	}
}

func TestRun_IntegrationReplicateKeepsRelayResultPastRefusedDelete(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	targetRepo, _ := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	head, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("source head: %v", err)
	}
	staleRef := plumbing.NewBranchReferenceName("stale")
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(staleRef, head.Hash())); err != nil {
		t.Fatalf("create source stale branch: %v", err)
	}
	if _, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}); err != nil {
		t.Fatalf("seed sync failed: %v", err)
	}

	if err := sourceRepo.Storer.RemoveReference(staleRef); err != nil {
		t.Fatalf("remove source stale branch: %v", err)
	}
	makeCommits(t, sourceRepo, sourceFS, 1)

	targetServer.commandHook = func(req *packp.UpdateRequests) *packp.ReportStatus {
		report := &packp.ReportStatus{UnpackStatus: "ok"}
		for _, cmd := range req.Commands {
			if cmd.Name != staleRef || !cmd.New.IsZero() {
				return nil
			}
			report.CommandStatuses = append(report.CommandStatuses, &packp.CommandStatus{
				ReferenceName: cmd.Name,
				Status:        "deletion prohibited",
			})
		}
		return report
	}

	result, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
		Mode:   modeReplicate,
		Prune:  true,
	})
	var rejected *gitproto.RefRejectedError
	if !errors.As(err, &rejected) || rejected.Ref != staleRef.String() {
		t.Fatalf("Run() error = %v, want the refused delete of %s", err, staleRef)
	}
	if !result.Relay || result.RelayMode != "replicate" || result.RelayReason != "replicate-overwrite-relay" {
		t.Fatalf("expected the relay that landed to be reported, got %+v", result)
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

func TestRun_IntegrationReplicateBootstrapBatchesWhenConfigured(t *testing.T) {
	// Large bootstrap-relay pushes can overwhelm targets with body-size
	// limits (e.g. go-git-based receive-pack on raft-backed storage).
	// Replicate falls back through the bootstrap strategy for empty targets,
	// and must honor TargetMaxPackBytes so callers can split a huge push
	// into tractable receive-pack POSTs. Without this plumbing the replicate
	// CLI flag would be silently ignored.
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 100, 5_000)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		Mode:               modeReplicate,
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 350_000, // force > 1 batch for the generated pack
	})
	if err != nil {
		t.Fatalf("replicate with batched bootstrap failed: %v", err)
	}
	if result.OperationMode != modeReplicate {
		t.Fatalf("expected operation_mode=replicate, got %q", result.OperationMode)
	}
	if !result.Batching || result.BatchCount < 2 {
		t.Fatalf("expected batched bootstrap inside replicate, got batching=%t batch_count=%d result=%+v",
			result.Batching, result.BatchCount, result)
	}

	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

// TestRun_IntegrationReplicateBatchesMissingRefsAfterTargetBodyLimit covers the
// replicate run after a bootstrap cut short once the trunk landed: the trunk
// is on the target, the other branches are not, and the pack that would create
// them all is over the target's body limit. Replicate must create them in
// batches instead of sending that pack again on every run.
func TestRun_IntegrationReplicateBatchesMissingRefsAfterTargetBodyLimit(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)
	trunkRef := plumbing.NewBranchReferenceName(testBranch)
	trunk, err := sourceRepo.Reference(trunkRef, true)
	if err != nil {
		t.Fatalf("resolve trunk: %v", err)
	}

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{trunkRef}); err != nil {
		t.Fatalf("copy trunk to target: %v", err)
	}

	// Stack one branch on each large commit, then move the trunk back so only
	// the branches carry them.
	const branches = 6
	makeLargeCommits(t, sourceRepo, sourceFS, branches, 100_000)
	tip, err := sourceRepo.Reference(trunkRef, true)
	if err != nil {
		t.Fatalf("resolve tip: %v", err)
	}
	hash := tip.Hash()
	branchRefs := make([]plumbing.ReferenceName, 0, branches)
	for i := branches - 1; i >= 0; i-- {
		ref := plumbing.NewBranchReferenceName(fmt.Sprintf("feature-%d", i))
		if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(ref, hash)); err != nil {
			t.Fatalf("set %s: %v", ref, err)
		}
		branchRefs = append(branchRefs, ref)
		commit, err := sourceRepo.CommitObject(hash)
		if err != nil {
			t.Fatalf("read commit %s: %v", hash, err)
		}
		hash = commit.ParentHashes[0]
	}
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(trunkRef, trunk.Hash())); err != nil {
		t.Fatalf("reset trunk: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackBodyLimit = 300_000
	defer sourceServer.Close()
	defer targetServer.Close()

	created := map[plumbing.ReferenceName]plumbing.Hash{}
	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		Mode:         modeReplicate,
		Prune:        true,
		ProtocolMode: protocolModeAuto,
		OnProgress: func(e ProgressEvent) {
			if e.Kind == ProgressRefCreated {
				created[e.Ref] = e.Hash
			}
		},
	})
	if err != nil {
		t.Fatalf("replicate after target body limit failed: %v", err)
	}
	if result.RelayMode != relayModeBootstrapBatch || result.RelayReason != planner.ReasonReplicatePackRejected || !result.Batching {
		t.Fatalf("expected batched creates after the rejected replicate pack, got %+v", result)
	}
	if result.Pushed != branches {
		t.Fatalf("Pushed = %d, want %d", result.Pushed, branches)
	}
	for _, ref := range append(branchRefs, trunkRef) {
		assertHeadsMatch(t, sourceRepo, targetRepo, ref.Short())
	}
	// The fallback into batched bootstrap reports like any other bootstrap:
	// its planning figures and a progress event for every branch it created.
	planned := result.Planning
	if planned.SourceRefs < branches+1 || planned.BranchesTotal != branches ||
		planned.BranchesPlanned+planned.BranchesSubsumed != branches || planned.PlanningNanos <= 0 {
		t.Errorf("Planning = %+v, want all %d missing branches planned", planned, branches)
	}
	for _, ref := range branchRefs {
		want, err := sourceRepo.Reference(ref, true)
		if err != nil {
			t.Fatalf("resolve %s: %v", ref, err)
		}
		if created[ref] != want.Hash() {
			t.Errorf("progress for %s = %s, want created at %s", ref, created[ref], want.Hash())
		}
	}
	if _, ok := created[trunkRef]; ok {
		t.Errorf("progress reported %s created, but it was already on the target", trunkRef)
	}
}

// TestRun_IntegrationReplicateRejectedPackUpdateUsesCreatedRefs covers the
// update pushed after the batched creates. The trunk moves onto a branch
// those creates delivered, so the update pack must offer that branch as a
// have, or it re-sends the branch's history and hits the limit again.
func TestRun_IntegrationReplicateRejectedPackUpdateUsesCreatedRefs(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)
	trunkRef := plumbing.NewBranchReferenceName(testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{trunkRef}); err != nil {
		t.Fatalf("copy trunk to target: %v", err)
	}

	makeLargeCommits(t, sourceRepo, sourceFS, 4, 100_000)
	featureRef := plumbing.NewBranchReferenceName("feature")
	syncertest.SetRefAtBranch(t, sourceRepo, featureRef, testBranch)
	makeCommits(t, sourceRepo, sourceFS, 1)

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackBodyLimit = 300_000
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		Mode:         modeReplicate,
		Prune:        true,
		ProtocolMode: protocolModeAuto,
	})
	if err != nil {
		t.Fatalf("replicate after target body limit failed: %v", err)
	}
	if result.RelayReason != planner.ReasonReplicatePackRejected || result.Pushed != 2 {
		t.Fatalf("expected the batched create and the update, got %+v", result)
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
	assertHeadsMatch(t, sourceRepo, targetRepo, "feature")
}

// TestRun_IntegrationReplicateRejectedPackCreateMovedConcurrently covers a
// create that another sync of the same target delivers at a different hash
// while this run's pack is being refused. Two syncs can overlap when the lease
// fails open, and the run cannot tell whether the other one saw an older
// source or a newer one. So it must neither treat the ref as done nor
// overwrite it: it resends the create, the target refuses it as existing, and
// the run fails with the retryable ErrTargetRefMoved, leaving the ref as the
// other sync wrote it.
func TestRun_IntegrationReplicateRejectedPackCreateMovedConcurrently(t *testing.T) {
	fx := newReplicateConcurrentCreateFixture(t)
	// The other sync installs the ref at the trunk's commit, which the
	// target already holds. Which commit it is does not matter, only that
	// it is not this run's source commit.
	fx.writer.install = func() {
		if err := fx.targetRepo.Storer.SetReference(plumbing.NewHashReference(fx.ref, fx.trunk)); err != nil {
			t.Errorf("install %s concurrently: %v", fx.ref, err)
		}
	}
	// Refuse a create whose ref exists the way entire-server does, with
	// "already exists". go-git's server says "failed to update ref", which
	// fails the run too but is not classified as a concurrent move.
	fx.targetServer.receivePackHook = func(req *packp.UpdateRequests, _ bool) *packp.ReportStatus {
		var exists []plumbing.ReferenceName
		for _, cmd := range req.Commands {
			if _, err := fx.targetRepo.Reference(cmd.Name, false); err == nil && cmd.Old.IsZero() {
				exists = append(exists, cmd.Name)
			}
		}
		if len(exists) == 0 {
			return nil
		}
		// The report applies nothing, so it may only cover refused commands.
		if len(exists) != len(req.Commands) {
			t.Errorf("request mixes refused creates %v with other commands: %+v", exists, req.Commands)
		}
		return syncertest.DenyRefsReport(req, "already exists", exists...)
	}

	result, err := fx.run(t)
	if !errors.Is(err, gitproto.ErrTargetRefMoved) {
		t.Fatalf("expected an error satisfying errors.Is(err, ErrTargetRefMoved), got %v", err)
	}
	if result.RelayReason != planner.ReasonReplicatePackRejected {
		t.Fatalf("expected the rejected-pack fallback, got %+v", result)
	}
	// The batched create landed; only x was refused.
	assertHeadsMatch(t, fx.sourceRepo, fx.targetRepo, "feature")
	got, err := fx.targetRepo.Reference(fx.ref, false)
	if err != nil {
		t.Fatalf("resolve target %s: %v", fx.ref, err)
	}
	if got.Hash() != fx.trunk {
		t.Fatalf("target %s = %s, want %s as the other sync left it", fx.ref, got.Hash(), fx.trunk)
	}

	// Both commands for x must be creates: the retry may not name the hash
	// the other sync left as its old value, or it would overwrite it.
	cmds := fx.writer.seen()
	if len(cmds) != 2 {
		t.Fatalf("expected the refused pack's create and one retried create for %s, got %d commands: %+v", fx.ref, len(cmds), cmds)
	}
	if retry := cmds[1]; !retry.Old.IsZero() || retry.New != fx.source {
		t.Fatalf("expected retried create %s 0 -> %s, got %s -> %s", fx.ref, fx.source, retry.Old, retry.New)
	}
}

// TestRun_IntegrationReplicateRejectedPackCreateAppliedConcurrently covers a
// create that another sync delivers at exactly this run's source hash while
// this run's pack is being refused. The target already holds what the run
// wants, so the ref is done and must not be pushed again.
func TestRun_IntegrationReplicateRejectedPackCreateAppliedConcurrently(t *testing.T) {
	fx := newReplicateConcurrentCreateFixture(t)
	// The other sync delivered the ref together with its history.
	fx.writer.install = func() {
		if err := copyRefsAndObjects(fx.sourceRepo.Storer, fx.targetRepo.Storer, []plumbing.ReferenceName{fx.ref}); err != nil {
			t.Errorf("install %s concurrently: %v", fx.ref, err)
		}
	}

	result, err := fx.run(t)
	if err != nil {
		t.Fatalf("replicate after target body limit failed: %v", err)
	}
	if result.RelayReason != planner.ReasonReplicatePackRejected {
		t.Fatalf("expected the rejected-pack fallback, got %+v", result)
	}
	assertHeadsMatch(t, fx.sourceRepo, fx.targetRepo, "feature")
	assertHeadsMatch(t, fx.sourceRepo, fx.targetRepo, fx.ref.Short())
	if cmds := fx.writer.seen(); len(cmds) != 1 {
		t.Fatalf("expected only the refused create for %s, got %d commands: %+v", fx.ref, len(cmds), cmds)
	}
}

// replicateConcurrentCreateFixture is a replicate run whose single pack the
// target refuses for its size: the trunk is already on the target, and the
// run creates feature, whose history is over the limit, and x, one small
// commit past it.
type replicateConcurrentCreateFixture struct {
	sourceRepo, targetRepo     *git.Repository
	sourceServer, targetServer *smartHTTPRepoServer
	writer                     *concurrentRefWriter
	ref                        plumbing.ReferenceName
	trunk, source              plumbing.Hash
}

func newReplicateConcurrentCreateFixture(t *testing.T) *replicateConcurrentCreateFixture {
	t.Helper()
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)
	trunkRef := plumbing.NewBranchReferenceName(testBranch)
	trunk, err := sourceRepo.Reference(trunkRef, true)
	if err != nil {
		t.Fatalf("resolve trunk: %v", err)
	}

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{trunkRef}); err != nil {
		t.Fatalf("copy trunk to target: %v", err)
	}

	makeLargeCommits(t, sourceRepo, sourceFS, 4, 100_000)
	syncertest.SetRefAtBranch(t, sourceRepo, plumbing.NewBranchReferenceName("feature"), testBranch)
	makeCommits(t, sourceRepo, sourceFS, 1)
	ref := plumbing.NewBranchReferenceName("x")
	source := syncertest.SetRefAtBranch(t, sourceRepo, ref, testBranch)
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(trunkRef, trunk.Hash())); err != nil {
		t.Fatalf("reset trunk: %v", err)
	}

	fx := &replicateConcurrentCreateFixture{
		sourceRepo: sourceRepo, targetRepo: targetRepo,
		sourceServer: newSmartHTTPRepoServerV2(t, sourceRepo),
		targetServer: newSmartHTTPRepoServer(t, targetRepo),
		writer:       &concurrentRefWriter{ref: ref},
		ref:          ref, trunk: trunk.Hash(), source: source,
	}
	fx.targetServer.receivePackBodyLimit = 300_000
	fx.targetServer.receivePackRaw = fx.writer.observe
	t.Cleanup(fx.sourceServer.Close)
	t.Cleanup(fx.targetServer.Close)
	return fx
}

// run replicates the fixture and checks that the first command for ref was
// the refused pack's create. The caller checks the run's outcome.
func (fx *replicateConcurrentCreateFixture) run(t *testing.T) (Result, error) {
	t.Helper()
	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: fx.sourceServer.RepoURL()},
		Target:       Endpoint{URL: fx.targetServer.RepoURL()},
		Mode:         modeReplicate,
		Prune:        true,
		ProtocolMode: protocolModeAuto,
	})
	if got := fx.writer.seen(); len(got) == 0 || !got[0].Old.IsZero() || got[0].New != fx.source {
		t.Fatalf("expected the refused pack to create %s at %s first, got %+v", fx.ref, fx.source, got)
	}
	return result, err
}

// concurrentRefWriter stands in for another sync of the same target. It is a
// receivePackRaw hook that records every command for ref and, while the first
// request carrying one is being received — the pack the body limit refuses —
// runs install to write the ref the way the other sync would. It then hands
// the request on to the server unchanged.
type concurrentRefWriter struct {
	ref plumbing.ReferenceName
	// install runs on the server goroutine before the request is answered,
	// so the run cannot observe the target between its push and the write.
	// It runs while mu is held, so it must not call seen.
	install func()

	mu   sync.Mutex
	cmds []packp.Command
}

func (w *concurrentRefWriter) observe(_ http.ResponseWriter, r *http.Request) bool {
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))

	req := &packp.UpdateRequests{}
	if err := req.Decode(bytes.NewReader(body)); err != nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, cmd := range req.Commands {
		if cmd.Name != w.ref {
			continue
		}
		if len(w.cmds) == 0 && w.install != nil {
			w.install()
		}
		w.cmds = append(w.cmds, *cmd)
	}
	return false
}

// seen returns the commands for ref the target has received, in order.
func (w *concurrentRefWriter) seen() []packp.Command {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]packp.Command(nil), w.cmds...)
}

// refCreateDenier is a receive-pack hook that refuses to create one ref while
// applying every other command in the same request for real.
//
// syncertest.DenyRefsReport cannot stand in: it builds statuses but applies
// nothing, and a non-nil report short-circuits the test server before it
// applies anything either. For a bootstrap cutover that would leave the temp
// ref at the previous checkpoint and make the delete that follows carry a
// stale Old — a shape a real receive-pack would reject, hiding the behaviour
// under test behind a second failure. Applying the rest keeps the sequence
// faithful: the marker genuinely reaches the final checkpoint, and is then
// genuinely destroyed or kept.
//
// Requires receivePackUnpackForHook on the server, since the objects behind
// the commands it applies arrive in the pack this report short-circuits.
type refCreateDenier struct {
	repo   *git.Repository
	ref    plumbing.ReferenceName
	reason string

	// The httptest handler runs on its own goroutine while the test drives
	// Run, so both fields below are shared state.
	mu sync.Mutex
	// off lets a later run through, so a test can assert what the retry does
	// once the target stops refusing the create.
	off bool
	// denials counts requests answered with an ng for ref, so a test can
	// confirm the create was actually attempted rather than never sent.
	denials int
}

// allow stops refusing the create.
func (d *refCreateDenier) allow() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.off = true
}

// denialCount returns how many requests have been answered with an ng.
func (d *refCreateDenier) denialCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.denials
}

func (d *refCreateDenier) hook(req *packp.UpdateRequests, _ bool) *packp.ReportStatus {
	carriesRef := false
	for _, cmd := range req.Commands {
		if cmd.Name == d.ref {
			carriesRef = true
		}
	}
	d.mu.Lock()
	skip := d.off || !carriesRef
	if !skip {
		d.denials++
	}
	d.mu.Unlock()
	if skip {
		return nil // ordinary checkpoint and delete pushes apply normally
	}
	// Bare reasons: go-git encodes "ng <ref> <Status>", so a status carrying
	// its own "ng " prefix reaches the operator doubled.
	return applyCommandsExcept(d.repo.Storer, req, d.ref, d.reason)
}

// applyCommandsExcept applies every ref command in req to storer and reports
// the outcome per command, answering "ng <reason>" for except and enforcing
// each command's Old as a real receive-pack's compare-and-swap does — without
// which a fixture accepts the stale-Old updates it exists to catch.
func applyCommandsExcept(
	storer storer.Storer,
	req *packp.UpdateRequests,
	except plumbing.ReferenceName,
	reason string,
) *packp.ReportStatus {
	report := &packp.ReportStatus{UnpackStatus: "ok"}
	for _, cmd := range req.Commands {
		status := "ok"
		switch {
		case cmd.Name == except:
			status = reason
		case cmd.Old != currentRefHash(storer, cmd.Name):
			status = fmt.Sprintf("stale info, expected %s", cmd.Old)
		case cmd.New.IsZero():
			if err := storer.RemoveReference(cmd.Name); err != nil {
				status = err.Error()
			}
		default:
			if err := storer.SetReference(plumbing.NewHashReference(cmd.Name, cmd.New)); err != nil {
				status = err.Error()
			}
		}
		report.CommandStatuses = append(report.CommandStatuses, &packp.CommandStatus{
			ReferenceName: cmd.Name,
			Status:        status,
		})
	}
	return report
}

// currentRefHash returns a storer's value for name, zero when absent — the
// value a push command's Old must match.
func currentRefHash(s storer.Storer, name plumbing.ReferenceName) plumbing.Hash {
	ref, err := s.Reference(name)
	if err != nil {
		return plumbing.ZeroHash
	}
	return ref.Hash()
}

// unpackPushedObjects decodes the packfile in a receive-pack body, if any, into
// storer.
func unpackPushedObjects(s storer.Storer, body []byte) error {
	offset := receivePackPackOffset(body)
	if offset < 0 {
		return nil
	}
	return packfile.UpdateObjectStorage(s, bytes.NewReader(body[offset:]))
}

func TestReceivePackPackOffset(t *testing.T) {
	pktLine := func(payload string) string {
		return fmt.Sprintf("%04x%s", len(payload)+4, payload)
	}
	// A ref whose name contains the literal the old scan looked for.
	cmd := pktLine("0000000000000000000000000000000000000000 1111111111111111111111111111111111111111 refs/heads/PACKAGING\x00report-status")
	refsOnly := cmd + "0000"
	withPack := refsOnly + "PACK\x00\x00\x00\x02"

	if got := receivePackPackOffset([]byte(refsOnly)); got != -1 {
		t.Errorf("offset in a ref-only body = %d, want -1 (the ref name is not a packfile)", got)
	}
	if got, want := receivePackPackOffset([]byte(withPack)), len(refsOnly); got != want {
		t.Errorf("offset = %d, want %d (just past the flush)", got, want)
	}
	if got := receivePackPackOffset([]byte("garbage")); got != -1 {
		t.Errorf("offset in an undecodable body = %d, want -1", got)
	}
}

// receivePackPackOffset returns the index in a receive-pack request body where
// the packfile begins, or -1 when the request carries none. It walks the
// pkt-line framing to the flush that ends the command list, rather than
// searching the body for "PACK": a ref named refs/heads/PACKAGING would put
// that literal in the command list and yield an offset inside it.
func receivePackPackOffset(body []byte) int {
	for i := 0; i+4 <= len(body); {
		length, err := strconv.ParseUint(string(body[i:i+4]), 16, 32)
		if err != nil {
			return -1
		}
		if length == 0 { // flush-pkt: the command list ends here
			if i+4 >= len(body) {
				return -1
			}
			return i + 4
		}
		if length < 4 || i+int(length) > len(body) {
			return -1
		}
		i += int(length)
	}
	return -1
}

func TestRun_IntegrationBatchedCutoverKeepsResumeMarkerOnRejectedCreate(t *testing.T) {
	// A batched bootstrap's temp ref (refs/gitsync/bootstrap/heads/<branch>)
	// is the only record of how far the import got. The cutover push carries
	// two commands in one request — advance the temp ref to the final
	// checkpoint, and create the real branch there — and the temp ref is
	// deleted immediately afterwards on the strength of that push returning
	// no error.
	//
	// Under BestEffort a nil push error does not mean the create landed:
	// gitproto hands a per-ref "ng" to OnRejection and returns nil. So a
	// target that refuses the branch create (protected branch, pre-receive
	// policy) leaves the branch absent AND has its resume marker deleted, and
	// the run reports success. Every object pushed so far is then unreferenced
	// on the target: nothing points at it, so the next run has no fetch have
	// to negotiate against and re-transfers the whole history — on precisely
	// the large repositories batching exists for.
	//
	// The marker must survive a create this run cannot confirm.
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 80, 5_000)
	branchRef := plumbing.NewBranchReferenceName(testBranch)
	tempRef := planner.BootstrapTempRef(branchRef)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	// Refuse only the branch create; every other command in that request is
	// applied for real, objects included (see refCreateDenier).
	denier := &refCreateDenier{repo: targetRepo, ref: branchRef, reason: "deny creating a protected branch"}
	targetServer.receivePackHook = denier.hook
	targetServer.receivePackUnpackForHook = true

	result, err := Run(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		Mode:               modeReplicate,
		AllRefs:            true,
		IncludeTags:        true,
		Prune:              true,
		BestEffort:         true,
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 350_000, // force > 1 batch, so a checkpoint exists to lose
	})
	if err != nil {
		t.Fatalf("expected the best-effort run to succeed despite the rejected create: %v", err)
	}

	// Test setup, not the property under test: without these the assertion
	// below would pass for the wrong reasons.
	if denier.denialCount() == 0 {
		t.Fatal("test setup: the cutover push never carried the branch create")
	}
	if result.BatchCount < 2 {
		t.Fatalf("test setup: expected a batched bootstrap with checkpoints to lose, got batch_count=%d", result.BatchCount)
	}
	if _, err := targetRepo.Reference(branchRef, true); err == nil {
		t.Fatalf("test setup: expected %s to stay absent after the rejected create", branchRef)
	}

	// The rejection itself has to reach the operator; it always did, and a
	// marker kept silently would be its own bug.
	if result.Warned != 1 || result.Pushed != 0 {
		t.Errorf("rejected create reported as pushed=%d warned=%d, want 0/1", result.Pushed, result.Warned)
	}
	var warnedPlan bool
	for _, plan := range result.Plans {
		if plan.TargetRef != branchRef {
			continue
		}
		warnedPlan = true
		if plan.Action != ActionWarn {
			t.Errorf("branch plan Action=%s, want warn", plan.Action)
		}
		// go-git encodes "ng <ref> <status>", so a status that carries its own
		// "ng " reaches the operator doubled — the fixture must not.
		if !strings.Contains(plan.Reason, "deny creating a protected branch") || strings.Contains(plan.Reason, "ng deny") {
			t.Errorf("branch plan Reason=%q, want the target's bare ng reason", plan.Reason)
		}
	}
	if !warnedPlan {
		t.Errorf("no plan for %s in the result", branchRef)
	}

	marker, err := targetRepo.Reference(tempRef, true)
	if err != nil {
		t.Fatalf("resume marker %s was deleted after a branch create the run could not confirm: %v\n"+
			"the run reported success (pushed=%d warned=%d, %d checkpoint packs) while leaving the target "+
			"with neither the branch nor the marker, so the next run re-transfers the whole history",
			tempRef, err, result.Pushed, result.Warned, result.BatchCount)
	}
	// A marker is only a resume position if the objects under it are on the
	// target; a ref at a hash the target cannot resolve resumes nothing.
	if _, err := targetRepo.CommitObject(marker.Hash()); err != nil {
		t.Fatalf("resume marker %s points at %s, which the target cannot resolve: %v",
			tempRef, planner.ShortHash(marker.Hash()), err)
	}
}

func TestRun_IntegrationBatchedCutoverResumesAfterRejectedCreate(t *testing.T) {
	// The other half of the property: a marker kept through a rejected create
	// has to be worth keeping. Once the target accepts the branch, the retry
	// must finish the import from the marker — no checkpoint re-pushed, no
	// history re-fetched — and only then delete it.
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 80, 5_000)
	branchRef := plumbing.NewBranchReferenceName(testBranch)
	tempRef := planner.BootstrapTempRef(branchRef)
	sourceHead, err := sourceRepo.Reference(branchRef, true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	// Refuse the create on the first run, then let it through on the second.
	denier := &refCreateDenier{repo: targetRepo, ref: branchRef, reason: "deny creating a protected branch"}
	targetServer.receivePackHook = denier.hook
	targetServer.receivePackUnpackForHook = true

	cfg := Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		Mode:               modeReplicate,
		AllRefs:            true,
		IncludeTags:        true,
		Prune:              true,
		BestEffort:         true,
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 350_000,
	}

	first, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if first.BatchCount < 2 || denier.denialCount() == 0 {
		t.Fatalf("test setup: expected a batched bootstrap with a refused create, got batch_count=%d denials=%d",
			first.BatchCount, denier.denialCount())
	}
	marker, err := targetRepo.Reference(tempRef, true)
	if err != nil {
		t.Fatalf("resume marker %s missing after the rejected create: %v", tempRef, err)
	}
	// At the final checkpoint, not the penultimate one: the whole import is
	// what the retry must be able to skip, including the pack the create rode.
	if marker.Hash() != sourceHead.Hash() {
		t.Fatalf("resume marker at %s, want the final checkpoint %s — the retry would re-push the last batch",
			planner.ShortHash(marker.Hash()), planner.ShortHash(sourceHead.Hash()))
	}
	if got, want := assertHistoryCompleteFrom(t, targetRepo, marker.Hash()), commitCount(t, sourceRepo, branchRef); got != want {
		t.Errorf("marker reaches %d commits on the target, source has %d — the import is short a batch", got, want)
	}
	// Measured on the target, not the source: what a lost marker costs is the
	// re-push of everything already delivered. (The source side is not
	// measurable here — this test server advertises the fetch filter but
	// ignores it, so even a commit-graph fetch comes back whole.)
	firstBytesIn := targetServer.BytesIn(serviceReceivePack, metricPack)
	targetServer.ResetMetrics()

	denier.allow()

	second, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("resuming run: %v", err)
	}
	if second.RelayReason != planner.ReasonBootstrapResumeMarker {
		t.Errorf("resuming run routed with reason %q, want %q", second.RelayReason, planner.ReasonBootstrapResumeMarker)
	}
	if second.BatchCount != 0 {
		t.Errorf("resuming run pushed %d checkpoint pack(s), want 0: the marker already held the tip, "+
			"so only the branch create was outstanding", second.BatchCount)
	}
	if secondBytesIn := targetServer.BytesIn(serviceReceivePack, metricPack); secondBytesIn*20 >= firstBytesIn {
		t.Errorf("resuming run sent the target %d bytes against the first run's %d — the import was re-done, not resumed",
			secondBytesIn, firstBytesIn)
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
	// assertHeadsMatch compares hashes only, so the objects behind the branch
	// are checked separately: a target short one batch would still match.
	assertCommitHistoryPresent(t, targetRepo, sourceRepo, branchRef)
	if _, err := targetRepo.Reference(tempRef, true); err == nil {
		t.Errorf("resume marker %s outlived the branch it was scaffolding for", tempRef)
	}
}

func TestRun_IntegrationBatchedCutoverSettlesMarkerAgainstUnreportingTarget(t *testing.T) {
	// A target that does not advertise report-status tells the client nothing
	// about any command it sent: the pusher decodes no report, so every ref
	// looks unrejected whether it landed or not. The cutover must not read
	// that silence as confirmation — but it must not strand the marker either,
	// because the bootstrap route forbids --prune and nothing else would ever
	// reap it. It asks the target which refs it has instead.
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 80, 5_000)
	branchRef := plumbing.NewBranchReferenceName(testBranch)
	tempRef := planner.BootstrapTempRef(branchRef)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackNoReportStatus = true
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		Mode:               modeReplicate,
		AllRefs:            true,
		IncludeTags:        true,
		Prune:              true,
		BestEffort:         true,
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 350_000,
	})
	if err != nil {
		t.Fatalf("batched bootstrap against a target without report-status: %v", err)
	}
	if result.BatchCount < 2 {
		t.Fatalf("test setup: expected a batched bootstrap, got batch_count=%d", result.BatchCount)
	}
	if _, err := targetRepo.Reference(branchRef, true); err != nil {
		t.Fatalf("branch %s missing after a run the target accepted: %v", branchRef, err)
	}
	assertCommitHistoryPresent(t, targetRepo, sourceRepo, branchRef)
	// The create did land; the target simply could not say so. Having asked,
	// the run knows the scaffolding is stale.
	if _, err := targetRepo.Reference(tempRef, true); err == nil {
		t.Errorf("resume marker %s left behind on a route that cannot prune it", tempRef)
	}
}

func TestRun_IntegrationBatchedCutoverSanitizesRejectionInNotice(t *testing.T) {
	// The ng reason is free-form text the target wrote, and the marker-kept
	// notice prints it. An escape sequence in it could clear the line the
	// warning was drawn on and redraw it as a success — the attack
	// internal/sanitize exists for — so the reason must be filtered on the way
	// to the terminal, not just on the way into a plan's Reason.
	const hostile = "denied\x1b[1A\x1b[2Kbranch created ok"
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 80, 5_000)
	branchRef := plumbing.NewBranchReferenceName(testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	denier := &refCreateDenier{repo: targetRepo, ref: branchRef, reason: hostile}
	targetServer.receivePackHook = denier.hook
	targetServer.receivePackUnpackForHook = true
	defer sourceServer.Close()
	defer targetServer.Close()

	var progressBuf bytes.Buffer
	if _, err := Run(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		Mode:               modeReplicate,
		AllRefs:            true,
		IncludeTags:        true,
		Prune:              true,
		BestEffort:         true,
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 350_000,
		Progress:           true,
		progressOut:        &progressBuf,
	}); err != nil {
		t.Fatalf("best-effort run: %v", err)
	}

	printed := progressBuf.String()
	if !strings.Contains(printed, "keeping") {
		t.Fatalf("expected the marker-kept notice in the progress output, got %q", printed)
	}
	// The words survive; the cursor movement does not.
	if !strings.Contains(printed, "branch created ok") {
		t.Errorf("sanitizing must keep the text, only drop control characters: %q", printed)
	}
	if strings.Contains(printed, "\x1b[1A") || strings.Contains(printed, "\x1b[2K") {
		t.Errorf("server-authored escape sequence reached the terminal: %q", printed)
	}
}

// assertHistoryCompleteFrom walks every commit reachable from tip in repo,
// failing if any commit, tree, or blob is missing, and returns the commit
// count. A ref can point at a hash the target never received, and a pack can
// deliver commits and trees whose blobs never resolved, so hash equality on
// the tip establishes neither.
func assertHistoryCompleteFrom(t *testing.T, repo *git.Repository, tip plumbing.Hash) int {
	t.Helper()
	seen := make(map[plumbing.Hash]bool)
	queue := []plumbing.Hash{tip}
	commits := 0
	for len(queue) > 0 {
		hash := queue[0]
		queue = queue[1:]
		if seen[hash] {
			continue
		}
		seen[hash] = true
		commit, err := repo.CommitObject(hash)
		if err != nil {
			t.Fatalf("commit %s missing (%d reachable commits checked): %v",
				planner.ShortHash(hash), commits, err)
		}
		commits++
		assertTreeComplete(t, repo, commit.TreeHash, hash)
		queue = append(queue, commit.ParentHashes...)
	}
	if commits == 0 {
		t.Fatalf("no commits reachable from %s", planner.ShortHash(tip))
	}
	return commits
}

// commitCount counts the commits reachable from ref in repo.
func commitCount(t *testing.T, repo *git.Repository, ref plumbing.ReferenceName) int {
	t.Helper()
	tip, err := repo.Reference(ref, true)
	if err != nil {
		t.Fatalf("resolve %s: %v", ref, err)
	}
	iter, err := repo.Log(&git.LogOptions{From: tip.Hash()})
	if err != nil {
		t.Fatalf("walk history from %s: %v", ref, err)
	}
	count := 0
	if err := iter.ForEach(func(*object.Commit) error { count++; return nil }); err != nil {
		t.Fatalf("count commits from %s: %v", ref, err)
	}
	return count
}

// assertCommitHistoryPresent asserts the target holds ref, and every commit,
// tree and blob reachable from it, in the same quantity the source has.
func assertCommitHistoryPresent(t *testing.T, target, source *git.Repository, ref plumbing.ReferenceName) {
	t.Helper()
	tipRef, err := target.Reference(ref, true)
	if err != nil {
		t.Fatalf("target is missing %s: %v", ref, err)
	}
	if got, want := assertHistoryCompleteFrom(t, target, tipRef.Hash()), commitCount(t, source, ref); got != want {
		t.Errorf("target holds %d commits reachable from %s, source has %d", got, ref, want)
	}
}

// assertTreeComplete resolves a tree and everything it names, recursively.
func assertTreeComplete(t *testing.T, repo *git.Repository, treeHash, commitHash plumbing.Hash) {
	t.Helper()
	tree, err := repo.TreeObject(treeHash)
	if err != nil {
		t.Fatalf("tree %s of commit %s missing from target: %v",
			planner.ShortHash(treeHash), planner.ShortHash(commitHash), err)
	}
	for _, entry := range tree.Entries {
		if entry.Mode.IsFile() {
			if _, err := repo.BlobObject(entry.Hash); err != nil {
				t.Fatalf("blob %s (%s) of commit %s missing from target: %v",
					planner.ShortHash(entry.Hash), entry.Name, planner.ShortHash(commitHash), err)
			}
			continue
		}
		assertTreeComplete(t, repo, entry.Hash, commitHash)
	}
}

func TestRun_IntegrationReplicateBootstrapsEmptyTarget(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
		Mode:   modeReplicate,
	})
	if err != nil {
		t.Fatalf("replicate against empty target failed: %v", err)
	}
	if result.OperationMode != modeReplicate {
		t.Fatalf("expected operation_mode=replicate carried through bootstrap, got %q", result.OperationMode)
	}
	if !result.Relay {
		t.Fatalf("expected bootstrap relay to run, got %+v", result)
	}
	if result.RelayReason != reasonEmptyTargetManagedRefs {
		t.Fatalf("expected empty-target bootstrap reason, got %+v", result)
	}
	if result.Pushed != 1 {
		t.Fatalf("expected one pushed ref, got %+v", result)
	}

	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

func TestRun_IntegrationReplicateResumesInterruptedBatchedBootstrap(t *testing.T) {
	// ENT-2054: an interrupted batched bootstrap leaves its resume marker
	// (refs/gitsync/bootstrap/heads/<branch>) on the target. Under the
	// mirror-worker's replicate --all-refs --prune shape, that marker used to
	// disqualify the bootstrap route on every subsequent run — the artifact
	// of the interrupted bootstrap locked out the only strategy able to
	// resume it, and the repo re-synced as one unbatched pack forever. The
	// marker must instead route the run back to bootstrap, which resumes from
	// the exact checkpoint it records.
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 80, 5_000)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	cfg := Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		Mode:               modeReplicate,
		AllRefs:            true,
		IncludeTags:        true,
		Prune:              true,
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 350_000,
	}

	targetRef := plumbing.NewBranchReferenceName(testBranch)
	tempRef := planner.BootstrapTempRef(targetRef)
	failedAfterProgress := false
	targetServer.receivePackHook = func(req *packp.UpdateRequests, hasPack bool) *packp.ReportStatus {
		if !hasPack || len(req.Commands) == 0 || req.Commands[0].Name != tempRef {
			return nil
		}
		if failedAfterProgress {
			return nil
		}
		if _, err := targetRepo.Reference(tempRef, true); err != nil {
			return nil
		}
		if _, err := targetRepo.Reference(targetRef, true); err == nil {
			return nil
		}
		failedAfterProgress = true
		report := &packp.ReportStatus{}
		report.UnpackStatus = "ok"
		for _, cmd := range req.Commands {
			report.CommandStatuses = append(report.CommandStatuses, &packp.CommandStatus{
				ReferenceName: cmd.Name,
				Status:        "simulated checkpoint pack failure",
			})
		}
		return report
	}

	if _, err := Run(context.Background(), cfg); err == nil {
		t.Fatal("expected first replicate attempt to fail mid-bootstrap")
	}
	marker, err := targetRepo.Reference(tempRef, true)
	if err != nil {
		t.Fatalf("resolve resume marker after interrupted bootstrap: %v", err)
	}
	if marker.Hash().IsZero() {
		t.Fatal("expected non-zero resume marker after interrupted bootstrap")
	}
	if _, err := targetRepo.Reference(targetRef, true); err == nil {
		t.Fatalf("expected target ref %s to remain absent after interrupted bootstrap", targetRef)
	}

	// A dry-run against the interrupted state must report the marker routing —
	// this is the one-shot confirmation a stranded repo is on the resume path.
	dryCfg := cfg
	dryCfg.DryRun = true
	dryResult, err := Run(context.Background(), dryCfg)
	if err != nil {
		t.Fatalf("dry-run against interrupted bootstrap failed: %v", err)
	}
	if !dryResult.BootstrapSuggested || dryResult.RelayReason != reasonBootstrapResumeMarker {
		t.Fatalf("expected dry-run to suggest bootstrap with reason %q, got %+v", reasonBootstrapResumeMarker, dryResult)
	}

	// Capture the first pack-carrying temp-ref command of the retry: a resume
	// continues from the marker (Old == marker hash) instead of restarting
	// from scratch (Old == zero).
	var resumedFrom plumbing.Hash
	captured := false
	targetServer.receivePackHook = func(req *packp.UpdateRequests, hasPack bool) *packp.ReportStatus {
		if !hasPack || captured {
			return nil
		}
		for _, cmd := range req.Commands {
			if cmd.Name == tempRef {
				resumedFrom = cmd.Old
				captured = true
				break
			}
		}
		return nil
	}

	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("replicate retry after interrupted bootstrap failed: %v", err)
	}
	if !result.Relay || result.RelayMode != relayModeBootstrapBatch {
		t.Fatalf("expected batched bootstrap relay on retry, got %+v", result)
	}
	if result.RelayReason != reasonBootstrapResumeMarker {
		t.Fatalf("expected relay reason %q, got %+v", reasonBootstrapResumeMarker, result)
	}
	if !captured || resumedFrom != marker.Hash() {
		t.Fatalf("expected retry to resume from marker %s, got captured=%t hash=%s", marker.Hash(), captured, resumedFrom)
	}
	if _, err := targetRepo.Reference(tempRef, true); err == nil {
		t.Fatalf("expected resume marker %s to be deleted after completed bootstrap", tempRef)
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

// interruptedBootstrapTarget builds a target repo shaped like an interrupted
// batched bootstrap: it holds the source's objects and a resume marker at
// markerHash, but not the branch itself.
func interruptedBootstrapTarget(t *testing.T, sourceRepo *git.Repository, markerHash plumbing.Hash) *git.Repository {
	t.Helper()
	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, nil); err != nil {
		t.Fatalf("copy source objects: %v", err)
	}
	tempRef := planner.BootstrapTempRef(plumbing.NewBranchReferenceName(testBranch))
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(tempRef, markerHash)); err != nil {
		t.Fatalf("set resume marker: %v", err)
	}
	return targetRepo
}

func TestRun_IntegrationReplicateNonBatchableSourceKeepsMarkerAsHave(t *testing.T) {
	// A v1 source cannot batch a bootstrap, so the resume-marker route stands
	// down rather than trade replicate's marker-anchored delta pack for a
	// one-shot full pack. Replicate handles the repo with the live marker
	// preserved (prune must not destroy the resume position); once the branch
	// lands, the marker is stale and the next run prunes it.
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 4)
	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}
	headCommit, err := sourceRepo.CommitObject(sourceHead.Hash())
	if err != nil {
		t.Fatalf("load head commit: %v", err)
	}
	targetRepo := interruptedBootstrapTarget(t, sourceRepo, headCommit.ParentHashes[0])

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo) // v1: no bootstrap batching
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	cfg := Config{
		Source:      Endpoint{URL: sourceServer.RepoURL()},
		Target:      Endpoint{URL: targetServer.RepoURL()},
		Mode:        modeReplicate,
		AllRefs:     true,
		IncludeTags: true,
		Prune:       true,
	}

	tempRef := planner.BootstrapTempRef(plumbing.NewBranchReferenceName(testBranch))
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("replicate with non-batchable source failed: %v", err)
	}
	if result.RelayMode != modeReplicate {
		t.Fatalf("expected replicate relay for non-batchable source, got %+v", result)
	}
	if result.Deleted != 0 {
		t.Fatalf("expected live marker to survive prune, got %+v", result)
	}
	if _, err := targetRepo.Reference(tempRef, true); err != nil {
		t.Fatalf("expected live marker %s to survive the replicate run: %v", tempRef, err)
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)

	// With the branch landed the marker is stale scaffolding; the next prune
	// run is its designated cleaner.
	second, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("second replicate run failed: %v", err)
	}
	if second.Deleted != 1 {
		t.Fatalf("expected exactly the stale marker pruned on the second run, got %+v", second)
	}
	if _, err := targetRepo.Reference(tempRef, true); err == nil {
		t.Fatalf("expected stale marker %s pruned on the second run", tempRef)
	}
}

func TestRun_IntegrationResumeMarkerSurvivesBestEffortRejectedCreate(t *testing.T) {
	// The resume marker must outlive a run that reports success without
	// creating the branch. Under BestEffort the pusher swallows a per-ref "ng"
	// and returns nil, so a completed one-shot bootstrap can leave the branch
	// absent — and anything that treated a nil push error as proof of the
	// create would delete the only record of how far the bootstrap got.
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 4)
	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}
	headCommit, err := sourceRepo.CommitObject(sourceHead.Hash())
	if err != nil {
		t.Fatalf("load head commit: %v", err)
	}
	markerHash := headCommit.ParentHashes[0]
	targetRepo := interruptedBootstrapTarget(t, sourceRepo, markerHash)

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	// Only the branch create is refused. Ref-only pushes fall through to real
	// application (a non-nil report short-circuits the test server), so any
	// marker delete this run attempts actually lands — which is what makes the
	// assertion below meaningful rather than vacuous.
	branchRef := plumbing.NewBranchReferenceName(testBranch)
	targetServer.receivePackHook = func(req *packp.UpdateRequests, hasPack bool) *packp.ReportStatus {
		if !hasPack {
			return nil
		}
		return syncertest.DenyRefsReport(req, "deny creating a protected branch", branchRef)
	}

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		Mode:         modeReplicate,
		AllRefs:      true,
		IncludeTags:  true,
		Prune:        true,
		BestEffort:   true,
		ProtocolMode: protocolModeAuto,
	})
	if err != nil {
		t.Fatalf("expected best-effort run to succeed despite rejected create: %v", err)
	}
	if result.RelayReason != reasonBootstrapResumeMarker {
		t.Fatalf("expected the marker route, got %+v", result)
	}
	if _, err := targetRepo.Reference(branchRef, true); err == nil {
		t.Fatalf("test setup: expected %s to stay absent after the rejected create", branchRef)
	}
	tempRef := planner.BootstrapTempRef(branchRef)
	marker, err := targetRepo.Reference(tempRef, true)
	if err != nil {
		t.Fatalf("expected resume marker %s to survive a rejected create: %v", tempRef, err)
	}
	if marker.Hash() != markerHash {
		t.Fatalf("expected marker to stay at %s, got %s", markerHash, marker.Hash())
	}
}

func TestRun_IntegrationReplicateOrphanMarkerPrunedInOneRun(t *testing.T) {
	// A marker whose branch was deleted upstream mid-bootstrap is stale, not
	// resume state. It must not trigger the resume route: replicate creates
	// the desired branches and prunes the orphan in the SAME run, exactly as
	// it did before the resume route existed.
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)
	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, nil); err != nil {
		t.Fatalf("copy source objects: %v", err)
	}
	orphanMarker := planner.BootstrapTempRef(plumbing.NewBranchReferenceName("gone"))
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(orphanMarker, sourceHead.Hash())); err != nil {
		t.Fatalf("set orphan marker: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		Mode:         modeReplicate,
		AllRefs:      true,
		IncludeTags:  true,
		Prune:        true,
		ProtocolMode: protocolModeAuto,
	})
	if err != nil {
		t.Fatalf("replicate with orphan marker failed: %v", err)
	}
	if result.RelayMode != modeReplicate {
		t.Fatalf("expected replicate relay for orphan marker, got %+v", result)
	}
	if result.Deleted != 1 {
		t.Fatalf("expected orphan marker pruned in the same run, got %+v", result)
	}
	if _, err := targetRepo.Reference(orphanMarker, true); err == nil {
		t.Fatalf("expected orphan marker %s pruned", orphanMarker)
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

func TestRun_IntegrationReplicateResumeMarkerOneShotPrunesMarkerNextRun(t *testing.T) {
	// Small-repo resume: the source is batchable (v2) but no batch limit
	// engages, so the marker route lands on the one-shot bootstrap. The
	// target's refs ride as fetch haves, and the marker survives the run that
	// consumes it — a nil push error does not prove the branch create landed
	// (BestEffort swallows a per-ref ng), so prune is the cleaner. The run
	// after the branch exists reaps it.
	for _, tc := range []struct {
		name         string
		markerAtHead bool
	}{
		{name: "marker mid-chain"},
		// Interrupted between the final pack and the cutover: the source has
		// nothing left to send, and the ref create must land anyway.
		{name: "marker at tip", markerAtHead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sourceRepo, sourceFS := newSourceRepo(t)
			makeCommits(t, sourceRepo, sourceFS, 4)
			sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
			if err != nil {
				t.Fatalf("resolve source head: %v", err)
			}
			markerHash := sourceHead.Hash()
			if !tc.markerAtHead {
				headCommit, err := sourceRepo.CommitObject(sourceHead.Hash())
				if err != nil {
					t.Fatalf("load head commit: %v", err)
				}
				markerHash = headCommit.ParentHashes[0]
			}
			targetRepo := interruptedBootstrapTarget(t, sourceRepo, markerHash)

			sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
			targetServer := newSmartHTTPRepoServer(t, targetRepo)
			targetServer.receivePackThinCap = true
			defer sourceServer.Close()
			defer targetServer.Close()

			cfg := Config{
				Source:       Endpoint{URL: sourceServer.RepoURL()},
				Target:       Endpoint{URL: targetServer.RepoURL()},
				Mode:         modeReplicate,
				AllRefs:      true,
				IncludeTags:  true,
				Prune:        true,
				ProtocolMode: protocolModeAuto,
			}
			result, err := Run(context.Background(), cfg)
			if err != nil {
				t.Fatalf("replicate resume via one-shot bootstrap failed: %v", err)
			}
			if result.RelayReason != reasonBootstrapResumeMarker {
				t.Fatalf("expected relay reason %q, got %+v", reasonBootstrapResumeMarker, result)
			}
			if result.RelayMode != relayModeBootstrap {
				t.Fatalf("expected one-shot bootstrap relay, got %+v", result)
			}
			tempRef := planner.BootstrapTempRef(plumbing.NewBranchReferenceName(testBranch))
			if _, err := targetRepo.Reference(tempRef, true); err != nil {
				t.Fatalf("expected marker %s to survive the resuming run: %v", tempRef, err)
			}
			assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)

			// Branch landed, so the marker is stale from here on: the next
			// prune reaps it without any strategy-side cleanup.
			second, err := Run(context.Background(), cfg)
			if err != nil {
				t.Fatalf("second replicate run failed: %v", err)
			}
			if second.Deleted != 1 {
				t.Fatalf("expected stale marker pruned on the second run, got %+v", second)
			}
			if _, err := targetRepo.Reference(tempRef, true); err == nil {
				t.Fatalf("expected stale marker %s pruned on the second run", tempRef)
			}
		})
	}
}

func TestRun_IntegrationReplicateOverwritesDivergentTag(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	targetRepo, _ := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	if _, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}); err != nil {
		t.Fatalf("seed sync failed: %v", err)
	}

	sourceHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("source head: %v", err)
	}
	targetHead, err := targetRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("target head: %v", err)
	}
	// Parent of source head — exists on both sides after the seed sync.
	sourceCommit, err := sourceRepo.CommitObject(sourceHead.Hash())
	if err != nil {
		t.Fatalf("load source head commit: %v", err)
	}
	if len(sourceCommit.ParentHashes) == 0 {
		t.Fatalf("expected source head to have a parent")
	}
	olderHash := sourceCommit.ParentHashes[0]

	tagRef := plumbing.NewTagReferenceName("v1")
	// Source tag points to HEAD, target tag points to HEAD's parent: divergent.
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(tagRef, sourceHead.Hash())); err != nil {
		t.Fatalf("set source tag: %v", err)
	}
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(tagRef, olderHash)); err != nil {
		t.Fatalf("set target tag: %v", err)
	}
	if targetHead.Hash() != sourceHead.Hash() {
		t.Fatalf("expected seed sync to equalize branch heads")
	}

	result, err := Run(context.Background(), Config{
		Source:      Endpoint{URL: sourceServer.RepoURL()},
		Target:      Endpoint{URL: targetServer.RepoURL()},
		Mode:        modeReplicate,
		IncludeTags: true,
	})
	if err != nil {
		t.Fatalf("replicate tag overwrite failed: %v", err)
	}
	if result.OperationMode != modeReplicate {
		t.Fatalf("expected operation_mode=replicate, got %q", result.OperationMode)
	}
	if result.Pushed != 1 {
		t.Fatalf("expected exactly one tag overwrite push, got %+v", result)
	}
	if !result.Relay || result.RelayMode != "replicate" {
		t.Fatalf("expected replicate relay execution, got %+v", result)
	}

	got, err := targetRepo.Reference(tagRef, true)
	if err != nil {
		t.Fatalf("read target tag: %v", err)
	}
	if got.Hash() != sourceHead.Hash() {
		t.Fatalf("expected target tag to be retargeted to %s, got %s", sourceHead.Hash(), got.Hash())
	}
}

func TestRun_IntegrationReplicatePruneDeletesOrphanedManagedRef(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	targetRepo, _ := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	sourceServer := newSmartHTTPRepoServer(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	if _, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}); err != nil {
		t.Fatalf("seed sync failed: %v", err)
	}

	targetHead, err := targetRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("target head: %v", err)
	}
	orphanRef := plumbing.NewBranchReferenceName("stale")
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(orphanRef, targetHead.Hash())); err != nil {
		t.Fatalf("set orphan branch: %v", err)
	}

	// Advance source so we have at least one real overwrite plan alongside the delete,
	// keeping the replicate path out of the empty-target bootstrap shortcut.
	makeCommits(t, sourceRepo, sourceFS, 1)

	result, err := Run(context.Background(), Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
		Mode:   modeReplicate,
		Prune:  true,
	})
	if err != nil {
		t.Fatalf("replicate --prune failed: %v", err)
	}
	if result.OperationMode != modeReplicate {
		t.Fatalf("expected operation_mode=replicate, got %q", result.OperationMode)
	}
	if result.Deleted != 1 {
		t.Fatalf("expected exactly one deleted ref, got %+v", result)
	}
	if result.Pushed != 1 {
		t.Fatalf("expected exactly one pushed ref alongside the delete, got %+v", result)
	}

	if _, err := targetRepo.Reference(orphanRef, true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("expected orphan branch to be pruned, got err=%v", err)
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

func TestRun_ReplicateRejectsForceAtSessionConstruction(t *testing.T) {
	// The Force-with-replicate check happens before any network I/O, so the URLs
	// never get dialed. Using obviously-invalid URLs also asserts that fact.
	_, err := Run(context.Background(), Config{
		Source:         Endpoint{URL: "http://127.0.0.1:1/source.git"},
		Target:         Endpoint{URL: "http://127.0.0.1:1/target.git"},
		Mode:           modeReplicate,
		ForceWithLease: true,
	})
	if err == nil {
		t.Fatal("expected replicate+force to be rejected")
	}
	if !strings.Contains(err.Error(), "replicate does not support force flags") ||
		!strings.Contains(err.Error(), "use sync instead") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRun_IntegrationAddAnnotatedTagAfterInitialBranchSync(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	if _, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeV2,
	}); err != nil {
		t.Fatalf("initial branch sync failed: %v", err)
	}

	head, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("source head: %v", err)
	}
	if _, err := sourceRepo.CreateTag("annotated-v1", head.Hash(), &git.CreateTagOptions{
		Tagger:  &objectSignature,
		Message: "annotated release",
	}); err != nil {
		t.Fatalf("create annotated tag: %v", err)
	}

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeV2,
		IncludeTags:  true,
	})
	if err != nil {
		t.Fatalf("annotated tag follow-up sync failed: %v", err)
	}
	if result.Pushed == 0 {
		t.Fatalf("expected follow-up sync to push annotated tag, got %+v", result)
	}
	if _, err := targetRepo.Reference(plumbing.NewTagReferenceName("annotated-v1"), true); err != nil {
		t.Fatalf("expected annotated tag on target: %v", err)
	}
}

func TestRun_IntegrationAddHistoricalAnnotatedTagAfterInitialBranchSync_NoThinTarget(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 4)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackNoThin = true
	defer sourceServer.Close()
	defer targetServer.Close()

	if _, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeV2,
	}); err != nil {
		t.Fatalf("initial branch sync failed: %v", err)
	}

	head, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("source head: %v", err)
	}
	chain, err := planner.FirstParentChain(sourceRepo.Storer, head.Hash())
	if err != nil {
		t.Fatalf("build commit chain: %v", err)
	}
	if len(chain) < 2 {
		t.Fatalf("expected historical commit chain, got %d", len(chain))
	}
	if _, err := sourceRepo.CreateTag("annotated-old", chain[1], &git.CreateTagOptions{
		Tagger:  &objectSignature,
		Message: "historical release",
	}); err != nil {
		t.Fatalf("create historical annotated tag: %v", err)
	}

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeV2,
		IncludeTags:  true,
	})
	if err != nil {
		t.Fatalf("historical annotated tag follow-up sync failed: %v", err)
	}
	if result.Pushed == 0 {
		t.Fatalf("expected follow-up sync to push historical annotated tag, got %+v", result)
	}
	if _, err := targetRepo.Reference(plumbing.NewTagReferenceName("annotated-old"), true); err != nil {
		t.Fatalf("expected historical annotated tag on target: %v", err)
	}
}

// Sync surfaces the source's symref HEAD target on Result, parsed from the
// upload-pack advertisement we already make. Used by callers to know the
// source's default branch without out-of-band metadata.
func TestRun_IntegrationSyncSurfacesSourceHEAD(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 1)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
	})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got, want := result.SourceHEAD, plumbing.NewBranchReferenceName(testBranch); got != want {
		t.Errorf("SourceHEAD = %q, want %q", got, want)
	}
}

// Regression: with --map remapping source HEAD's branch to a different
// target name, hoisting must match by source-side ref (where HEAD points)
// and rewrite the target name, so the target server still sees the right
// mapped ref pushed first. Without the SourceRef-based match the cmd's
// Name (TargetRef) never equals sourceHEAD and hoisting silently skips.
func TestRun_IntegrationBootstrapPushesSourceHeadBranchFirstUnderMapping(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 1)
	syncertest.SetRefAtBranch(t, sourceRepo, plumbing.NewBranchReferenceName("alpha"), testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	var firstCommandRef plumbing.ReferenceName
	targetServer.receivePackHook = func(req *packp.UpdateRequests, _ bool) *packp.ReportStatus {
		if firstCommandRef == "" && len(req.Commands) > 0 {
			firstCommandRef = req.Commands[0].Name
		}
		return nil
	}

	if _, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		// Map source's HEAD branch (master) to a different target name.
		// Plus alpha mapped 1:1 to ensure the hoist isn't trivially first.
		Mappings: []RefMapping{
			{Source: "alpha", Target: "alpha"},
			{Source: testBranch, Target: "stable"},
		},
	}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	want := plumbing.NewBranchReferenceName("stable")
	if firstCommandRef != want {
		t.Errorf("first receive-pack command = %q, want %q (mapped target of source HEAD's branch should be pushed first)", firstCommandRef, want)
	}
}

// Bootstrap pushes the source HEAD's branch as the first ref command, so
// hosts that pick the default branch from the first push on a fresh repo
// (GitHub, GitLab) end up with the right default. Source has an alpha
// branch that sorts before master alphabetically; without the ordering
// fix the bootstrap pushes alpha first and master second.
func TestRun_IntegrationBootstrapPushesSourceHeadBranchFirst(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 1)
	syncertest.SetRefAtBranch(t, sourceRepo, plumbing.NewBranchReferenceName("alpha"), testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	var firstCommandRef plumbing.ReferenceName
	targetServer.receivePackHook = func(req *packp.UpdateRequests, _ bool) *packp.ReportStatus {
		if firstCommandRef == "" && len(req.Commands) > 0 {
			firstCommandRef = req.Commands[0].Name
		}
		return nil // delegate to default handler
	}

	if _, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
	}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	want := plumbing.NewBranchReferenceName(testBranch)
	if firstCommandRef != want {
		t.Errorf("first receive-pack command = %q, want %q (source HEAD's branch should be pushed first)", firstCommandRef, want)
	}
}

// Probe surfaces the source's symref HEAD target without performing a sync.
func TestProbe_IntegrationSurfacesSourceHEAD(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 1)

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	defer sourceServer.Close()

	result, err := Probe(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
	})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if got, want := result.SourceHEAD, plumbing.NewBranchReferenceName(testBranch); got != want {
		t.Errorf("SourceHEAD = %q, want %q", got, want)
	}
}

func TestRun_IntegrationAllRefsBootstrapsCustomNamespace(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	notesRef := plumbing.ReferenceName("refs/notes/commits")
	head := syncertest.SetRefAtBranch(t, sourceRepo, notesRef, testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeV2,
		AllRefs:      true,
	})
	if err != nil {
		t.Fatalf("all-refs sync failed: %v", err)
	}
	if result.Pushed == 0 {
		t.Fatalf("expected at least one ref pushed, got %+v", result)
	}

	gotNotes, err := targetRepo.Reference(notesRef, true)
	if err != nil {
		t.Fatalf("expected refs/notes/commits on target: %v", err)
	}
	if gotNotes.Hash() != head {
		t.Fatalf("target notes hash = %s, want %s", gotNotes.Hash(), head)
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

// --exclude-ref-prefix trims namespaces from --all-refs auto-discovery. The
// GitHub use case is `--all-refs --exclude-ref-prefix refs/pull/`: mirror
// branches/tags/notes but skip the fork-commit blowup from PR refs.
func TestRun_IntegrationAllRefsExcludesRefPrefix(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	notesRef := plumbing.ReferenceName("refs/notes/commits")
	syncertest.SetRefAtBranch(t, sourceRepo, notesRef, testBranch)
	pullRef := plumbing.ReferenceName("refs/pull/1/head")
	syncertest.SetRefAtBranch(t, sourceRepo, pullRef, testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode:       protocolModeAuto,
		AllRefs:            true,
		ExcludeRefPrefixes: []string{"refs/pull/"},
	})
	if err != nil {
		t.Fatalf("sync --all-refs --exclude-ref-prefix failed: %v", err)
	}
	if result.Pushed == 0 {
		t.Fatalf("expected at least one ref pushed (branch + notes), got %+v", result)
	}
	if _, err := targetRepo.Reference(notesRef, true); err != nil {
		t.Errorf("expected refs/notes/commits on target, got err=%v", err)
	}
	if _, err := targetRepo.Reference(pullRef, true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Errorf("expected refs/pull/1/head NOT on target, got err=%v", err)
	}
}

// AllRefs other-kind plans fail CanIncrementalRelay and fall through to the
// materialized executor; this exercises that path end-to-end.
func TestRun_IntegrationAllRefsMaterializedPathIntoExistingTarget(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 3)

	notesRef := plumbing.ReferenceName("refs/notes/commits")
	head := syncertest.SetRefAtBranch(t, sourceRepo, notesRef, testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	// Pre-populate target with the branch so this is a non-bootstrap path.
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeV2,
		AllRefs:      true,
	})
	if err != nil {
		t.Fatalf("all-refs sync into existing target failed: %v", err)
	}

	// Branch is a skip (target already current); only the notes ref pushes.
	if result.Pushed != 1 {
		t.Fatalf("expected Pushed=1 (notes ref create), got %d (result: %+v)", result.Pushed, result)
	}
	if result.Relay {
		t.Errorf("expected materialized path (Relay=false) for other-kind ref, got Relay=true mode=%q", result.RelayMode)
	}
	gotNotes, err := targetRepo.Reference(notesRef, true)
	if err != nil {
		t.Fatalf("expected refs/notes/commits on target: %v", err)
	}
	if gotNotes.Hash() != head {
		t.Fatalf("target notes hash = %s, want %s", gotNotes.Hash(), head)
	}
}

func TestRun_IntegrationAllRefsBestEffortDowngradesNgToWarn(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	notesRef := plumbing.ReferenceName("refs/notes/commits")
	syncertest.SetRefAtBranch(t, sourceRepo, notesRef, testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	targetServer.receivePackHook = func(req *packp.UpdateRequests, _ bool) *packp.ReportStatus {
		return syncertest.DenyRefsReport(req, "deny updating a hidden ref", notesRef)
	}

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeV2,
		AllRefs:      true,
		BestEffort:   true,
	})
	if err != nil {
		t.Fatalf("expected best-effort sync to succeed despite ng: %v", err)
	}
	if result.Warned != 1 {
		t.Fatalf("expected Warned=1, got %d (result: %+v)", result.Warned, result)
	}
	var foundWarn bool
	for _, plan := range result.Plans {
		if plan.TargetRef == notesRef {
			if plan.Action != ActionWarn {
				t.Errorf("expected notes ref Action=warn, got %s", plan.Action)
			}
			if !strings.Contains(plan.Reason, "deny updating a hidden ref") {
				t.Errorf("expected rejection reason in plan.Reason, got %q", plan.Reason)
			}
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatal("expected to find the notes ref in result.Plans")
	}
}

// AllRefs scope must not disable relay when the resulting push plan is
// branch-only (source notes ref already current on target).
func TestRun_IntegrationAllRefsIncrementalRelayWithBranchOnlyPush(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	notesRef := plumbing.ReferenceName("refs/notes/commits")
	preNotesHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve pre-update head: %v", err)
	}
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(notesRef, preNotesHead.Hash())); err != nil {
		t.Fatalf("set source notes ref: %v", err)
	}

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	// Pre-populate target with both the branch and the notes ref so they
	// match source. The incoming sync only needs to push branch updates.
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch), notesRef}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}
	makeCommits(t, sourceRepo, sourceFS, 1)

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	targetServer.receivePackThinCap = true
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		AllRefs:      true,
	})
	if err != nil {
		t.Fatalf("all-refs branch-only sync failed: %v", err)
	}
	if !result.Relay || result.RelayMode != relayModeIncremental {
		t.Fatalf("expected incremental relay despite AllRefs scope, got mode=%q reason=%q relay=%v", result.RelayMode, result.RelayReason, result.Relay)
	}
	if result.Pushed != 1 {
		t.Fatalf("expected Pushed=1 (branch update), got %d (result: %+v)", result.Pushed, result)
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

// Batched bootstrap routes other-kind refs through the same tail phase
// that handles tags, after the checkpointed branch batches finish.
func TestBootstrap_IntegrationAllRefsBatchedTailPhase(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 5, 200_000)

	notesRef := plumbing.ReferenceName("refs/notes/commits")
	head := syncertest.SetRefAtBranch(t, sourceRepo, notesRef, testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Bootstrap(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode:       protocolModeAuto,
		AllRefs:            true,
		TargetMaxPackBytes: 350_000,
	})
	if err != nil {
		t.Fatalf("batched all-refs bootstrap failed: %v", err)
	}
	if !result.Batching {
		t.Fatalf("expected batched bootstrap, got %+v", result)
	}
	gotNotes, err := targetRepo.Reference(notesRef, true)
	if err != nil {
		t.Fatalf("expected refs/notes/commits on target after batched bootstrap: %v", err)
	}
	if gotNotes.Hash() != head {
		t.Fatalf("target notes hash = %s, want %s", gotNotes.Hash(), head)
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

// Batched bootstrap + AllRefs + BestEffort is the most complex
// --all-refs path: large source pack forces TargetMaxPackBytes batching,
// the tail phase pushes other-kind refs after checkpointed branch
// batches, and the target ng's the notes ref. The OnRejection callback
// must flow through *Pusher into bootstrap.Params.TargetPusher's
// interface boundary and downgrade the rejected ref to a warning.
func TestBootstrap_IntegrationAllRefsBatchedBestEffortDowngradesNg(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 5, 200_000)

	notesRef := plumbing.ReferenceName("refs/notes/commits")
	syncertest.SetRefAtBranch(t, sourceRepo, notesRef, testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	// Hook only fires on the tail-phase push (the request that contains
	// the notes ref); branch-batch pushes pass through the real
	// receive-pack handler so the target actually receives them.
	targetServer.receivePackHook = func(req *packp.UpdateRequests, _ bool) *packp.ReportStatus {
		hasNotes := false
		for _, cmd := range req.Commands {
			if cmd.Name == notesRef {
				hasNotes = true
				break
			}
		}
		if !hasNotes {
			return nil
		}
		return syncertest.DenyRefsReport(req, "deny updating a hidden ref", notesRef)
	}

	result, err := Run(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode:       protocolModeAuto,
		AllRefs:            true,
		BestEffort:         true,
		TargetMaxPackBytes: 350_000,
	})
	if err != nil {
		t.Fatalf("batched all-refs best-effort sync failed: %v", err)
	}
	if !result.Batching {
		t.Errorf("expected batched mode, got %+v", result)
	}
	if result.Warned != 1 {
		t.Fatalf("expected Warned=1 (notes rejected), got %+v", result)
	}
	var foundWarn bool
	for _, plan := range result.Plans {
		if plan.TargetRef == notesRef {
			if plan.Action != ActionWarn {
				t.Errorf("expected notes Action=warn, got %s", plan.Action)
			}
			if !strings.Contains(plan.Reason, "deny updating a hidden ref") {
				t.Errorf("expected ng reason in plan.Reason, got %q", plan.Reason)
			}
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatal("notes ref missing from result.Plans")
	}
	assertHeadsMatch(t, sourceRepo, targetRepo, testBranch)
}

// Other-kind refs don't have FF semantics (a notes append is rarely an
// ancestor of the previous notes tip), so PlanRef requires --force to
// retarget them — same as tags. This pins the block reason and the
// successful update under --force.
func TestRun_IntegrationAllRefsSyncOtherKindUpdateRequiresForce(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 1)
	notesRef := plumbing.ReferenceName("refs/notes/commits")
	syncertest.SetRefAtBranch(t, sourceRepo, notesRef, testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	cfg := Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		AllRefs:      true,
	}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("initial all-refs sync failed: %v", err)
	}

	// Move the notes ref to a new, non-ancestor commit and try a plain sync.
	makeCommits(t, sourceRepo, sourceFS, 1)
	newHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve new head: %v", err)
	}
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(notesRef, newHead.Hash())); err != nil {
		t.Fatalf("update source notes ref: %v", err)
	}

	result, err := Run(context.Background(), cfg)
	if err == nil {
		t.Fatal("expected sync to block on non-ancestor other-kind update")
	}
	var notesPlan *BranchPlan
	for i := range result.Plans {
		if result.Plans[i].TargetRef == notesRef {
			notesPlan = &result.Plans[i]
		}
	}
	if notesPlan == nil {
		t.Fatalf("expected notes ref plan in result, got %+v", result.Plans)
	}
	if notesPlan.Action != ActionBlock {
		t.Errorf("expected notes ref Action=%s, got %s", ActionBlock, notesPlan.Action)
	}
	if !strings.Contains(notesPlan.Reason, "use --force-with-lease to update other ref") {
		t.Errorf("expected clear --force-required reason for other-kind ref, got %q", notesPlan.Reason)
	}

	// Same scenario with --force-with-lease succeeds.
	cfg.ForceWithLease = true
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("force-update of other-kind ref failed: %v", err)
	}
	gotNotes, err := targetRepo.Reference(notesRef, true)
	if err != nil {
		t.Fatalf("expected refs/notes/commits on target: %v", err)
	}
	if gotNotes.Hash() != newHead.Hash() {
		t.Fatalf("target notes hash = %s, want %s", gotNotes.Hash(), newHead.Hash())
	}
}

// Sync's prune logic must extend to other-kind refs under AllRefs the same
// way replicate's does (covered in TestRun_IntegrationReplicateAllRefsPrune-
// SkipsBootstrapForStaleOtherRef). This pins the sync side: a stale notes
// ref on target with no source counterpart gets deleted under
// sync --all-refs --prune.
func TestRun_IntegrationAllRefsSyncPruneDeletesStaleOtherRef(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}
	staleHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}
	staleNotes := plumbing.ReferenceName("refs/notes/stale")
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(staleNotes, staleHead.Hash())); err != nil {
		t.Fatalf("set stale notes ref on target: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		AllRefs:      true,
		Prune:        true,
	})
	if err != nil {
		t.Fatalf("sync --all-refs --prune failed: %v", err)
	}
	if result.Deleted != 1 {
		t.Fatalf("expected Deleted=1 (stale notes), got %+v", result)
	}
	if _, err := targetRepo.Reference(staleNotes, true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("expected %s pruned from target, got err=%v", staleNotes, err)
	}
}

// Pure-prune replicate runs (no source-side updates) must actually delete
// the orphaned ref. The runReplicate gate previously required at least one
// relay plan, so delete-only scenarios silently no-op'd; this pins the
// broader gate (any push plan triggers executeReplicate) for the non-
// AllRefs branch case too.
func TestRun_IntegrationReplicatePruneDeleteOnlyRunsExecutor(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 1)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}
	staleHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}
	orphanRef := plumbing.NewBranchReferenceName("stale-branch")
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(orphanRef, staleHead.Hash())); err != nil {
		t.Fatalf("set orphan branch: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		Mode:         modeReplicate,
		Prune:        true,
	})
	if err != nil {
		t.Fatalf("delete-only replicate --prune failed: %v", err)
	}
	if result.Deleted != 1 {
		t.Fatalf("expected Deleted=1, got %+v", result)
	}
	if _, err := targetRepo.Reference(orphanRef, true); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("expected orphan branch to be pruned, got err=%v", err)
	}
}

// Replicate's bootstrap shortcut must not fire when --prune --all-refs has
// stale other-kind refs to delete on target; otherwise replicate would
// claim "target matches source" while leaving orphaned refs/notes/* behind.
func TestRun_IntegrationReplicateAllRefsPruneSkipsBootstrapForStaleOtherRef(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 1)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}
	// Target has an orphaned notes ref that doesn't exist on source.
	staleHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve source head: %v", err)
	}
	if err := copyRefsAndObjects(sourceRepo.Storer, targetRepo.Storer, []plumbing.ReferenceName{plumbing.NewBranchReferenceName(testBranch)}); err != nil {
		t.Fatalf("copy target baseline: %v", err)
	}
	staleNotes := plumbing.ReferenceName("refs/notes/stale")
	if err := targetRepo.Storer.SetReference(plumbing.NewHashReference(staleNotes, staleHead.Hash())); err != nil {
		t.Fatalf("set stale notes ref on target: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	result, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		Mode:         modeReplicate,
		AllRefs:      true,
		Prune:        true,
	})
	if err != nil {
		t.Fatalf("replicate --all-refs --prune failed: %v", err)
	}
	if result.RelayMode == relayModeBootstrap {
		t.Fatalf("expected replicate to take prune path, not bootstrap; got RelayMode=%q", result.RelayMode)
	}
	if _, err := targetRepo.Reference(staleNotes, true); err == nil {
		t.Fatalf("expected stale %s to be pruned from target", staleNotes)
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("unexpected error resolving stale ref: %v", err)
	}
}

// Replicate's relay covers other-kind refs (notes, pulls, custom namespaces)
// just like branches and tags — the overwrite semantics make the
// fast-forward concern that keeps them out of incremental sync relay
// irrelevant here. This pins idempotent re-runs: replicate --all-refs
// must keep working when a notes ref updates between runs.
func TestRun_IntegrationAllRefsReplicateUpdatesOtherKindOnSecondRun(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)

	notesRef := plumbing.ReferenceName("refs/notes/commits")
	syncertest.SetRefAtBranch(t, sourceRepo, notesRef, testBranch)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	cfg := Config{
		Source:       Endpoint{URL: sourceServer.RepoURL()},
		Target:       Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode: protocolModeAuto,
		Mode:         modeReplicate,
		AllRefs:      true,
	}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("first replicate --all-refs failed: %v", err)
	}

	// Move the notes ref forward on the source and run replicate again —
	// this used to fail with "replicate-unsupported-ref-kind".
	makeCommits(t, sourceRepo, sourceFS, 1)
	updatedHead, err := sourceRepo.Reference(plumbing.NewBranchReferenceName(testBranch), true)
	if err != nil {
		t.Fatalf("resolve updated source head: %v", err)
	}
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(notesRef, updatedHead.Hash())); err != nil {
		t.Fatalf("update source notes ref: %v", err)
	}
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("second replicate --all-refs failed: %v", err)
	}
	if !result.Relay {
		t.Errorf("expected relay path on second replicate, got Relay=false RelayMode=%q", result.RelayMode)
	}
	gotNotes, err := targetRepo.Reference(notesRef, true)
	if err != nil {
		t.Fatalf("expected refs/notes/commits on target: %v", err)
	}
	if gotNotes.Hash() != updatedHead.Hash() {
		t.Fatalf("target notes hash = %s, want %s", gotNotes.Hash(), updatedHead.Hash())
	}
}

func TestRun_IntegrationAllRefsRejectsCustomMappingWithoutAllRefs(t *testing.T) {
	_, err := Run(context.Background(), Config{
		Source:       Endpoint{URL: "https://example.invalid/source.git"},
		Target:       Endpoint{URL: "https://example.invalid/target.git"},
		ProtocolMode: protocolModeAuto,
		Mappings:     []RefMapping{{Source: "refs/notes/commits", Target: "refs/notes/mirror"}},
	})
	if err == nil {
		t.Fatal("expected error when mapping refs/notes/* without AllRefs")
	}
	if !strings.Contains(err.Error(), "unsupported source ref kind") {
		t.Fatalf("expected unsupported-kind error, got %v", err)
	}
}

func newSourceRepo(t *testing.T) (*git.Repository, billy.Filesystem) {
	return syncertest.NewMemoryRepo(t)
}

func makeCommits(t *testing.T, repo *git.Repository, fs billy.Filesystem, count int) {
	syncertest.MakeCommits(t, repo, fs, count)
}

func makeLargeCommits(t *testing.T, repo *git.Repository, fs billy.Filesystem, count int, blobSize int) {
	syncertest.MakeLargeCommits(t, repo, fs, count, blobSize)
}

var objectSignature = signature()

func signature() object.Signature {
	return object.Signature{
		Name:  "test",
		Email: "test@example.com",
		When:  time.Unix(1, 0).UTC(),
	}
}

func assertHeadsMatch(t *testing.T, sourceRepo, targetRepo *git.Repository, branch string) {
	syncertest.AssertBranchHeadsMatch(t, sourceRepo, targetRepo, branch)
}

type metricKind string

const (
	serviceUploadPack  = string(transport.UploadPackService)
	serviceReceivePack = string(transport.ReceivePackService)

	metricInfoRefs metricKind = "info_refs"
	metricPack     metricKind = "pack"
)

type exchangeMetric struct {
	service string
	kind    metricKind
	in      int64
	out     int64
	wants   int
	haves   int
}

type smartHTTPRepoServer struct {
	tb       testing.TB
	server   *httptest.Server
	repo     *git.Repository
	repoPath string
	v2       bool
	username string
	password string

	receivePackBodyLimit int64
	receivePackNoThin    bool
	receivePackThinCap   bool
	commandHook          func(*packp.UpdateRequests) *packp.ReportStatus
	receivePackHook      func(*packp.UpdateRequests, bool) *packp.ReportStatus
	// receivePackUnpackForHook decodes a pushed packfile into the target
	// storer before receivePackHook answers with its own report. A hook that
	// returns a report short-circuits transport.ReceivePack, which is what
	// would otherwise have unpacked the objects — so a hook that applies some
	// of the request's ref commands itself needs this, or it leaves those refs
	// pointing at objects the target does not have and every assertion about
	// them passes on hashes alone. Objects for the refused command land too,
	// which is what a real receive-pack does whenever any command in the
	// request succeeds.
	receivePackUnpackForHook bool
	// receivePackNoReportStatus drops report-status from the receive-pack
	// advertisement, so the client cannot learn any per-ref outcome.
	receivePackNoReportStatus bool
	uploadPackRaw             func(http.ResponseWriter, *http.Request, []byte) bool
	uploadPackV2FetchRaw      func(http.ResponseWriter, v2TestCommandRequest, []byte) bool
	receivePackRaw            func(http.ResponseWriter, *http.Request) bool

	mu      sync.Mutex
	metrics []exchangeMetric
	// lsRefsArgs is the argument list of the most recent ls-refs request, so a
	// test can assert on what actually went on the wire.
	lsRefsArgs []string

	// lsRefsNoUnborn drops "unborn" from the advertised ls-refs features, for
	// testing that the client does not send an unadvertised argument.
	lsRefsNoUnborn bool
}

// LastLSRefsArgs returns the arguments of the most recent ls-refs request.
func (s *smartHTTPRepoServer) LastLSRefsArgs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lsRefsArgs...)
}

func newSmartHTTPRepoServer(tb testing.TB, repo *git.Repository) *smartHTTPRepoServer {
	tb.Helper()

	s := &smartHTTPRepoServer{
		tb:       tb,
		repo:     repo,
		repoPath: "/repo.git",
	}
	s.server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

func newSmartHTTPRepoServerV2(tb testing.TB, repo *git.Repository) *smartHTTPRepoServer {
	tb.Helper()

	s := newSmartHTTPRepoServer(tb, repo)
	s.v2 = true
	return s
}

func newAuthenticatedSmartHTTPRepoServer(tb testing.TB, repo *git.Repository, username, password string) *smartHTTPRepoServer {
	tb.Helper()

	s := newSmartHTTPRepoServer(tb, repo)
	s.username = username
	s.password = password
	return s
}

func (s *smartHTTPRepoServer) Close() {
	s.server.Close()
}

func (s *smartHTTPRepoServer) RepoURL() string {
	return s.server.URL + s.repoPath
}

func (s *smartHTTPRepoServer) ResetMetrics() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics = nil
}

func (s *smartHTTPRepoServer) Count(service string, kind metricKind) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, metric := range s.metrics {
		if metric.service == service && metric.kind == kind {
			count++
		}
	}
	return count
}

func (s *smartHTTPRepoServer) BytesIn(service string, kind metricKind) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int64
	for _, metric := range s.metrics {
		if metric.service == service && metric.kind == kind {
			total += metric.in
		}
	}
	return total
}

func (s *smartHTTPRepoServer) BytesOut(service string, kind metricKind) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int64
	for _, metric := range s.metrics {
		if metric.service == service && metric.kind == kind {
			total += metric.out
		}
	}
	return total
}

func (s *smartHTTPRepoServer) Wants(service string, kind metricKind) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, metric := range s.metrics {
		if metric.service == service && metric.kind == kind {
			total += metric.wants
		}
	}
	return total
}

func (s *smartHTTPRepoServer) Haves(service string, kind metricKind) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, metric := range s.metrics {
		if metric.service == service && metric.kind == kind {
			total += metric.haves
		}
	}
	return total
}

func (s *smartHTTPRepoServer) handle(w http.ResponseWriter, r *http.Request) {
	if s.username != "" || s.password != "" {
		username, password, ok := r.BasicAuth()
		if !ok || username != s.username || password != s.password {
			w.Header().Set("WWW-Authenticate", `Basic realm="git-sync-test"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == s.repoPath+"/info/refs":
		s.handleInfoRefs(w, r)
	case r.Method == http.MethodPost && r.URL.Path == s.repoPath+"/"+serviceUploadPack:
		s.handleUploadPack(w, r)
	case r.Method == http.MethodPost && r.URL.Path == s.repoPath+"/"+serviceReceivePack:
		s.handleReceivePack(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *smartHTTPRepoServer) handleInfoRefs(w http.ResponseWriter, r *http.Request) {
	service := r.URL.Query().Get("service")
	if service != serviceUploadPack && service != serviceReceivePack {
		http.Error(w, "missing service", http.StatusBadRequest)
		return
	}
	if s.v2 && service == serviceUploadPack && strings.Contains(r.Header.Get("Git-Protocol"), "version=2") {
		s.handleInfoRefsV2(w, r)
		return
	}

	var buf bytes.Buffer
	if err := transport.AdvertiseRefs(r.Context(), s.repo.Storer, &buf, service, false, protocol.V0); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if service == serviceReceivePack && (s.receivePackNoThin || s.receivePackThinCap || s.receivePackNoReportStatus) {
		rewritten, err := rewriteReceivePackAdvertisement(buf.Bytes(), func(caps *capability.List) {
			if s.receivePackThinCap {
				caps.Delete(capability.Capability("no-thin"))
			}
			if s.receivePackNoThin {
				caps.Set(capability.Capability("no-thin"))
			}
			if s.receivePackNoReportStatus {
				caps.Delete(capability.ReportStatus)
			}
		})
		if err != nil {
			s.tb.Fatalf("rewrite receive-pack advertisement: %v", err)
		}
		buf.Reset()
		_, _ = buf.Write(rewritten)
	}

	w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-advertisement", service))
	if _, err := w.Write(buf.Bytes()); err != nil {
		s.tb.Fatalf("write advertised refs: %v", err)
	}

	s.recordMetric(service, metricInfoRefs, 0, int64(buf.Len()), 0, 0)
}

func rewriteReceivePackAdvertisement(data []byte, mutate func(*capability.List)) ([]byte, error) {
	ar := &packp.AdvRefs{}
	if err := ar.Decode(bytes.NewReader(data)); err == nil {
		mutate(&ar.Capabilities)
		var buf bytes.Buffer
		if err := ar.Encode(&buf); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}

	rd := bytes.NewReader(data)
	var smart packp.SmartReply
	if err := smart.Decode(rd); err != nil {
		return nil, err
	}
	ar = &packp.AdvRefs{}
	if err := ar.Decode(rd); err != nil {
		return nil, err
	}
	mutate(&ar.Capabilities)
	var buf bytes.Buffer
	if err := smart.Encode(&buf); err != nil {
		return nil, err
	}
	if err := ar.Encode(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (s *smartHTTPRepoServer) handleInfoRefsV2(w http.ResponseWriter, _ *http.Request) {
	var buf bytes.Buffer
	lsRefs := "ls-refs=unborn\n"
	if s.lsRefsNoUnborn {
		lsRefs = "ls-refs\n"
	}
	lines := []string{
		"version 2\n",
		lsRefs,
		"fetch=thin-pack filter\n",
		"agent=test-server\n",
	}
	for _, line := range lines {
		if _, err := pktline.WriteString(&buf, line); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if err := pktline.WriteFlush(&buf); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-advertisement", serviceUploadPack))
	if _, err := w.Write(buf.Bytes()); err != nil {
		s.tb.Fatalf("write v2 advertised refs: %v", err)
	}

	s.recordMetric(serviceUploadPack, metricInfoRefs, 0, int64(buf.Len()), 0, 0)
}

func (s *smartHTTPRepoServer) handleUploadPack(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer r.Body.Close()
	if s.v2 && strings.Contains(r.Header.Get("Git-Protocol"), "version=2") {
		s.handleUploadPackV2(w, r, body)
		return
	}
	if s.uploadPackRaw != nil && s.uploadPackRaw(w, r, body) {
		return
	}

	wantCount := strings.Count(string(body), "want ")
	haveCount := strings.Count(string(body), "have ")

	var buf bytes.Buffer
	reader := io.NopCloser(bytes.NewReader(body))
	writer := nopWriteCloser{&buf}
	if err := transport.UploadPack(r.Context(), s.repo.Storer, reader, writer, &transport.UploadPackRequest{
		StatelessRPC: true,
	}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", serviceUploadPack))
	if _, err := w.Write(buf.Bytes()); err != nil {
		s.tb.Fatalf("write upload-pack response: %v", err)
	}

	s.recordMetric(serviceUploadPack, metricPack, int64(len(body)), int64(buf.Len()), wantCount, haveCount)
}

func (s *smartHTTPRepoServer) handleUploadPackV2(w http.ResponseWriter, _ *http.Request, body []byte) {
	req, err := decodeV2TestCommandRequest(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	switch req.Command {
	case "ls-refs":
		s.handleUploadPackV2LSRefs(w, req, body)
	case "fetch":
		s.handleUploadPackV2Fetch(w, req, body)
	default:
		http.Error(w, "unsupported v2 command", http.StatusBadRequest)
	}
}

func (s *smartHTTPRepoServer) handleUploadPackV2LSRefs(w http.ResponseWriter, req v2TestCommandRequest, body []byte) {
	s.mu.Lock()
	s.lsRefsArgs = append([]string(nil), req.Args...)
	s.mu.Unlock()

	prefixes := make([]string, 0, len(req.Args))
	wantSymrefs := false
	wantUnborn := false
	for _, arg := range req.Args {
		switch {
		case strings.HasPrefix(arg, "ref-prefix "):
			prefixes = append(prefixes, strings.TrimPrefix(arg, "ref-prefix "))
		case arg == "symrefs":
			wantSymrefs = true
		case arg == "unborn":
			wantUnborn = true
		}
	}

	refs, err := s.refsMatchingPrefixes(prefixes)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var buf bytes.Buffer
	// Real git emits HEAD with symref-target attribute under "symrefs", as
	// long as a ref-prefix covers HEAD (or no prefixes are given).
	if wantSymrefs && coversHead(prefixes) {
		if line, ok := s.lsRefsHeadLine(wantUnborn); ok {
			if _, err := pktline.WriteString(&buf, line); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
	}
	for _, ref := range refs {
		if _, err := pktline.WriteString(&buf, ref.Hash().String()+" "+ref.Name().String()+"\n"); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if err := pktline.WriteFlush(&buf); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", serviceUploadPack))
	if _, err := w.Write(buf.Bytes()); err != nil {
		s.tb.Fatalf("write v2 ls-refs response: %v", err)
	}

	s.recordMetric(serviceUploadPack, metricPack, int64(len(body)), int64(buf.Len()), 0, 0)
}

func (s *smartHTTPRepoServer) handleUploadPackV2Fetch(w http.ResponseWriter, req v2TestCommandRequest, body []byte) {
	if s.uploadPackV2FetchRaw != nil && s.uploadPackV2FetchRaw(w, req, body) {
		return
	}

	var wants []plumbing.Hash
	var haves []plumbing.Hash
	for _, arg := range req.Args {
		switch {
		case strings.HasPrefix(arg, "want "):
			wants = append(wants, plumbing.NewHash(strings.TrimPrefix(arg, "want ")))
		case strings.HasPrefix(arg, "have "):
			haves = append(haves, plumbing.NewHash(strings.TrimPrefix(arg, "have ")))
		}
	}

	hashes, err := revlist.Objects(s.repo.Storer, wants, haves)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var pack bytes.Buffer
	enc := packfile.NewEncoder(&pack, s.repo.Storer, false)
	if _, err := enc.Encode(hashes, 10); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var buf bytes.Buffer
	if _, err := pktline.WriteString(&buf, "packfile\n"); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for offset := 0; offset < pack.Len(); offset += 65515 {
		end := offset + 65515
		if end > pack.Len() {
			end = pack.Len()
		}
		payload := append([]byte{1}, pack.Bytes()[offset:end]...)
		if _, err := pktline.Write(&buf, payload); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if err := pktline.WriteFlush(&buf); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", serviceUploadPack))
	if _, err := w.Write(buf.Bytes()); err != nil {
		if isConnectionCloseError(err) {
			return
		}
		s.tb.Fatalf("write v2 fetch response: %v", err)
	}

	s.recordMetric(serviceUploadPack, metricPack, int64(len(body)), int64(buf.Len()), len(wants), len(haves))
}

func (s *smartHTTPRepoServer) handleReceivePack(w http.ResponseWriter, r *http.Request) {
	if s.receivePackRaw != nil && s.receivePackRaw(w, r) {
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer r.Body.Close()

	if s.receivePackBodyLimit > 0 && int64(len(body)) > s.receivePackBodyLimit {
		report := &packp.ReportStatus{}
		report.UnpackStatus = fmt.Sprintf("push rejected: body exceeded size limit %d (trace_id=00000000000000000000000000000000)", s.receivePackBodyLimit)

		var buf bytes.Buffer
		if err := report.Encode(&buf); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", serviceReceivePack))
		if _, err := w.Write(buf.Bytes()); err != nil {
			s.tb.Fatalf("write receive-pack rejection: %v", err)
		}
		s.recordMetric(serviceReceivePack, metricPack, int64(len(body)), int64(buf.Len()), 0, 0)
		return
	}

	hasPack := receivePackPackOffset(body) >= 0

	// For no-PACK requests, handle manually since transport.ReceivePack
	// expects a packfile when there are create/update commands.
	if !hasPack {
		req := &packp.UpdateRequests{}
		if err := req.Decode(bytes.NewReader(body)); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if s.commandHook != nil {
			if report := s.commandHook(req); report != nil {
				s.writeReceivePackReport(w, report, &req.Capabilities, len(body))
				return
			}
		}
		if s.receivePackHook != nil {
			if report := s.receivePackHook(req, false); report != nil {
				s.writeReceivePackReport(w, report, &req.Capabilities, len(body))
				return
			}
		}
		if s.receivePackNoReportStatus {
			// A target that advertised no report-status must not answer with
			// one here either, or half its requests would quietly be
			// reporting — delete-only pushes carry no pack and land in this
			// branch.
			s.applyReceivePackBody(w, body)
			return
		}

		report := &packp.ReportStatus{}
		report.UnpackStatus = "ok"
		for _, cmd := range req.Commands {
			status := "ok"
			if cmd.New.IsZero() {
				if err := s.repo.Storer.RemoveReference(cmd.Name); err != nil {
					status = err.Error()
				}
			} else {
				if err := s.repo.Storer.SetReference(plumbing.NewHashReference(cmd.Name, cmd.New)); err != nil {
					status = err.Error()
				}
			}
			report.CommandStatuses = append(report.CommandStatuses, &packp.CommandStatus{
				ReferenceName: cmd.Name,
				Status:        status,
			})
		}

		s.writeReceivePackReport(w, report, &req.Capabilities, len(body))
		return
	}

	if s.receivePackHook != nil {
		req := &packp.UpdateRequests{}
		if err := req.Decode(bytes.NewReader(body)); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if s.receivePackUnpackForHook {
			if err := unpackPushedObjects(s.repo.Storer, body); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		if report := s.receivePackHook(req, true); report != nil {
			s.writeReceivePackReport(w, report, &req.Capabilities, len(body))
			return
		}
	}

	var buf bytes.Buffer
	reader := io.NopCloser(bytes.NewReader(body))
	writer := nopWriteCloser{&buf}
	rpErr := transport.ReceivePack(r.Context(), s.repo.Storer, reader, writer, &transport.ReceivePackRequest{
		StatelessRPC: true,
	})

	w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", serviceReceivePack))
	if _, err := w.Write(buf.Bytes()); err != nil {
		s.tb.Fatalf("write receive-pack response: %v", err)
	}
	if rpErr != nil {
		return
	}

	s.recordMetric(serviceReceivePack, metricPack, int64(len(body)), int64(buf.Len()), 0, 0)
}

// applyReceivePackBody unpacks a receive-pack request's objects and applies
// its ref commands, answering with an empty body, which is what a client that
// did not negotiate report-status expects. The pack-less path uses it, as
// it applies commands without go-git's server-side ReceivePack.
func (s *smartHTTPRepoServer) applyReceivePackBody(w http.ResponseWriter, body []byte) {
	req := &packp.UpdateRequests{}
	if err := req.Decode(bytes.NewReader(body)); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := unpackPushedObjects(s.repo.Storer, body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Same compare-and-swap fidelity as the hook path; "" denies nothing.
	report := applyCommandsExcept(s.repo.Storer, req, "", "")
	for _, cs := range report.CommandStatuses {
		if cs.Status != "ok" {
			http.Error(w, fmt.Sprintf("%s: %s", cs.ReferenceName, cs.Status), http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", serviceReceivePack))
	s.recordMetric(serviceReceivePack, metricPack, int64(len(body)), 0, 0, 0)
}

// writeReceivePackReport encodes a report-status, optionally wrapped in
// sideband (matching what transport.ReceivePack would produce), and writes it.
func (s *smartHTTPRepoServer) writeReceivePackReport(w http.ResponseWriter, report *packp.ReportStatus, caps *capability.List, bodyLen int) {
	var buf bytes.Buffer
	var writer io.Writer = &buf
	useSideband := false
	if caps != nil && !caps.Supports(capability.NoProgress) {
		if caps.Supports(capability.Sideband64k) {
			writer = sideband.NewMuxer(sideband.Sideband64k, &buf)
			useSideband = true
		} else if caps.Supports(capability.Sideband) {
			writer = sideband.NewMuxer(sideband.Sideband, &buf)
			useSideband = true
		}
	}

	wc := nopWriteCloser{writer}
	if err := report.Encode(wc); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if useSideband {
		_ = pktline.WriteFlush(&buf)
	}

	w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", serviceReceivePack))
	if _, err := w.Write(buf.Bytes()); err != nil {
		s.tb.Fatalf("write receive-pack report: %v", err)
	}
	s.recordMetric(serviceReceivePack, metricPack, int64(bodyLen), int64(buf.Len()), 0, 0)
}

// nopWriteCloser wraps an io.Writer to satisfy io.WriteCloser.
type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func (s *smartHTTPRepoServer) recordMetric(service string, kind metricKind, in, out int64, wants, haves int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics = append(s.metrics, exchangeMetric{
		service: service,
		kind:    kind,
		in:      in,
		out:     out,
		wants:   wants,
		haves:   haves,
	})
}

func isConnectionCloseError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset by peer")
}

// coversHead reports whether the ls-refs prefix list would include HEAD.
func coversHead(prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if p == "HEAD" {
			return true
		}
	}
	return false
}

// lsRefsHeadLine formats a v2 ls-refs HEAD line with the symref-target
// attribute, matching what real git advertises under "symrefs".
//
// When HEAD's target does not exist, real git emits an "unborn HEAD" line if
// the client asked for the unborn argument and says nothing at all if it did
// not — which is precisely the ambiguity that argument exists to remove. The
// fake reproduced only the silent half, which is why nothing here exercised
// RefService.HeadUnborn end to end: deleting the request argument left the
// whole suite green.
func (s *smartHTTPRepoServer) lsRefsHeadLine(wantUnborn bool) (string, bool) {
	head, err := s.repo.Storer.Reference(plumbing.HEAD)
	if err != nil || head.Type() != plumbing.SymbolicReference {
		return "", false
	}
	resolved, err := s.repo.Reference(head.Target(), true)
	if err != nil {
		if wantUnborn {
			return fmt.Sprintf("unborn %s symref-target:%s\n", plumbing.HEAD, head.Target()), true
		}
		return "", false
	}
	return fmt.Sprintf("%s HEAD symref-target:%s\n", resolved.Hash(), head.Target()), true
}

func (s *smartHTTPRepoServer) refsMatchingPrefixes(prefixes []string) ([]*plumbing.Reference, error) {
	iter, err := s.repo.Storer.IterReferences()
	if err != nil {
		return nil, err
	}
	defer iter.Close()

	var refs []*plumbing.Reference
	err = iter.ForEach(func(ref *plumbing.Reference) error {
		if ref.Type() != plumbing.HashReference {
			return nil
		}
		if len(prefixes) > 0 {
			matched := false
			for _, prefix := range prefixes {
				if strings.HasPrefix(ref.Name().String(), prefix) {
					matched = true
					break
				}
			}
			if !matched {
				return nil
			}
		}
		refs = append(refs, ref)
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(refs, func(i, j int) bool {
		return refs[i].Name().String() < refs[j].Name().String()
	})
	return refs, nil
}

type v2TestCommandRequest struct {
	Command string
	Args    []string
}

func decodeV2TestCommandRequest(body []byte) (v2TestCommandRequest, error) {
	reader := gitproto.NewPacketReader(bytes.NewReader(body))
	req := v2TestCommandRequest{}
	inArgs := false

	for {
		kind, payload, err := reader.ReadPacket()
		if err != nil {
			return req, err
		}
		switch kind {
		case gitproto.PacketFlush:
			return req, nil
		case gitproto.PacketDelim:
			inArgs = true
		case gitproto.PacketData:
			line := strings.TrimSuffix(string(payload), "\n")
			if strings.HasPrefix(line, "command=") {
				req.Command = strings.TrimPrefix(line, "command=")
				continue
			}
			if inArgs {
				req.Args = append(req.Args, line)
			}
		case gitproto.PacketResponseEnd:
			return req, nil
		default:
			return req, fmt.Errorf("unexpected packet type %v", kind)
		}
	}
}

func TestMain(m *testing.M) {
	// Isolate tests from the host's system/global git config (e.g.
	// commit.gpgSign=true). This covers both go-git and the git binary the
	// SSH integration tests shell out to, which the go-git-only plugin
	// override did not.
	syncertest.IsolateGitConfig()
	os.Exit(m.Run())
}

func TestBootstrap_IntegrationFailedRunStillReportsItsRoute(t *testing.T) {
	// A failed bootstrap must still say which strategy ran. The route facts are
	// known before the first push, and zeroing them on the error path is why a
	// stuck repo's logs could never answer "which path did it take?" — the gap
	// that made ENT-2054 a source read instead of a log query.
	sourceRepo, sourceFS := newSourceRepo(t)
	makeLargeCommits(t, sourceRepo, sourceFS, 40, 5_000)

	targetRepo, err := git.Init(memory.NewStorage())
	if err != nil {
		t.Fatalf("init target repo: %v", err)
	}

	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()

	// Refuse every pack-bearing push so the run fails inside batched bootstrap.
	targetServer.receivePackHook = func(req *packp.UpdateRequests, hasPack bool) *packp.ReportStatus {
		if !hasPack {
			return nil
		}
		return syncertest.DenyRefsReport(req, "nope")
	}

	result, err := Bootstrap(context.Background(), Config{
		Source:             Endpoint{URL: sourceServer.RepoURL()},
		Target:             Endpoint{URL: targetServer.RepoURL()},
		ProtocolMode:       protocolModeAuto,
		TargetMaxPackBytes: 100_000,
	})
	if err == nil {
		t.Fatal("expected the batched bootstrap to fail")
	}
	if result.RelayMode != relayModeBootstrapBatch {
		t.Fatalf("expected the failed run to report relayMode=%q, got %q", relayModeBootstrapBatch, result.RelayMode)
	}
	if !result.Batching {
		t.Fatalf("expected the failed run to report batching, got %+v", result)
	}
	if result.RelayReason == "" {
		t.Fatal("expected the failed run to carry its relay reason")
	}
}

// TestRun_IntegrationFastForwardsTipTheTargetHolds covers a branch whose new
// tip the target already holds under another ref, as nixos-unstable trails
// master in NixOS/nixpkgs. The planning fetch prunes that tip, so the sync
// settles the fast-forward against the source: a real one updates, a rewind
// blocks, and neither aborts the run.
func TestRun_IntegrationFastForwardsTipTheTargetHolds(t *testing.T) {
	sourceRepo, sourceFS := newSourceRepo(t)
	makeCommits(t, sourceRepo, sourceFS, 2)
	trailingRef := plumbing.NewBranchReferenceName("trailing")
	old := branchTip(t, sourceRepo, testBranch)
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(trailingRef, old)); err != nil {
		t.Fatalf("seed trailing: %v", err)
	}
	makeCommits(t, sourceRepo, sourceFS, 2)
	tip, err := sourceRepo.CommitObject(branchTip(t, sourceRepo, testBranch))
	if err != nil {
		t.Fatalf("load %s tip: %v", testBranch, err)
	}
	// One commit past old; the target holds it under master.
	next := tip.ParentHashes[0]

	targetRepo, _ := newSourceRepo(t)
	sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
	targetServer := newSmartHTTPRepoServer(t, targetRepo)
	defer sourceServer.Close()
	defer targetServer.Close()
	cfg := Config{
		Source: Endpoint{URL: sourceServer.RepoURL()},
		Target: Endpoint{URL: targetServer.RepoURL()},
	}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(trailingRef, next)); err != nil {
		t.Fatalf("advance trailing: %v", err)
	}
	result, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("fast-forward resync: %v (plans %+v)", err, result.Plans)
	}
	if result.Blocked != 0 || result.Pushed != 1 {
		t.Fatalf("expected 1 push and no blocks, got %+v", result)
	}
	if got := branchTip(t, targetRepo, "trailing"); got != next {
		t.Fatalf("target trailing at %s, want %s", got, next)
	}

	// Rewind trailing behind its target: a block, not an update.
	if err := sourceRepo.Storer.SetReference(plumbing.NewHashReference(trailingRef, old)); err != nil {
		t.Fatalf("rewind trailing: %v", err)
	}
	result, err = Run(context.Background(), cfg)
	if err == nil || result.Blocked != 1 {
		t.Fatalf("expected the rewind to block, got err=%v result=%+v", err, result)
	}
	for _, plan := range result.Plans {
		if plan.TargetRef != trailingRef {
			continue
		}
		if plan.Action != ActionBlock || !strings.Contains(plan.Reason, "is not an ancestor of") {
			t.Fatalf("rewind plan: got %s (%s)", plan.Action, plan.Reason)
		}
	}
	if got := branchTip(t, targetRepo, "trailing"); got != next {
		t.Fatalf("rewind moved target trailing to %s", got)
	}
}

func branchTip(t *testing.T, repo *git.Repository, branch string) plumbing.Hash {
	t.Helper()
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		t.Fatalf("resolve %s: %v", branch, err)
	}
	return ref.Hash()
}

// Fetch reports the haves it offered: all it was given, or with a cap the
// first MaxHaves of them.
func TestFetch_IntegrationReportsOfferedHaves(t *testing.T) {
	t.Parallel()
	const given = gitproto.RecommendedMaxHaves + 45
	tests := []struct {
		name     string
		maxHaves int
		want     int
	}{
		{name: "no cap", want: given},
		{name: "capped", maxHaves: gitproto.RecommendedMaxHaves, want: gitproto.RecommendedMaxHaves},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sourceRepo, sourceFS := newSourceRepo(t)
			makeCommits(t, sourceRepo, sourceFS, 2)
			sourceServer := newSmartHTTPRepoServerV2(t, sourceRepo)
			defer sourceServer.Close()

			haves := make([]plumbing.Hash, given)
			for i := range haves {
				haves[i] = plumbing.NewHash(fmt.Sprintf("%040x", i+1))
			}
			result, err := Fetch(context.Background(), Config{
				Source:       Endpoint{URL: sourceServer.RepoURL()},
				ProtocolMode: protocolModeV2,
				Branches:     []string{testBranch},
				MaxHaves:     tt.maxHaves,
			}, nil, haves)
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			if len(result.Haves) != tt.want {
				t.Fatalf("reported %d haves, want %d", len(result.Haves), tt.want)
			}
			if got := sourceServer.Haves(serviceUploadPack, metricPack); got != tt.want {
				t.Fatalf("source received %d haves, want %d", got, tt.want)
			}
		})
	}
}

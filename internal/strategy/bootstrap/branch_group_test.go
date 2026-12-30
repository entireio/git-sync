package bootstrap

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage/memory"

	"entire.io/entire/git-sync/internal/gitproto"
	"entire.io/entire/git-sync/internal/planner"
)

// fanOutCommitGraph builds a linear trunk plus forks single-commit branches,
// each hanging off the trunk's second commit.
func fanOutCommitGraph(tb testing.TB, trunkLen, forks int) (parents map[plumbing.Hash][]plumbing.Hash, trunkTip plumbing.Hash, forkTips []plumbing.Hash) {
	tb.Helper()
	store := memory.NewStorage()
	trunk := writeLinearCommitChain(tb, store, trunkLen)
	for i := range forks {
		obj := store.NewEncodedObject()
		when := time.Unix(int64(10_000+i), 0).UTC()
		commit := &object.Commit{
			Author:       object.Signature{Name: "test", Email: "test@example.com", When: when},
			Committer:    object.Signature{Name: "test", Email: "test@example.com", When: when},
			Message:      fmt.Sprintf("fork-%d", i),
			TreeHash:     plumbing.ZeroHash,
			ParentHashes: []plumbing.Hash{trunk[1]},
		}
		if err := commit.Encode(obj); err != nil {
			tb.Fatalf("encode fork %d: %v", i, err)
		}
		hash, err := store.SetEncodedObject(obj)
		if err != nil {
			tb.Fatalf("store fork %d: %v", i, err)
		}
		forkTips = append(forkTips, hash)
	}
	return parentsFromCommitChainStore(tb, store), trunk[trunkLen-1], forkTips
}

// packWithObjects is a pack header announcing count objects, enough for the
// size pre-check to estimate from.
func packWithObjects(count uint32) io.ReadCloser {
	header := make([]byte, 12)
	copy(header, "PACK")
	binary.BigEndian.PutUint32(header[4:], 2)
	binary.BigEndian.PutUint32(header[8:], count)
	return io.NopCloser(bytes.NewReader(header))
}

// groupHarness records what a fan-out bootstrap fetched and pushed, in order.
type groupHarness struct {
	params   Params
	parents  map[plumbing.Hash][]plumbing.Hash
	trunkTip plumbing.Hash
	trunkRef plumbing.ReferenceName
	forkRefs []plumbing.ReferenceName
	events   []string
	// graphWants holds the wants of each commit-graph fetch.
	graphWants [][]plumbing.Hash
	// packPushes holds the commands of each PushPack call.
	packPushes [][]gitproto.PushCommand
	// objectsFor answers the pack header object count for a pack fetch.
	objectsFor func(desired map[plumbing.ReferenceName]gitproto.DesiredRef) uint32
}

func newGroupHarness(t *testing.T, forks int) *groupHarness {
	t.Helper()
	parents, trunkTip, forkTips := fanOutCommitGraph(t, 4, forks)
	h := &groupHarness{
		parents:    parents,
		trunkTip:   trunkTip,
		trunkRef:   plumbing.NewBranchReferenceName("main"),
		objectsFor: func(map[plumbing.ReferenceName]gitproto.DesiredRef) uint32 { return 1 },
	}
	desired := map[plumbing.ReferenceName]planner.DesiredRef{
		h.trunkRef: {SourceRef: h.trunkRef, TargetRef: h.trunkRef, SourceHash: trunkTip, Kind: planner.RefKindBranch, Label: "main"},
	}
	for i, tip := range forkTips {
		ref := plumbing.NewBranchReferenceName(fmt.Sprintf("feature-%02d", i))
		h.forkRefs = append(h.forkRefs, ref)
		desired[ref] = planner.DesiredRef{SourceRef: ref, TargetRef: ref, SourceHash: tip, Kind: planner.RefKindBranch, Label: ref.Short()}
	}
	h.params = Params{
		SourceService: fakeBootstrapSource{
			fetchCommitParents: func(_ context.Context, _ gitproto.Conn, wants []plumbing.Hash, _ []plumbing.Hash) (map[plumbing.Hash][]plumbing.Hash, error) {
				h.events = append(h.events, fmt.Sprintf("graph:%d", len(wants)))
				h.graphWants = append(h.graphWants, slices.Clone(wants))
				return reachableParents(parents, wants...), nil
			},
			fetchPack: func(_ context.Context, _ gitproto.Conn, desired map[plumbing.ReferenceName]gitproto.DesiredRef, _ []plumbing.Hash) (io.ReadCloser, error) {
				return packWithObjects(h.objectsFor(desired)), nil
			},
		},
		TargetPusher: fakeBootstrapPusher{
			pushPack: func(_ context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error {
				if _, err := io.Copy(io.Discard, pack); err != nil {
					return err
				}
				_ = pack.Close()
				h.events = append(h.events, fmt.Sprintf("push:%d", len(cmds)))
				h.packPushes = append(h.packPushes, slices.Clone(cmds))
				return nil
			},
		},
		DesiredRefs:      desired,
		TargetRefs:       map[plumbing.ReferenceName]plumbing.Hash{},
		SourceHeadTarget: h.trunkRef,
		TargetMaxPack:    1024 * 1024,
		RefOutcome: func(plumbing.ReferenceName) (gitproto.RefOutcome, string) {
			return gitproto.RefOutcomeApplied, ""
		},
	}
	return h
}

// pushedCreate reports whether some PushPack created ref directly, not
// through a temp ref.
func (h *groupHarness) pushedCreate(ref plumbing.ReferenceName) bool {
	for _, cmds := range h.packPushes {
		for _, cmd := range cmds {
			if cmd.Name == ref && cmd.Old.IsZero() && !cmd.New.IsZero() {
				return true
			}
		}
	}
	return false
}

func (h *groupHarness) pushedTempRef(ref plumbing.ReferenceName) bool {
	temp := planner.BootstrapTempRef(ref)
	for _, cmds := range h.packPushes {
		for _, cmd := range cmds {
			if cmd.Name == temp {
				return true
			}
		}
	}
	return false
}

// The trunk lands before any other branch is planned, so a run that times out
// while planning the rest still leaves the trunk on the target (ENT-3617).
func TestExecuteBatchedPushesTrunkBeforePlanningOtherBranches(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 3)

	if _, err := Execute(context.Background(), h.params, "empty target"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// Trunk graph, trunk checkpoint push, one graph fetch for all three forks,
	// one group push creating all three.
	want := []string{"graph:1", "push:2", "graph:3", "push:3"}
	if !slices.Equal(h.events, want) {
		t.Fatalf("events = %v, want %v", h.events, want)
	}
}

// Thousands of short-lived branches must not cost a fetch and a push each:
// small branches share one commit-graph fetch and one pack.
func TestExecuteBatchedGroupsSmallBranchesInOnePush(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 5)

	result, err := Execute(context.Background(), h.params, "empty target")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(h.graphWants) != 2 || len(h.graphWants[1]) != 5 {
		t.Fatalf("commit-graph fetches = %v, want the trunk and then all 5 forks together", h.graphWants)
	}
	if len(h.packPushes) != 2 {
		t.Fatalf("PushPack called %d times, want 2 (trunk, then one group)", len(h.packPushes))
	}
	for _, ref := range h.forkRefs {
		if !h.pushedCreate(ref) {
			t.Errorf("%s was not created directly by the group push: %v", ref, h.packPushes)
		}
		if h.pushedTempRef(ref) {
			t.Errorf("%s used a temp ref; a grouped branch needs none", ref)
		}
	}
	if result.Pushed != 6 {
		t.Errorf("Pushed = %d, want 6", result.Pushed)
	}
}

// A group whose pack estimate is over budget splits in half until each part
// fits, and each part still creates its refs directly.
func TestExecuteBatchedSplitsOversizedGroup(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 4)
	h.objectsFor = func(desired map[plumbing.ReferenceName]gitproto.DesiredRef) uint32 {
		if len(desired) > 1 {
			return 1_000_000 // ~715 MiB at 750 B/object, over the 1 MiB budget
		}
		return 1
	}

	if _, err := Execute(context.Background(), h.params, "empty target"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, ref := range h.forkRefs {
		if !h.pushedCreate(ref) {
			t.Errorf("%s was not created after the group split: %v", ref, h.packPushes)
		}
		if h.pushedTempRef(ref) {
			t.Errorf("%s fell back to a temp ref though it fits alone", ref)
		}
	}
	// Trunk plus one push per fork: the 4-group split to 2+2, then to singles.
	if len(h.packPushes) != 5 {
		t.Errorf("PushPack called %d times, want 5", len(h.packPushes))
	}
}

// A branch too big even on its own leaves the group and runs on its own
// checkpoints, through its temp ref, where its chain can be subdivided.
func TestExecuteBatchedOversizedSingleBranchRunsStandalone(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 3)
	big := h.forkRefs[1]
	h.objectsFor = func(desired map[plumbing.ReferenceName]gitproto.DesiredRef) uint32 {
		if _, ok := desired[big]; ok {
			return 1_000_000
		}
		return 1
	}

	if _, err := Execute(context.Background(), h.params, "empty target"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !h.pushedTempRef(big) {
		t.Errorf("%s did not run on its own checkpoints: %v", big, h.packPushes)
	}
	for _, ref := range h.forkRefs {
		if ref == big {
			continue
		}
		if !h.pushedCreate(ref) {
			t.Errorf("%s was not created by a group push: %v", ref, h.packPushes)
		}
	}
}

// tailHarness is a group harness whose forks are checkpoint refs, each a
// history of its own outside refs/heads/, so they ride the tail phase.
func tailHarness(t *testing.T, refs int) (h *groupHarness, checkpoints []plumbing.ReferenceName) {
	t.Helper()
	h = newGroupHarness(t, refs)
	for i, fork := range h.forkRefs {
		tip := h.params.DesiredRefs[fork].SourceHash
		delete(h.params.DesiredRefs, fork)
		ref := plumbing.ReferenceName(fmt.Sprintf("refs/entire/checkpoints/%02d", i))
		h.params.DesiredRefs[ref] = planner.DesiredRef{SourceRef: ref, TargetRef: ref, SourceHash: tip, Kind: planner.RefKindOther, Label: ref.Short()}
		checkpoints = append(checkpoints, ref)
	}
	return h, checkpoints
}

// More tail refs than one pack may carry split as grouped branches do, and
// each part still creates its refs directly.
func TestExecuteBatchedSplitsOversizedTail(t *testing.T) {
	t.Parallel()
	h, checkpoints := tailHarness(t, 4)
	h.objectsFor = func(desired map[plumbing.ReferenceName]gitproto.DesiredRef) uint32 {
		if len(desired) > 1 {
			return 1_000_000 // ~715 MiB at 750 B/object, over the 1 MiB budget
		}
		return 1
	}

	result, err := Execute(context.Background(), h.params, "empty target")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, ref := range checkpoints {
		if !h.pushedCreate(ref) {
			t.Errorf("%s was not created after the tail split: %v", ref, h.packPushes)
		}
	}
	// Trunk plus one push per checkpoint ref: 4 split to 2+2, then to singles.
	if len(h.packPushes) != 5 {
		t.Errorf("PushPack called %d times, want 5", len(h.packPushes))
	}
	if result.Pushed != 5 {
		t.Errorf("Pushed = %d, want 5", result.Pushed)
	}
}

// A tail ref too big even on its own has no checkpoints to split along. It
// goes in a pack of its own, and the rest of the tail still goes in groups.
func TestExecuteBatchedOversizedTailRefPushesAlone(t *testing.T) {
	t.Parallel()
	h, checkpoints := tailHarness(t, 3)
	big := checkpoints[1]
	h.objectsFor = func(desired map[plumbing.ReferenceName]gitproto.DesiredRef) uint32 {
		if _, ok := desired[big]; ok {
			return 1_000_000
		}
		return 1
	}

	if _, err := Execute(context.Background(), h.params, "empty target"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, ref := range checkpoints {
		if !h.pushedCreate(ref) {
			t.Errorf("%s was not created: %v", ref, h.packPushes)
		}
	}
	alone := slices.ContainsFunc(h.packPushes, func(cmds []gitproto.PushCommand) bool {
		return len(cmds) == 1 && cmds[0].Name == big
	})
	if !alone {
		t.Errorf("%s was not pushed in a pack of its own: %v", big, h.packPushes)
	}
}

// A branch with a resume marker keeps its own batch, so the marker is resumed
// from and then cleaned up rather than stranded.
func TestExecuteBatchedBranchWithResumeMarkerRunsStandalone(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 2)
	resumed := h.forkRefs[0]
	resumedTip := h.params.DesiredRefs[resumed].SourceHash
	h.params.TargetRefs[planner.BootstrapTempRef(resumed)] = resumedTip
	var commandPushes [][]gitproto.PushCommand
	pusher, ok := h.params.TargetPusher.(fakeBootstrapPusher)
	if !ok {
		t.Fatalf("harness pusher is %T", h.params.TargetPusher)
	}
	pusher.pushCommands = func(_ context.Context, cmds []gitproto.PushCommand) error {
		commandPushes = append(commandPushes, slices.Clone(cmds))
		return nil
	}
	h.params.TargetPusher = pusher

	if _, err := Execute(context.Background(), h.params, "empty target"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, cmds := range h.packPushes {
		for _, cmd := range cmds {
			if cmd.Name == resumed {
				t.Errorf("%s with a resume marker rode a pack push %v; its marker already holds the tip", resumed, cmds)
			}
		}
	}
	var created, markerDeleted bool
	for _, cmds := range commandPushes {
		for _, cmd := range cmds {
			if cmd.Name == resumed && cmd.New == resumedTip {
				created = true
			}
			if cmd.Name == planner.BootstrapTempRef(resumed) && cmd.Delete {
				markerDeleted = true
			}
		}
	}
	if !created || !markerDeleted {
		t.Errorf("resume cutover for %s: created=%v marker deleted=%v; commands %v", resumed, created, markerDeleted, commandPushes)
	}
	if !h.pushedCreate(h.forkRefs[1]) {
		t.Errorf("%s was not created: %v", h.forkRefs[1], h.packPushes)
	}
}

// deferredForks is what planBatches would leave for after the trunk: every
// fork, planned against the trunk's history.
func (h *groupHarness) deferredForks() deferredBranches {
	stopAt := map[plumbing.Hash]struct{}{}
	for hash := range reachableParents(h.parents, h.trunkTip) {
		stopAt[hash] = struct{}{}
	}
	refs := make([]planner.DesiredRef, len(h.forkRefs))
	for i, ref := range h.forkRefs {
		refs[i] = h.params.DesiredRefs[ref]
	}
	return deferredBranches{refs: refs, haves: []plumbing.Hash{h.trunkTip}, stopAt: stopAt}
}

// Groups are sized with the run's current budget. When the trunk's pushes have
// already lowered it below TargetMaxPack, groups must shrink with it.
func TestPlanAfterTrunkSizesGroupsWithCurrentBudget(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 4)

	countGroups := func(budget int64) int {
		batches, err := planAfterTrunk(context.Background(), h.params, h.deferredForks(), budget, &PlanningStats{})
		if err != nil {
			t.Fatalf("planAfterTrunk: %v", err)
		}
		groups := 0
		for _, batch := range batches {
			if len(batch.group) > 0 {
				groups++
			}
		}
		return groups
	}
	if got := countGroups(h.params.TargetMaxPack); got != 1 {
		t.Errorf("groups at TargetMaxPack = %d, want 1", got)
	}
	// Two one-commit forks per group.
	if got := countGroups(2 * estimatedBytesPerCommit); got != 2 {
		t.Errorf("groups at a lowered budget = %d, want 2", got)
	}
}

// A rejected group push teaches the run the target's limit, as a rejected
// checkpoint push does, so later pushes start under it instead of
// rediscovering it.
func TestPushBranchGroupsLearnsTargetLimit(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 4)
	const announced = 200_000
	pushes := 0
	pusher, ok := h.params.TargetPusher.(fakeBootstrapPusher)
	if !ok {
		t.Fatalf("harness pusher is %T", h.params.TargetPusher)
	}
	pusher.pushPack = func(_ context.Context, _ []gitproto.PushCommand, pack io.ReadCloser) error {
		_ = pack.Close()
		pushes++
		if pushes == 1 {
			return fmt.Errorf("target receive-pack: http 413: body exceeded size limit %d", announced)
		}
		return nil
	}
	h.params.TargetPusher = pusher
	// A rejected request reports no per-ref status.
	h.params.RefOutcome = func(plumbing.ReferenceName) (gitproto.RefOutcome, string) {
		if pushes == 1 {
			return gitproto.RefOutcomeUnknown, ""
		}
		return gitproto.RefOutcomeApplied, ""
	}

	batches, err := planAfterTrunk(context.Background(), h.params, h.deferredForks(), h.params.TargetMaxPack, &PlanningStats{})
	if err != nil {
		t.Fatalf("planAfterTrunk: %v", err)
	}
	if len(batches) != 1 || len(batches[0].group) != 4 {
		t.Fatalf("expected one group of 4, got %+v", batches)
	}
	budget := h.params.TargetMaxPack
	fromObservation := false
	bytesPerObject := int64(estimatedBytesPerObject)
	announcedLimit := int64(0)
	standalone, err := pushBranchGroups(context.Background(), h.params, batches[0].group, groupPushState{
		completedRefs:   map[plumbing.ReferenceName]plumbing.Hash{},
		budget:          &budget,
		fromObservation: &fromObservation,
		bytesPerObject:  &bytesPerObject,
		announced:       &announcedLimit,
	}, &Result{})
	if err != nil {
		t.Fatalf("pushBranchGroups: %v", err)
	}
	if len(standalone) != 0 {
		t.Errorf("standalone = %d branches, want 0", len(standalone))
	}
	if announcedLimit != announced {
		t.Errorf("announced limit = %d, want %d", announcedLimit, announced)
	}
	if budget != announced {
		t.Errorf("budget = %d, want the announced %d", budget, announced)
	}
	if pushes < 3 {
		t.Errorf("pushes = %d, want the rejected group and then its parts", pushes)
	}
}

func TestSplitGroup(t *testing.T) {
	t.Parallel()
	members := make([]plannedBatch, 5)
	for _, tc := range []struct{ parts, want int }{{0, 2}, {2, 2}, {3, 3}, {9, 5}} {
		got := splitGroup(members, tc.parts)
		if len(got) != tc.want {
			t.Errorf("splitGroup(5, %d) = %d parts, want %d", tc.parts, len(got), tc.want)
		}
		total := 0
		for _, part := range got {
			if len(part) == 0 {
				t.Errorf("splitGroup(5, %d) produced an empty part", tc.parts)
			}
			total += len(part)
		}
		if total != len(members) {
			t.Errorf("splitGroup(5, %d) covers %d members, want %d", tc.parts, total, len(members))
		}
	}
}

// The pusher splits ref updates across requests, so a failed push can still
// have created some refs. Those are recorded and never retried: a second
// create with a zero old hash fails on a target that checks it.
func TestPushBranchGroupsDoesNotRetryAppliedRefs(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 4)
	applied := h.forkRefs[0]
	pushes := 0
	var retried []gitproto.PushCommand
	pusher, ok := h.params.TargetPusher.(fakeBootstrapPusher)
	if !ok {
		t.Fatalf("harness pusher is %T", h.params.TargetPusher)
	}
	pusher.pushPack = func(_ context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error {
		_ = pack.Close()
		pushes++
		if pushes == 1 {
			return errors.New("target receive-pack: http 408: request timeout")
		}
		retried = append(retried, cmds...)
		return nil
	}
	h.params.TargetPusher = pusher
	h.params.RefOutcome = func(name plumbing.ReferenceName) (gitproto.RefOutcome, string) {
		if pushes == 1 && name != applied {
			return gitproto.RefOutcomeUnknown, ""
		}
		return gitproto.RefOutcomeApplied, ""
	}

	batches, err := planAfterTrunk(context.Background(), h.params, h.deferredForks(), h.params.TargetMaxPack, &PlanningStats{})
	if err != nil {
		t.Fatalf("planAfterTrunk: %v", err)
	}
	st := newTestGroupState(h.params.TargetMaxPack)
	if _, err := pushBranchGroups(context.Background(), h.params, batches[0].group, st, &Result{}); err != nil {
		t.Fatalf("pushBranchGroups: %v", err)
	}
	for _, cmd := range retried {
		if cmd.Name == applied {
			t.Errorf("retried the create of %s, which the failed push already applied", applied)
		}
	}
	if st.completedRefs[applied].IsZero() {
		t.Errorf("%s was applied by the failed push but not recorded as completed", applied)
	}
	if len(retried) != len(h.forkRefs)-1 {
		t.Errorf("retried %d creates, want %d", len(retried), len(h.forkRefs)-1)
	}
}

// Every member can fit the source fetch limit while their union does not.
// That splits the group instead of failing the run.
func TestPushBranchGroupsSplitsOnSourceFetchLimit(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 2)
	src, ok := h.params.SourceService.(fakeBootstrapSource)
	if !ok {
		t.Fatalf("harness source is %T", h.params.SourceService)
	}
	src.fetchPack = func(_ context.Context, _ gitproto.Conn, desired map[plumbing.ReferenceName]gitproto.DesiredRef, _ []plumbing.Hash) (io.ReadCloser, error) {
		header := packWithObjects(1)
		if len(desired) == 1 {
			return header, nil
		}
		// Header, then more bytes than the fetch limit allows.
		return io.NopCloser(io.MultiReader(header, bytes.NewReader(make([]byte, 4096)))), nil
	}
	h.params.SourceService = src
	pushes := 0
	pusher, ok := h.params.TargetPusher.(fakeBootstrapPusher)
	if !ok {
		t.Fatalf("harness pusher is %T", h.params.TargetPusher)
	}
	pusher.pushPack = func(_ context.Context, _ []gitproto.PushCommand, pack io.ReadCloser) error {
		defer pack.Close()
		pushes++
		_, err := io.Copy(io.Discard, pack)
		return err
	}
	h.params.TargetPusher = pusher
	h.params.RefOutcome = func(plumbing.ReferenceName) (gitproto.RefOutcome, string) {
		return gitproto.RefOutcomeUnknown, ""
	}

	batches, err := planAfterTrunk(context.Background(), h.params, h.deferredForks(), h.params.TargetMaxPack, &PlanningStats{})
	if err != nil {
		t.Fatalf("planAfterTrunk: %v", err)
	}
	st := newTestGroupState(h.params.TargetMaxPack)
	st.fetchLimit = 1024
	if _, err := pushBranchGroups(context.Background(), h.params, batches[0].group, st, &Result{}); err != nil {
		t.Fatalf("pushBranchGroups failed instead of splitting: %v", err)
	}
	if pushes != 3 {
		t.Errorf("pushes = %d, want the over-limit group and then one per member", pushes)
	}
	if *st.announced != 0 || *st.budget != h.params.TargetMaxPack {
		t.Errorf("a source-side limit changed the target state: announced=%d budget=%d", *st.announced, *st.budget)
	}
}

// A branch too big to share a pack runs before the groups still pending, so
// the history it shares with them lands once and becomes their have.
func TestPushBranchGroupsReturnsOversizedBranchBeforePendingGroups(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 4)
	big := h.forkRefs[0]
	h.objectsFor = func(desired map[plumbing.ReferenceName]gitproto.DesiredRef) uint32 {
		if _, ok := desired[big]; ok {
			return 1_000_000
		}
		return 1
	}

	batches, err := planAfterTrunk(context.Background(), h.params, h.deferredForks(), h.params.TargetMaxPack, &PlanningStats{})
	if err != nil {
		t.Fatalf("planAfterTrunk: %v", err)
	}
	next, err := pushBranchGroups(context.Background(), h.params, batches[0].group, newTestGroupState(h.params.TargetMaxPack), &Result{})
	if err != nil {
		t.Fatalf("pushBranchGroups: %v", err)
	}
	if len(next) < 2 || len(next[0].group) != 0 || next[0].Plan.TargetRef != big {
		t.Fatalf("next[0] must be the oversized branch on its own, then the pending groups; got %+v", next)
	}
	pending := 0
	for _, batch := range next[1:] {
		if len(batch.group) == 0 {
			t.Errorf("after the oversized branch, want only groups; got %s", batch.Plan.TargetRef)
		}
		pending += len(batch.group)
	}
	if pending == 0 {
		t.Error("no groups left pending; the oversized branch did not stop the split queue")
	}
}

func newTestGroupState(budget int64) groupPushState {
	fromObservation := false
	bytesPerObject := int64(estimatedBytesPerObject)
	announced := int64(0)
	return groupPushState{
		completedRefs:   map[plumbing.ReferenceName]plumbing.Hash{},
		budget:          &budget,
		fromObservation: &fromObservation,
		bytesPerObject:  &bytesPerObject,
		announced:       &announced,
	}
}

// A replicate run whose pack the target refused hands bootstrap only the
// missing refs, with the trunk already on the target. Every branch is planned
// in one commit-graph fetch against the target's refs, and a branch whose
// history the target already holds is created without a pack.
func TestExecuteBatchedPlansAgainstRefsAlreadyOnTarget(t *testing.T) {
	t.Parallel()
	for _, strategy := range []string{"first-parent", "topo"} {
		t.Run(strategy, func(t *testing.T) {
			t.Parallel()
			testPlansAgainstRefsAlreadyOnTarget(t, strategy)
		})
	}
}

func testPlansAgainstRefsAlreadyOnTarget(t *testing.T, strategy string) {
	t.Helper()
	h := newGroupHarness(t, 3)
	h.params.Strategy = strategy
	merged := plumbing.NewBranchReferenceName("merged")
	mergedTip := h.parents[h.trunkTip][0]
	delete(h.params.DesiredRefs, h.trunkRef)
	h.params.DesiredRefs[merged] = planner.DesiredRef{SourceRef: merged, TargetRef: merged, SourceHash: mergedTip, Kind: planner.RefKindBranch, Label: "merged"}
	h.params.TargetRefs = map[plumbing.ReferenceName]plumbing.Hash{h.trunkRef: h.trunkTip}

	var graphHaves [][]plumbing.Hash
	source, ok := h.params.SourceService.(fakeBootstrapSource)
	if !ok {
		t.Fatalf("unexpected source service %T", h.params.SourceService)
	}
	source.fetchCommitParents = func(_ context.Context, _ gitproto.Conn, wants, haves []plumbing.Hash) (map[plumbing.Hash][]plumbing.Hash, error) {
		h.events = append(h.events, fmt.Sprintf("graph:%d", len(wants)))
		graphHaves = append(graphHaves, slices.Clone(haves))
		// As a source answers: nothing reachable from a have.
		onTarget := reachableParents(h.parents, haves...)
		out := map[plumbing.Hash][]plumbing.Hash{}
		for hash, ps := range reachableParents(h.parents, wants...) {
			if _, have := onTarget[hash]; !have {
				out[hash] = ps
			}
		}
		return out, nil
	}
	h.params.SourceService = source
	var refCreates []gitproto.PushCommand
	pusher, ok := h.params.TargetPusher.(fakeBootstrapPusher)
	if !ok {
		t.Fatalf("unexpected pusher %T", h.params.TargetPusher)
	}
	pusher.pushCommands = func(_ context.Context, cmds []gitproto.PushCommand) error {
		refCreates = append(refCreates, cmds...)
		return nil
	}
	h.params.TargetPusher = pusher

	result, err := Execute(context.Background(), h.params, planner.ReasonReplicatePackRejected)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if want := []string{"graph:4", "push:3"}; !slices.Equal(h.events, want) {
		t.Fatalf("events = %v, want %v", h.events, want)
	}
	if len(graphHaves) != 1 || !slices.Equal(graphHaves[0], []plumbing.Hash{h.trunkTip}) {
		t.Fatalf("commit-graph haves = %v, want the trunk on the target", graphHaves)
	}
	for _, ref := range h.forkRefs {
		if !h.pushedCreate(ref) {
			t.Errorf("%s was not created by the group push: %v", ref, h.packPushes)
		}
	}
	if len(refCreates) != 1 || refCreates[0].Name != merged || refCreates[0].New != mergedTip {
		t.Errorf("ref-only creates = %v, want %s at %s", refCreates, merged, mergedTip)
	}
	if result.Pushed != 4 {
		t.Errorf("Pushed = %d, want 4", result.Pushed)
	}
}

// A resumed bootstrap plans the remaining branches against the target's refs.
// When the target holds more refs than a fetch offers as haves, most of them
// tips of histories of their own such as checkpoints, the trunk must still be
// offered. Otherwise the source resends the trunk's history and every branch
// plans commits the target already holds.
func TestExecuteBatchedPlansAgainstTargetPastHaveCap(t *testing.T) {
	t.Parallel()
	aheadOfTrunk := func(i int) plumbing.ReferenceName {
		return plumbing.NewBranchReferenceName(fmt.Sprintf("a/%03d", i))
	}
	tests := []struct {
		name       string
		sourceHead plumbing.ReferenceName
		trunkRef   plumbing.ReferenceName
		isolated   func(i int) plumbing.ReferenceName
	}{
		{
			name:       "checkpoint refs",
			sourceHead: plumbing.NewBranchReferenceName("main"),
			trunkRef:   plumbing.NewBranchReferenceName("main"),
			isolated: func(i int) plumbing.ReferenceName {
				return plumbing.ReferenceName(fmt.Sprintf("refs/entire/checkpoints/%03d", i))
			},
		},
		{
			name:       "branches named ahead of a develop trunk",
			sourceHead: plumbing.NewBranchReferenceName("develop"),
			trunkRef:   plumbing.NewBranchReferenceName("develop"),
			isolated:   aheadOfTrunk,
		},
		{
			name:       "branches named ahead of a mapped trunk",
			sourceHead: plumbing.NewBranchReferenceName("main"),
			trunkRef:   plumbing.NewBranchReferenceName("mirror/main"),
			isolated:   aheadOfTrunk,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newGroupHarness(t, 3)
			delete(h.params.DesiredRefs, h.trunkRef)
			h.params.SourceHeadTarget = tt.sourceHead
			h.params.TrunkTargetRef = tt.trunkRef
			h.params.TargetRefs = map[plumbing.ReferenceName]plumbing.Hash{tt.trunkRef: h.trunkTip}
			for i := range gitproto.RecommendedMaxHaves + 44 {
				// Each tip is a root commit of its own, with a hash below
				// any the trunk could have.
				h.params.TargetRefs[tt.isolated(i)] = plumbing.NewHash(fmt.Sprintf("00%038x", i+1))
			}

			var offered [][]plumbing.Hash
			var sent []map[plumbing.Hash][]plumbing.Hash
			source, ok := h.params.SourceService.(fakeBootstrapSource)
			if !ok {
				t.Fatalf("unexpected source service %T", h.params.SourceService)
			}
			source.fetchCommitParents = func(_ context.Context, _ gitproto.Conn, wants, haves []plumbing.Hash) (map[plumbing.Hash][]plumbing.Hash, error) {
				haves = gitproto.LimitHaves(haves, gitproto.RecommendedMaxHaves)
				offered = append(offered, haves)
				onTarget := reachableParents(h.parents, haves...)
				out := map[plumbing.Hash][]plumbing.Hash{}
				for hash, ps := range reachableParents(h.parents, wants...) {
					if _, have := onTarget[hash]; !have {
						out[hash] = ps
					}
				}
				sent = append(sent, out)
				return out, nil
			}
			h.params.SourceService = source

			if _, err := Execute(context.Background(), h.params, planner.ReasonReplicatePackRejected); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if len(offered) != 1 {
				t.Fatalf("commit-graph fetches = %d, want 1", len(offered))
			}
			if !slices.Contains(offered[0], h.trunkTip) {
				t.Errorf("the trunk on the target was not among the %d haves offered", len(offered[0]))
			}
			if got := len(sent[0]); got != len(h.forkRefs) {
				t.Errorf("source sent %d commits, want only the %d fork tips", got, len(h.forkRefs))
			}
			for _, ref := range h.forkRefs {
				if !h.pushedCreate(ref) {
					t.Errorf("%s was not created by the group push: %v", ref, h.packPushes)
				}
			}
		})
	}
}

// A refused single-pack push handed in by the caller starts Execute in batched
// mode, so the pack the target already refused is not sent again.
func TestExecuteRejectedPushStartsBatched(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 2)
	h.params.TargetMaxPack = 0
	h.params.RejectedPush = errors.New("http 413: request body too large")

	if _, err := Execute(context.Background(), h.params, planner.ReasonReplicatePackRejected); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// One-shot would be a single push of all three refs.
	if want := []string{"graph:1", "push:2", "graph:2", "push:2"}; !slices.Equal(h.events, want) {
		t.Fatalf("events = %v, want %v", h.events, want)
	}
}

// A refused push that batching cannot fix is the caller's error, unchanged.
func TestExecuteRejectedPushNotBatchable(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 2)
	h.params.TargetMaxPack = 0
	refused := errors.New("http 403: forbidden")
	h.params.RejectedPush = refused

	if _, err := Execute(context.Background(), h.params, planner.ReasonReplicatePackRejected); !errors.Is(err, refused) {
		t.Fatalf("Execute error = %v, want %v", err, refused)
	}
	if len(h.events) != 0 {
		t.Fatalf("events = %v, want no fetch or push", h.events)
	}
}

// The trunk leads, though it is not among the desired refs, then main and the
// other branches, then tags and everything else. Hashes come in the opposite
// order, so sorting by hash would reverse the list.
func TestTargetHavesOrdersByLikelyShare(t *testing.T) {
	t.Parallel()
	develop := plumbing.NewBranchReferenceName("develop")
	checkpoint := plumbing.NewHash("1111111111111111111111111111111111111111")
	tag := plumbing.NewHash("2222222222222222222222222222222222222222")
	branch := plumbing.NewHash("3333333333333333333333333333333333333333")
	main := plumbing.NewHash("4444444444444444444444444444444444444444")
	trunk := plumbing.NewHash("5555555555555555555555555555555555555555")
	got := targetHaves(Params{
		SourceHeadTarget: develop,
		TrunkTargetRef:   develop,
		TargetRefs: map[plumbing.ReferenceName]plumbing.Hash{
			"refs/entire/checkpoints/aa":             checkpoint,
			plumbing.NewTagReferenceName("v1"):       tag,
			plumbing.NewBranchReferenceName("a/one"): branch,
			plumbing.NewBranchReferenceName("main"):  main,
			develop:                                  trunk,
		},
	})
	if want := []plumbing.Hash{trunk, main, branch, tag, checkpoint}; !slices.Equal(got, want) {
		t.Fatalf("targetHaves = %v, want %v", got, want)
	}
}

func TestTargetHavesSkipsResumeMarkers(t *testing.T) {
	t.Parallel()
	main := plumbing.NewBranchReferenceName("main")
	feature := plumbing.NewBranchReferenceName("feature")
	a := plumbing.NewHash("1111111111111111111111111111111111111111")
	b := plumbing.NewHash("2222222222222222222222222222222222222222")
	got := targetHaves(Params{TargetRefs: map[plumbing.ReferenceName]plumbing.Hash{
		main:                                    b,
		plumbing.NewTagReferenceName("v1"):      a,
		plumbing.NewBranchReferenceName("same"): b,
		planner.BootstrapTempRef(feature):       plumbing.NewHash("3333333333333333333333333333333333333333"),
		plumbing.NewBranchReferenceName("gone"): plumbing.ZeroHash,
	}})
	if want := []plumbing.Hash{b, a}; !slices.Equal(got, want) {
		t.Fatalf("targetHaves = %v, want %v", got, want)
	}
}

// Grouped branches log per branch only at Debug: a repository with thousands
// of them must not send thousands of Info records per attempt to the
// embedder's logger. The counts reach Info through "planned remaining
// branches".
func TestGroupedBranchesLogNoPerBranchInfo(t *testing.T) {
	t.Parallel()
	h := newGroupHarness(t, 20)
	var out bytes.Buffer
	h.params.PushLogger = slog.New(slog.NewJSONHandler(&out, nil))
	if _, err := Execute(context.Background(), h.params, "empty target"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	summary := false
	for _, record := range logRecords(t, &out) {
		if record["msg"] == "bootstrap batch planned remaining branches" {
			summary = true
		}
		if branch, ok := record["branch"]; ok && branch != h.trunkRef.String() {
			t.Errorf("per-branch record at %v: %v", record["level"], record)
		}
	}
	if !summary {
		t.Errorf("no \"planned remaining branches\" summary; output=%s", &out)
	}
}

package replicate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"

	"entire.io/entire/git-sync/internal/gitproto"
	"entire.io/entire/git-sync/internal/planner"
)

type fakeSourceService struct {
	fetchPack func(context.Context, gitproto.Conn, map[plumbing.ReferenceName]gitproto.DesiredRef, []plumbing.Hash) (io.ReadCloser, error)
}

func (f fakeSourceService) FetchPack(
	ctx context.Context,
	conn gitproto.Conn,
	desired map[plumbing.ReferenceName]gitproto.DesiredRef,
	haves []plumbing.Hash,
) (io.ReadCloser, error) {
	return f.fetchPack(ctx, conn, desired, haves)
}

type fakeTargetPusher struct {
	pushPack     func(context.Context, []gitproto.PushCommand, io.ReadCloser) error
	pushCommands func(context.Context, []gitproto.PushCommand) error
}

func (f fakeTargetPusher) PushPack(ctx context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error {
	return f.pushPack(ctx, cmds, pack)
}

func (f fakeTargetPusher) PushCommands(ctx context.Context, cmds []gitproto.PushCommand) error {
	return f.pushCommands(ctx, cmds)
}

func TestExecuteReplicateRelaysUpdatesAndDeletesSeparately(t *testing.T) {
	mainRef := plumbing.NewBranchReferenceName("main")
	oldRef := plumbing.NewBranchReferenceName("old")
	oldHash := plumbing.NewHash("1111111111111111111111111111111111111111")
	newHash := plumbing.NewHash("2222222222222222222222222222222222222222")

	var gotDesired map[plumbing.ReferenceName]gitproto.DesiredRef
	var gotHaves []plumbing.Hash
	var pushed []gitproto.PushCommand
	var deleted []gitproto.PushCommand

	result, err := Execute(context.Background(), Params{
		SourceService: fakeSourceService{
			fetchPack: func(_ context.Context, _ gitproto.Conn, desired map[plumbing.ReferenceName]gitproto.DesiredRef, haves []plumbing.Hash) (io.ReadCloser, error) {
				gotDesired = desired
				gotHaves = haves
				return io.NopCloser(bytes.NewReader([]byte("PACK"))), nil
			},
		},
		TargetPusher: fakeTargetPusher{
			pushPack: func(_ context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error {
				defer pack.Close()
				pushed = append([]gitproto.PushCommand(nil), cmds...)
				return nil
			},
			pushCommands: func(_ context.Context, cmds []gitproto.PushCommand) error {
				deleted = append([]gitproto.PushCommand(nil), cmds...)
				return nil
			},
		},
		DesiredRefs: map[plumbing.ReferenceName]planner.DesiredRef{
			mainRef: {
				SourceRef:  mainRef,
				TargetRef:  mainRef,
				SourceHash: newHash,
				Kind:       planner.RefKindBranch,
			},
		},
		TargetRefs: map[plumbing.ReferenceName]plumbing.Hash{
			mainRef: oldHash,
			oldRef:  oldHash,
		},
		PushPlans: []planner.BranchPlan{
			{
				SourceRef:  mainRef,
				TargetRef:  mainRef,
				SourceHash: newHash,
				TargetHash: oldHash,
				Kind:       planner.RefKindBranch,
				Action:     planner.ActionUpdate,
			},
			{
				TargetRef:  oldRef,
				TargetHash: oldHash,
				Kind:       planner.RefKindBranch,
				Action:     planner.ActionDelete,
			},
		},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !result.Relay || result.RelayMode != "replicate" || result.RelayReason != "replicate-overwrite-relay" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(gotDesired) != 1 || gotDesired[mainRef].SourceHash != newHash {
		t.Fatalf("unexpected desired refs: %+v", gotDesired)
	}
	if !slices.Contains(gotHaves, oldHash) {
		t.Fatalf("expected target ref haves, got %+v", gotHaves)
	}
	if len(pushed) != 1 || pushed[0].Name != mainRef || pushed[0].New != newHash {
		t.Fatalf("unexpected pack push commands: %+v", pushed)
	}
	if len(deleted) != 1 || !deleted[0].Delete || deleted[0].Name != oldRef {
		t.Fatalf("unexpected delete commands: %+v", deleted)
	}
}

func TestExecuteReplicateDeletesBeforeUpdates(t *testing.T) {
	t.Parallel()

	parentRef := plumbing.NewBranchReferenceName("x")
	childRef := plumbing.NewBranchReferenceName("x/y")
	oldHash := plumbing.NewHash("1111111111111111111111111111111111111111")
	newHash := plumbing.NewHash("2222222222222222222222222222222222222222")

	var calls []string
	_, err := Execute(t.Context(), Params{
		SourceService: fakeSourceService{
			fetchPack: func(context.Context, gitproto.Conn, map[plumbing.ReferenceName]gitproto.DesiredRef, []plumbing.Hash) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader([]byte("PACK"))), nil
			},
		},
		TargetPusher: fakeTargetPusher{
			pushPack: func(_ context.Context, _ []gitproto.PushCommand, pack io.ReadCloser) error {
				defer pack.Close()
				calls = append(calls, "pack")
				return nil
			},
			pushCommands: func(context.Context, []gitproto.PushCommand) error {
				calls = append(calls, "delete")
				return nil
			},
		},
		DesiredRefs: map[plumbing.ReferenceName]planner.DesiredRef{
			parentRef: {SourceRef: parentRef, TargetRef: parentRef, SourceHash: newHash, Kind: planner.RefKindBranch},
		},
		TargetRefs: map[plumbing.ReferenceName]plumbing.Hash{childRef: oldHash},
		PushPlans: []planner.BranchPlan{
			{SourceRef: parentRef, TargetRef: parentRef, SourceHash: newHash, Kind: planner.RefKindBranch, Action: planner.ActionCreate},
			{TargetRef: childRef, TargetHash: oldHash, Kind: planner.RefKindBranch, Action: planner.ActionDelete},
		},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !slices.Equal(calls, []string{"delete", "pack"}) {
		t.Fatalf("push order = %v, want deletes before the pack so a create cannot collide with a ref the same sync removes", calls)
	}
}

func TestExecuteReplicatePushesUpdatesPastRefusedDeletes(t *testing.T) {
	t.Parallel()

	trunkRef := plumbing.NewBranchReferenceName("trunk")
	mainRef := plumbing.NewBranchReferenceName("main")
	oldHash := plumbing.NewHash("1111111111111111111111111111111111111111")
	newHash := plumbing.NewHash("2222222222222222222222222222222222222222")
	refused := &gitproto.RefRejectedError{Ref: mainRef.String(), Reason: "deletion of the current branch prohibited"}
	transport := errors.New("target receive-pack: connection reset")

	tests := []struct {
		name       string
		deleteErr  error
		wantPack   bool
		wantReject bool
		wantRelay  bool
	}{
		{name: "refused delete", deleteErr: fmt.Errorf("report-status: %w", refused), wantPack: true, wantReject: true, wantRelay: true},
		{name: "transport failure", deleteErr: transport, wantPack: false, wantReject: false, wantRelay: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var packed bool
			result, err := Execute(t.Context(), Params{
				SourceService: fakeSourceService{
					fetchPack: func(context.Context, gitproto.Conn, map[plumbing.ReferenceName]gitproto.DesiredRef, []plumbing.Hash) (io.ReadCloser, error) {
						return io.NopCloser(bytes.NewReader([]byte("PACK"))), nil
					},
				},
				TargetPusher: fakeTargetPusher{
					pushPack: func(_ context.Context, _ []gitproto.PushCommand, pack io.ReadCloser) error {
						defer pack.Close()
						packed = true
						return nil
					},
					pushCommands: func(context.Context, []gitproto.PushCommand) error {
						return tt.deleteErr
					},
				},
				DesiredRefs: map[plumbing.ReferenceName]planner.DesiredRef{
					trunkRef: {SourceRef: trunkRef, TargetRef: trunkRef, SourceHash: newHash, Kind: planner.RefKindBranch},
				},
				TargetRefs: map[plumbing.ReferenceName]plumbing.Hash{mainRef: oldHash},
				PushPlans: []planner.BranchPlan{
					{TargetRef: mainRef, TargetHash: oldHash, Kind: planner.RefKindBranch, Action: planner.ActionDelete},
					{SourceRef: trunkRef, TargetRef: trunkRef, SourceHash: newHash, Kind: planner.RefKindBranch, Action: planner.ActionCreate},
				},
			})

			if err == nil {
				t.Fatal("Execute() error = nil, want the delete failure")
			}
			if packed != tt.wantPack {
				t.Fatalf("pack pushed = %v, want %v", packed, tt.wantPack)
			}
			var rejected *gitproto.RefRejectedError
			if got := errors.As(err, &rejected); got != tt.wantReject {
				t.Fatalf("errors.As(RefRejectedError) = %v, want %v (err = %v)", got, tt.wantReject, err)
			}
			if result.Relay != tt.wantRelay {
				t.Fatalf("result = %+v, want Relay %v", result, tt.wantRelay)
			}
		})
	}
}

// The updated ref's old tip goes first even when hundreds of refs sort ahead
// of it, so the cap on haves never drops the base of its new history.
func TestExecuteReplicateOffersUpdatedRefFirst(t *testing.T) {
	t.Parallel()
	ckpt := plumbing.NewBranchReferenceName("entire/checkpoints/v1")
	oldHash := plumbing.NewHash("1111111111111111111111111111111111111111")
	newHash := plumbing.NewHash("2222222222222222222222222222222222222222")
	targetRefs := map[plumbing.ReferenceName]plumbing.Hash{ckpt: oldHash}
	for i := range 300 {
		targetRefs[plumbing.NewBranchReferenceName(fmt.Sprintf("a/%03d", i))] = plumbing.NewHash(fmt.Sprintf("%040x", i+16))
	}

	var gotHaves []plumbing.Hash
	_, err := Execute(context.Background(), Params{
		SourceService: fakeSourceService{
			fetchPack: func(_ context.Context, _ gitproto.Conn, _ map[plumbing.ReferenceName]gitproto.DesiredRef, haves []plumbing.Hash) (io.ReadCloser, error) {
				gotHaves = haves
				return io.NopCloser(bytes.NewReader([]byte("PACK"))), nil
			},
		},
		TargetPusher: fakeTargetPusher{
			pushPack: func(_ context.Context, _ []gitproto.PushCommand, pack io.ReadCloser) error {
				return pack.Close()
			},
		},
		DesiredRefs: map[plumbing.ReferenceName]planner.DesiredRef{
			ckpt: {SourceRef: ckpt, TargetRef: ckpt, SourceHash: newHash, Kind: planner.RefKindBranch},
		},
		TargetRefs: targetRefs,
		PushPlans: []planner.BranchPlan{{
			SourceRef: ckpt, TargetRef: ckpt, SourceHash: newHash, TargetHash: oldHash,
			Kind: planner.RefKindBranch, Action: planner.ActionUpdate,
		}},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(gotHaves) == 0 || gotHaves[0] != oldHash {
		t.Fatalf("first have = %v, want %s", gotHaves[:min(len(gotHaves), 1)], oldHash)
	}
}

// More refs change than a capped fetch offers haves. Without a cap they go in
// one fetch and one push. With one they go in groups, and each fetch offers
// the old value of every ref it wants, so no ref resends a history the
// target holds.
func TestExecuteReplicateGroupsUpdatesPastHaveCap(t *testing.T) {
	t.Parallel()
	const refs = gitproto.RecommendedMaxHaves + 44
	desired := make(map[plumbing.ReferenceName]planner.DesiredRef, refs)
	targetRefs := make(map[plumbing.ReferenceName]plumbing.Hash, refs)
	plans := make([]planner.BranchPlan, 0, refs)
	for i := range refs {
		ref := plumbing.ReferenceName(fmt.Sprintf("refs/entire/checkpoints/%04d", i))
		oldHash := plumbing.NewHash(fmt.Sprintf("1%039x", i))
		newHash := plumbing.NewHash(fmt.Sprintf("2%039x", i))
		desired[ref] = planner.DesiredRef{SourceRef: ref, TargetRef: ref, SourceHash: newHash, Kind: planner.RefKindOther}
		targetRefs[ref] = oldHash
		plans = append(plans, planner.BranchPlan{
			SourceRef: ref, TargetRef: ref, SourceHash: newHash, TargetHash: oldHash,
			Kind: planner.RefKindOther, Action: planner.ActionUpdate,
		})
	}

	tests := []struct {
		name       string
		maxHaves   int
		wantGroups bool
	}{
		{name: "no cap"},
		{name: "capped", maxHaves: gitproto.RecommendedMaxHaves, wantGroups: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var fetches int
			pushed := map[plumbing.ReferenceName]int{}
			var wanted []map[plumbing.ReferenceName]gitproto.DesiredRef
			_, err := Execute(context.Background(), Params{
				SourceService: fakeSourceService{
					fetchPack: func(_ context.Context, _ gitproto.Conn, want map[plumbing.ReferenceName]gitproto.DesiredRef, haves []plumbing.Hash) (io.ReadCloser, error) {
						fetches++
						wanted = append(wanted, want)
						offered := gitproto.LimitHaves(haves, tt.maxHaves)
						for ref := range want {
							if !slices.Contains(offered, targetRefs[ref]) {
								t.Errorf("fetch %d wants %s without offering its old value", fetches, ref)
							}
						}
						return io.NopCloser(bytes.NewReader([]byte("PACK"))), nil
					},
				},
				TargetPusher: fakeTargetPusher{
					pushPack: func(_ context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error {
						if len(cmds) != len(wanted[len(wanted)-1]) {
							t.Errorf("push %d carries %d refs, its fetch wanted %d", fetches, len(cmds), len(wanted[len(wanted)-1]))
						}
						for _, cmd := range cmds {
							pushed[cmd.Name]++
						}
						return pack.Close()
					},
				},
				DesiredRefs: desired,
				TargetRefs:  targetRefs,
				PushPlans:   plans,
				MaxHaves:    tt.maxHaves,
			})
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if grouped := fetches > 1; grouped != tt.wantGroups {
				t.Fatalf("fetches = %d, want groups: %t", fetches, tt.wantGroups)
			}
			if len(pushed) != refs {
				t.Fatalf("pushed %d refs, want %d", len(pushed), refs)
			}
			for ref, n := range pushed {
				if n != 1 {
					t.Errorf("%s pushed %d times, want once", ref, n)
				}
			}
		})
	}
}

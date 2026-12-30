package incremental

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"

	"entire.io/entire/git-sync/internal/convert"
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
	pushPack func(context.Context, []gitproto.PushCommand, io.ReadCloser) error
}

func (f fakeTargetPusher) PushPack(ctx context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error {
	return f.pushPack(ctx, cmds, pack)
}

type trackingReadCloser struct {
	io.Reader

	closed bool
}

func (r *trackingReadCloser) Close() error {
	r.closed = true
	return nil
}

type interruptedReadCloser struct {
	first  []byte
	err    error
	stage  int
	closed bool
}

func (r *interruptedReadCloser) Read(p []byte) (int, error) {
	switch r.stage {
	case 0:
		r.stage = 1
		return copy(p, r.first), nil
	default:
		return 0, r.err
	}
}

func (r *interruptedReadCloser) Close() error {
	r.closed = true
	return nil
}

const testReasonFastForward = "fast-forward"

func TestExecuteIncrementalRelayUsesTargetRefsAsHaves(t *testing.T) {
	mainRef := plumbing.NewBranchReferenceName("main")
	oldHash := plumbing.NewHash("1111111111111111111111111111111111111111")
	newHash := plumbing.NewHash("2222222222222222222222222222222222222222")

	var gotDesired map[plumbing.ReferenceName]gitproto.DesiredRef
	var gotHaves []plumbing.Hash
	var pushed []gitproto.PushCommand

	params := Params{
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
		},
		DesiredRefs: map[plumbing.ReferenceName]planner.DesiredRef{
			mainRef: {
				SourceRef:  mainRef,
				TargetRef:  mainRef,
				SourceHash: newHash,
				Kind:       planner.RefKindBranch,
			},
		},
		TargetRefs: map[plumbing.ReferenceName]plumbing.Hash{mainRef: oldHash},
		PushPlans: []planner.BranchPlan{{
			SourceRef:  mainRef,
			TargetRef:  mainRef,
			SourceHash: newHash,
			TargetHash: oldHash,
			Kind:       planner.RefKindBranch,
			Action:     planner.ActionUpdate,
		}},
		CanRelay: func(force, prune, dryRun bool, plans []planner.BranchPlan) (bool, string) {
			if force || prune || dryRun || len(plans) != 1 {
				t.Fatalf("unexpected relay inputs: force=%v prune=%v dryRun=%v plans=%d", force, prune, dryRun, len(plans))
			}
			return true, testReasonFastForward
		},
	}
	result, err := Execute(context.Background(), params, planner.PlanConfig{})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !result.Relay || result.RelayMode != "incremental" || result.RelayReason != testReasonFastForward {
		t.Fatalf("unexpected result: %+v", result)
	}
	if gotDesired[mainRef].SourceHash != newHash {
		t.Fatalf("desired source hash = %s, want %s", gotDesired[mainRef].SourceHash, newHash)
	}
	if len(gotHaves) != 1 || gotHaves[0] != oldHash {
		t.Fatalf("haves = %v, want [%s]", gotHaves, oldHash)
	}
	if len(pushed) != 1 || pushed[0].Name != mainRef || pushed[0].New != newHash || pushed[0].Old != oldHash {
		t.Fatalf("unexpected pushed commands: %+v", pushed)
	}
}

func TestExecuteFullTagCreateRelayOmitsHaves(t *testing.T) {
	tagRef := plumbing.NewTagReferenceName("v1.0.0")
	tagHash := plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	var gotHaves []plumbing.Hash

	params := Params{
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
			tagRef: {
				SourceRef:  tagRef,
				TargetRef:  tagRef,
				SourceHash: tagHash,
				Kind:       planner.RefKindTag,
			},
		},
		PushPlans: []planner.BranchPlan{{
			SourceRef:  tagRef,
			TargetRef:  tagRef,
			SourceHash: tagHash,
			Kind:       planner.RefKindTag,
			Action:     planner.ActionCreate,
		}},
		CanRelay: func(bool, bool, bool, []planner.BranchPlan) (bool, string) {
			return false, ""
		},
		CanTagRelay: func(plans []planner.BranchPlan) (bool, string) {
			if len(plans) != 1 || plans[0].TargetRef != tagRef {
				t.Fatalf("unexpected tag relay plans: %+v", plans)
			}
			return true, "full-tag-create"
		},
	}
	result, err := Execute(context.Background(), params, planner.PlanConfig{})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !result.Relay || result.RelayReason != "full-tag-create" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if gotHaves != nil {
		t.Fatalf("expected nil haves for full tag create relay, got %v", gotHaves)
	}
}

func TestExecuteIncrementalRelayClosesPackOnPushError(t *testing.T) {
	mainRef := plumbing.NewBranchReferenceName("main")
	oldHash := plumbing.NewHash("1111111111111111111111111111111111111111")
	newHash := plumbing.NewHash("2222222222222222222222222222222222222222")
	pack := &trackingReadCloser{Reader: bytes.NewReader([]byte("PACK"))}

	_, err := Execute(context.Background(), Params{
		SourceService: fakeSourceService{
			fetchPack: func(_ context.Context, _ gitproto.Conn, _ map[plumbing.ReferenceName]gitproto.DesiredRef, _ []plumbing.Hash) (io.ReadCloser, error) {
				return pack, nil
			},
		},
		TargetPusher: fakeTargetPusher{
			pushPack: func(_ context.Context, _ []gitproto.PushCommand, pack io.ReadCloser) error {
				_ = pack.Close()
				return errors.New("boom")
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
		TargetRefs: map[plumbing.ReferenceName]plumbing.Hash{mainRef: oldHash},
		PushPlans: []planner.BranchPlan{{
			SourceRef:  mainRef,
			TargetRef:  mainRef,
			SourceHash: newHash,
			TargetHash: oldHash,
			Kind:       planner.RefKindBranch,
			Action:     planner.ActionUpdate,
		}},
		CanRelay: func(bool, bool, bool, []planner.BranchPlan) (bool, string) {
			return true, testReasonFastForward
		},
	}, planner.PlanConfig{})
	if err == nil || err.Error() != "push target refs: boom" {
		t.Fatalf("unexpected error: %v", err)
	}
	if !pack.closed {
		t.Fatal("expected pack to be closed on push error")
	}
}

func TestExecuteIncrementalRelayClosesPackOnReadInterruption(t *testing.T) {
	mainRef := plumbing.NewBranchReferenceName("main")
	oldHash := plumbing.NewHash("1111111111111111111111111111111111111111")
	newHash := plumbing.NewHash("2222222222222222222222222222222222222222")
	pack := &interruptedReadCloser{first: []byte("PACK"), err: io.ErrUnexpectedEOF}

	_, err := Execute(context.Background(), Params{
		SourceService: fakeSourceService{
			fetchPack: func(_ context.Context, _ gitproto.Conn, _ map[plumbing.ReferenceName]gitproto.DesiredRef, _ []plumbing.Hash) (io.ReadCloser, error) {
				return pack, nil
			},
		},
		TargetPusher: fakeTargetPusher{
			pushPack: func(_ context.Context, _ []gitproto.PushCommand, pack io.ReadCloser) error {
				_, err := io.Copy(io.Discard, pack)
				return err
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
		TargetRefs: map[plumbing.ReferenceName]plumbing.Hash{mainRef: oldHash},
		PushPlans: []planner.BranchPlan{{
			SourceRef:  mainRef,
			TargetRef:  mainRef,
			SourceHash: newHash,
			TargetHash: oldHash,
			Kind:       planner.RefKindBranch,
			Action:     planner.ActionUpdate,
		}},
		CanRelay: func(bool, bool, bool, []planner.BranchPlan) (bool, string) {
			return true, testReasonFastForward
		},
	}, planner.PlanConfig{})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected interrupted read error, got %v", err)
	}
	if !pack.closed {
		t.Fatal("expected pack to be closed after read interruption")
	}
}

func TestToGP(t *testing.T) {
	hash1 := plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	hash2 := plumbing.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")

	tests := []struct {
		name      string
		desired   map[plumbing.ReferenceName]planner.DesiredRef
		wantIsTag map[plumbing.ReferenceName]bool
	}{
		{
			name: "branch ref sets IsTag false",
			desired: map[plumbing.ReferenceName]planner.DesiredRef{
				plumbing.NewBranchReferenceName("main"): {
					Kind:       planner.RefKindBranch,
					SourceRef:  plumbing.NewBranchReferenceName("main"),
					TargetRef:  plumbing.NewBranchReferenceName("main"),
					SourceHash: hash1,
				},
			},
			wantIsTag: map[plumbing.ReferenceName]bool{
				plumbing.NewBranchReferenceName("main"): false,
			},
		},
		{
			name: "tag ref sets IsTag true",
			desired: map[plumbing.ReferenceName]planner.DesiredRef{
				plumbing.NewTagReferenceName("v1.0"): {
					Kind:       planner.RefKindTag,
					SourceRef:  plumbing.NewTagReferenceName("v1.0"),
					TargetRef:  plumbing.NewTagReferenceName("v1.0"),
					SourceHash: hash2,
				},
			},
			wantIsTag: map[plumbing.ReferenceName]bool{
				plumbing.NewTagReferenceName("v1.0"): true,
			},
		},
		{
			name: "mixed branch and tag",
			desired: map[plumbing.ReferenceName]planner.DesiredRef{
				plumbing.NewBranchReferenceName("dev"): {
					Kind:       planner.RefKindBranch,
					SourceRef:  plumbing.NewBranchReferenceName("dev"),
					TargetRef:  plumbing.NewBranchReferenceName("dev"),
					SourceHash: hash1,
				},
				plumbing.NewTagReferenceName("v2.0"): {
					Kind:       planner.RefKindTag,
					SourceRef:  plumbing.NewTagReferenceName("v2.0"),
					TargetRef:  plumbing.NewTagReferenceName("v2.0"),
					SourceHash: hash2,
				},
			},
			wantIsTag: map[plumbing.ReferenceName]bool{
				plumbing.NewBranchReferenceName("dev"): false,
				plumbing.NewTagReferenceName("v2.0"):   true,
			},
		},
		{
			name:      "empty input",
			desired:   map[plumbing.ReferenceName]planner.DesiredRef{},
			wantIsTag: map[plumbing.ReferenceName]bool{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := convert.DesiredRefs(tt.desired)
			if len(got) != len(tt.desired) {
				t.Fatalf("expected %d results, got %d", len(tt.desired), len(got))
			}
			for ref, wantTag := range tt.wantIsTag {
				gp, ok := got[ref]
				if !ok {
					t.Errorf("missing ref %s in output", ref)
					continue
				}
				if gp.IsTag != wantTag {
					t.Errorf("ref %s: IsTag = %v, want %v", ref, gp.IsTag, wantTag)
				}
				src := tt.desired[ref]
				if gp.SourceRef != src.SourceRef {
					t.Errorf("ref %s: SourceRef = %s, want %s", ref, gp.SourceRef, src.SourceRef)
				}
				if gp.TargetRef != src.TargetRef {
					t.Errorf("ref %s: TargetRef = %s, want %s", ref, gp.TargetRef, src.TargetRef)
				}
				if gp.SourceHash != src.SourceHash {
					t.Errorf("ref %s: SourceHash = %s, want %s", ref, gp.SourceHash, src.SourceHash)
				}
			}
		})
	}
}

// The updated ref's old tip goes first even when hundreds of refs sort ahead
// of it, so the cap on haves never drops the base of its new history.
func TestExecuteIncrementalOffersUpdatedRefFirst(t *testing.T) {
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
		CanRelay: func(bool, bool, bool, []planner.BranchPlan) (bool, string) {
			return true, testReasonFastForward
		},
	}, planner.PlanConfig{})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(gotHaves) == 0 || gotHaves[0] != oldHash {
		t.Fatalf("first have = %v, want %s", gotHaves[:min(len(gotHaves), 1)], oldHash)
	}
}

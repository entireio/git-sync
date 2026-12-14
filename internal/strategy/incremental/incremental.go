// Package incremental implements the incremental relay strategy for git-sync.
// This fast-path streams a pack from source directly to target when all updates
// are fast-forward branch updates or new tag creates.
package incremental

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/go-git/go-git/v6/plumbing"

	"entire.io/entire/git-sync/internal/convert"
	"entire.io/entire/git-sync/internal/gitproto"
	"entire.io/entire/git-sync/internal/planner"
)

// Params holds the inputs for an incremental relay execution.
type Params struct {
	SourceConn    gitproto.Conn
	SourceService interface {
		FetchPack(ctx context.Context, conn gitproto.Conn, desired map[plumbing.ReferenceName]gitproto.DesiredRef, haves []plumbing.Hash) (io.ReadCloser, error)
	}
	TargetPusher interface {
		PushPack(ctx context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error
	}
	DesiredRefs map[plumbing.ReferenceName]planner.DesiredRef
	// SourceHeadTarget is the source ref that HEAD points to, when advertised.
	SourceHeadTarget plumbing.ReferenceName
	TargetRefs       map[plumbing.ReferenceName]plumbing.Hash
	PushPlans        []planner.BranchPlan
	MaxPackBytes     int64
	Verbose          bool
	ForceBlind       bool
	CanRelay         func(bool, bool, bool, []planner.BranchPlan) (bool, string)
	CanTagRelay      func([]planner.BranchPlan) (bool, string)
}

// Result holds the outcome of an incremental relay.
type Result struct {
	Relay       bool
	RelayMode   string
	RelayReason string
}

// Execute attempts the incremental relay strategy. Returns (result, nil) on
// success, or (zero, nil) if the strategy is not applicable. Errors indicate
// a relay was attempted but failed.
func Execute(ctx context.Context, p Params, cfg planner.PlanConfig) (Result, error) {
	canRelay := p.CanRelay
	if canRelay == nil {
		return Result{}, errors.New("incremental strategy requires CanRelay")
	}
	if p.TargetPusher == nil {
		return Result{}, errors.New("incremental strategy requires TargetPusher")
	}
	cmds := convert.PlansToPushCommands(p.PushPlans, p.ForceBlind)
	if ok, reason := canRelay(cfg.Force, cfg.Prune, false, p.PushPlans); ok {
		desired := convert.DesiredRefsForPlans(p.DesiredRefs, p.PushPlans)
		packReader, err := p.SourceService.FetchPack(ctx, p.SourceConn, desired, planner.OrderedHaves(p.TargetRefs, planner.PlannedHaveRefs(p.PushPlans), planner.DefaultBranchTargetRef(p.DesiredRefs, p.SourceHeadTarget)))
		if err != nil {
			return Result{}, fmt.Errorf("fetch source pack: %w", err)
		}
		packReader = gitproto.LimitPackReader(packReader, p.MaxPackBytes)
		packReader = gitproto.CloseOnce(packReader)
		if err := p.TargetPusher.PushPack(ctx, cmds, packReader); err != nil {
			_ = packReader.Close()
			return Result{}, fmt.Errorf("push target refs: %w", err)
		}
		_ = packReader.Close()
		return Result{Relay: true, RelayMode: "incremental", RelayReason: reason}, nil
	}

	if p.CanTagRelay == nil {
		return Result{}, errors.New("incremental strategy requires CanTagRelay")
	}
	if ok, reason := p.CanTagRelay(p.PushPlans); ok {
		desired := convert.DesiredRefsForPlans(p.DesiredRefs, p.PushPlans)
		packReader, err := p.SourceService.FetchPack(ctx, p.SourceConn, desired, nil)
		if err != nil {
			return Result{}, fmt.Errorf("fetch source tag pack: %w", err)
		}
		packReader = gitproto.LimitPackReader(packReader, p.MaxPackBytes)
		packReader = gitproto.CloseOnce(packReader)
		if err := p.TargetPusher.PushPack(ctx, cmds, packReader); err != nil {
			_ = packReader.Close()
			return Result{}, fmt.Errorf("push target refs: %w", err)
		}
		_ = packReader.Close()
		return Result{Relay: true, RelayMode: "incremental", RelayReason: reason}, nil
	}

	return Result{}, nil
}

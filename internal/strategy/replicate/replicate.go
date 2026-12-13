// Package replicate implements relay-only source-authoritative replication.
package replicate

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

// Params holds the inputs for a replication relay execution.
type Params struct {
	SourceConn    gitproto.Conn
	SourceService interface {
		FetchPack(ctx context.Context, conn gitproto.Conn, desired map[plumbing.ReferenceName]gitproto.DesiredRef, haves []plumbing.Hash) (io.ReadCloser, error)
	}
	TargetPusher interface {
		PushPack(ctx context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error
		PushCommands(ctx context.Context, cmds []gitproto.PushCommand) error
	}
	DesiredRefs map[plumbing.ReferenceName]planner.DesiredRef
	TargetRefs  map[plumbing.ReferenceName]plumbing.Hash
	// SourceHeadTarget is the source ref that HEAD points to, when advertised.
	SourceHeadTarget plumbing.ReferenceName
	PushPlans        []planner.BranchPlan
	MaxPackBytes     int64
}

// Result holds the outcome of a replication relay.
type Result struct {
	Relay       bool
	RelayMode   string
	RelayReason string
}

// Execute runs relay-only replication. Deletes are sent first as ref-only
// commands, then create/update refs are pushed via pack relay. Deleting first
// lets the source replace a branch X/y with X (or the reverse) on targets that
// refuse a create colliding with a ref that still exists.
//
// A delete the target refuses does not stop the creates and updates, and both
// errors are returned. When the pack lands despite such a refusal, the relay
// Result is returned alongside the error. Any other delete failure stops the sync before the pack
// is sent. If the pack push fails after the deletes landed, the deleted refs
// are already gone from the target until the next sync converges.
func Execute(ctx context.Context, p Params) (Result, error) {
	if p.TargetPusher == nil {
		return Result{}, errors.New("replicate strategy requires TargetPusher")
	}

	updatePlans := make([]planner.BranchPlan, 0, len(p.PushPlans))
	deletePlans := make([]planner.BranchPlan, 0, len(p.PushPlans))
	for _, plan := range p.PushPlans {
		switch plan.Action {
		case planner.ActionCreate, planner.ActionUpdate:
			updatePlans = append(updatePlans, plan)
		case planner.ActionDelete:
			deletePlans = append(deletePlans, plan)
		case planner.ActionSkip, planner.ActionBlock, planner.ActionWarn:
			// not applicable: replicate runs before any rejection downgrade,
			// and skip/block plans never reach the executor.
		}
	}

	var deleteErr error
	if len(deletePlans) > 0 {
		if err := p.TargetPusher.PushCommands(ctx, convert.PlansToPushCommands(deletePlans, false)); err != nil {
			deleteErr = fmt.Errorf("delete target refs: %w", err)
			if !gitproto.IsRefRejection(err) {
				return Result{}, deleteErr
			}
		}
	}

	if err := pushUpdates(ctx, p, updatePlans); err != nil {
		return Result{}, errors.Join(deleteErr, err)
	}
	return Result{Relay: true, RelayMode: "replicate", RelayReason: "replicate-overwrite-relay"}, deleteErr
}

// pushUpdates relays the source pack for the create and update plans.
func pushUpdates(ctx context.Context, p Params, updatePlans []planner.BranchPlan) error {
	if len(updatePlans) == 0 {
		return nil
	}
	desired := convert.DesiredRefsForPlans(p.DesiredRefs, updatePlans)
	packReader, err := p.SourceService.FetchPack(ctx, p.SourceConn, desired, planner.OrderedHaves(p.TargetRefs, planner.PlannedHaveRefs(updatePlans), planner.DefaultBranchTargetRef(p.DesiredRefs, p.SourceHeadTarget)))
	if err != nil {
		return fmt.Errorf("fetch source pack: %w", err)
	}
	packReader = gitproto.LimitPackReader(packReader, p.MaxPackBytes)
	packReader = gitproto.CloseOnce(packReader)
	defer packReader.Close()
	if err := p.TargetPusher.PushPack(ctx, convert.PlansToPushCommands(updatePlans, false), packReader); err != nil {
		return fmt.Errorf("push target refs: %w", err)
	}
	return nil
}

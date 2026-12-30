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
	// MaxHaves is the cap SourceService puts on the haves of a fetch, or
	// zero when it offers them all.
	MaxHaves int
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

// pushUpdates relays the source pack for the create and update plans, in one
// fetch and one push unless the haves are capped.
//
// With a cap (Params.MaxHaves), more refs can change than one fetch can offer
// the old values of. The plans are then relayed in groups, each its own
// fetch and push. Half the cap goes to the old values of the refs a group
// updates. The rest stays free for the default branch and the other tips,
// which the creates in the same fetch build on. A group that fails stops the
// rest, and the groups before it stay on the target.
//
// A later group does not offer what an earlier one pushed. The push may have
// refused some of its refs, and a have the target lacks would leave the pack
// short of objects.
func pushUpdates(ctx context.Context, p Params, updatePlans []planner.BranchPlan) error {
	if len(updatePlans) == 0 {
		return nil
	}
	groups := [][]planner.BranchPlan{updatePlans}
	if p.MaxHaves > 0 {
		groups = planner.HaveGroups(updatePlans, p.TargetRefs, p.MaxHaves/2)
	}
	for i, group := range groups {
		if err := pushGroup(ctx, p, group); err != nil {
			if len(groups) > 1 {
				return fmt.Errorf("relay group %d of %d: %w", i+1, len(groups), err)
			}
			return err
		}
	}
	return nil
}

func pushGroup(ctx context.Context, p Params, plans []planner.BranchPlan) error {
	desired := convert.DesiredRefsForPlans(p.DesiredRefs, plans)
	packReader, err := p.SourceService.FetchPack(ctx, p.SourceConn, desired, planner.OrderedHaves(p.TargetRefs, planner.PlannedHaveRefs(plans), planner.DefaultBranchTargetRef(p.DesiredRefs, p.SourceHeadTarget)))
	if err != nil {
		return fmt.Errorf("fetch source pack: %w", err)
	}
	packReader = gitproto.LimitPackReader(packReader, p.MaxPackBytes)
	packReader = gitproto.CloseOnce(packReader)
	defer packReader.Close()
	if err := p.TargetPusher.PushPack(ctx, convert.PlansToPushCommands(plans, false), packReader); err != nil {
		return fmt.Errorf("push target refs: %w", err)
	}
	return nil
}

package planner

import (
	"github.com/go-git/go-git/v6/plumbing"
)

// RelayTargetPolicy captures only the target-side facts that affect planner
// relay eligibility decisions.
type RelayTargetPolicy struct {
	CapabilitiesKnown bool
	NoThin            bool
}

// ThinPackAllowed reports whether a pack relayed to the target may be thin:
// the target's receive-pack advertisement is known and lacks "no-thin".
// A thin pack's deltas may use as bases only objects reachable from the
// haves of the source fetch, which are refs and checkpoints the target
// already holds, and git's receive-pack completes it from the target's
// objects. A target that advertises "no-thin", such as go-git's
// receive-pack, or whose capabilities are unknown, keeps getting a
// self-contained pack.
func ThinPackAllowed(target RelayTargetPolicy) bool {
	return target.CapabilitiesKnown && !target.NoThin
}

// SupportsReplicateRelay checks target-side capabilities required by
// replication mode before looking at planned ref actions.
//
// Replicate tolerates targets that advertise "no-thin": the source fetch
// asks for a thin pack only where ThinPackAllowed says the target accepts
// one, so a no-thin receive-pack always gets a self-contained pack.
func SupportsReplicateRelay(target RelayTargetPolicy) (bool, string) {
	if !target.CapabilitiesKnown {
		return false, "replicate-missing-target-capabilities"
	}
	if target.NoThin {
		return true, "replicate-target-capable-no-thin"
	}
	return true, "replicate-target-capable"
}

// ReasonEmptyTargetManagedRefs labels a bootstrap selected because no desired
// target ref exists yet; ReasonBootstrapResumeMarker labels one selected
// because a batched-bootstrap resume marker survived on the target (the
// bootstrap will resume from it rather than start fresh);
// ReasonReplicatePackRejected labels a batched bootstrap of the missing refs
// after the target refused replicate's single pack.
const (
	ReasonEmptyTargetManagedRefs = "empty-target-managed-refs"
	ReasonBootstrapResumeMarker  = "bootstrap-resume-marker"
	ReasonReplicateBatch         = "replicate-batch"
	ReasonReplicatePackRejected  = "replicate-pack-rejected"
)

// CanBootstrapRelay checks whether all desired target refs are absent on the target,
// making a bootstrap relay possible.
func CanBootstrapRelay(
	force, prune bool,
	desired map[plumbing.ReferenceName]DesiredRef,
	targetRefs map[plumbing.ReferenceName]plumbing.Hash,
) (bool, string) {
	if force || prune {
		return false, "bootstrap-disabled-by-force-or-prune"
	}
	if len(desired) == 0 {
		return false, "bootstrap-no-managed-refs"
	}
	for targetRef := range desired {
		if !targetRefs[targetRef].IsZero() {
			return false, "bootstrap-target-ref-exists"
		}
	}
	return true, ReasonEmptyTargetManagedRefs
}

// reasonIncrementalEligible is returned when all plans satisfy the incremental
// relay eligibility rules — branch FF updates, branch creates, or tag creates.
const reasonIncrementalEligible = "fast-forward-branch-or-tag-create"

// CanIncrementalRelay checks whether all plans are eligible for the incremental
// relay fast-path. Eligible plan shapes:
//   - Branch fast-forward update (TargetHash is parent of SourceHash).
//   - Branch create (target has no such ref yet). The relay still passes
//     all target refs as haves, so the source pack covers only objects
//     target doesn't already have via some existing ref. The receive-pack
//     accepts the create command because any pruned objects are reachable
//     from those existing refs.
//   - New tag create.
//
// Incremental tolerates targets that advertise "no-thin" for the same reason
// as replicate (see SupportsReplicateRelay): the source fetch asks for a thin
// pack only where ThinPackAllowed says the target accepts one.
func CanIncrementalRelay(force, prune, dryRun bool, plans []BranchPlan, target RelayTargetPolicy) (bool, string) {
	if force || prune || dryRun {
		return false, "incremental-disabled-by-force-prune-or-dry-run"
	}
	if len(plans) == 0 {
		return false, "incremental-no-plans"
	}
	if !target.CapabilitiesKnown {
		return false, "incremental-missing-target-capabilities"
	}

	for _, plan := range plans {
		switch plan.Kind {
		case RefKindBranch:
			if !plan.SourceRef.IsBranch() || !plan.TargetRef.IsBranch() {
				return false, "incremental-non-branch-mapping"
			}
			switch plan.Action {
			case ActionUpdate:
				if plan.TargetHash.IsZero() {
					return false, "incremental-branch-target-missing"
				}
			case ActionCreate:
				if !plan.TargetHash.IsZero() {
					return false, "incremental-branch-create-target-not-empty"
				}
			case ActionDelete, ActionSkip, ActionBlock, ActionWarn:
				return false, "incremental-branch-action-not-update-or-create"
			}
		case RefKindTag:
			if !plan.SourceRef.IsTag() || !plan.TargetRef.IsTag() {
				return false, "incremental-non-tag-mapping"
			}
			if plan.Action != ActionCreate {
				return false, "incremental-tag-action-not-create"
			}
		case RefKindOther:
			return false, "incremental-unsupported-ref-kind"
		}
	}
	return true, reasonIncrementalEligible
}

// CanFullTagCreateRelay checks whether all plans are tag creates, eligible for
// a full-pack tag relay.
func CanFullTagCreateRelay(plans []BranchPlan) (bool, string) {
	if len(plans) == 0 {
		return false, "incremental-no-plans"
	}
	for _, plan := range plans {
		if plan.Kind != RefKindTag {
			return false, "incremental-tag-relay-non-tag-plan"
		}
		if !plan.SourceRef.IsTag() || !plan.TargetRef.IsTag() {
			return false, "incremental-tag-relay-non-tag-mapping"
		}
		if plan.Action != ActionCreate {
			return false, "incremental-tag-relay-tag-action-not-create"
		}
	}
	return true, "tag-create-full-pack"
}

// RelayFallbackReason returns the reason why relay was not used.
func RelayFallbackReason(force, prune, dryRun bool, plans []BranchPlan, target RelayTargetPolicy) string {
	if ok, reason := CanIncrementalRelay(force, prune, dryRun, plans, target); ok {
		return reason
	}
	_, reason := CanFullTagCreateRelay(plans)
	return reason
}

// CanReplicateRelay checks whether replication mode can execute as a relay-only
// overwrite sync against the target.
func CanReplicateRelay(plans []BranchPlan) (bool, string) {
	for _, plan := range plans {
		switch plan.Kind {
		case RefKindBranch:
			if !plan.SourceRef.IsBranch() || !plan.TargetRef.IsBranch() {
				return false, "replicate-non-branch-mapping"
			}
			if plan.Action != ActionCreate && plan.Action != ActionUpdate {
				return false, "replicate-branch-action-not-create-or-update"
			}
		case RefKindTag:
			if !plan.SourceRef.IsTag() || !plan.TargetRef.IsTag() {
				return false, "replicate-non-tag-mapping"
			}
			if plan.Action != ActionCreate && plan.Action != ActionUpdate {
				return false, "replicate-tag-action-not-create-or-update"
			}
		case RefKindOther:
			// Replicate's contract is overwrite, so the FF concern that keeps
			// other-kind refs out of the sync incremental relay doesn't apply
			// here — a notes/pull ref update is just another ref-update relay.
			if RefKindFromName(plan.SourceRef) != RefKindOther || RefKindFromName(plan.TargetRef) != RefKindOther {
				return false, "replicate-non-other-mapping"
			}
			if plan.Action != ActionCreate && plan.Action != ActionUpdate {
				return false, "replicate-other-action-not-create-or-update"
			}
		default:
			return false, "replicate-unsupported-ref-kind"
		}
	}
	return true, "replicate-overwrite-relay"
}

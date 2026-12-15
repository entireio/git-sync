package planner

import (
	"cmp"
	"slices"

	"github.com/go-git/go-git/v6/plumbing"
)

// FetchHaves returns the target refs whose tips a relay fetch offers the
// source as haves. The source leaves out every object reachable from a have,
// so the default is every target tip.
//
// A ref under one of independentPrefixes carries its own history, sharing
// nothing with any other ref, so an unchanged one cannot shorten a pack the
// run needs and is left out. The one such tip that can help is the old value
// of a ref the run updates: the new history usually builds on it. With no
// prefixes the input map is returned as is.
func FetchHaves(
	targetRefs map[plumbing.ReferenceName]plumbing.Hash,
	plans []BranchPlan,
	independentPrefixes []string,
) map[plumbing.ReferenceName]plumbing.Hash {
	if len(independentPrefixes) == 0 {
		return targetRefs
	}
	updated := make(map[plumbing.ReferenceName]struct{}, len(plans))
	for _, plan := range plans {
		if plan.Action == ActionUpdate {
			updated[plan.TargetRef] = struct{}{}
		}
	}
	haves := make(map[plumbing.ReferenceName]plumbing.Hash, len(targetRefs))
	for name, hash := range targetRefs {
		if hasAnyPrefix(name, independentPrefixes) {
			if _, ok := updated[name]; !ok {
				continue
			}
		}
		haves[name] = hash
	}
	return haves
}

// OrderedHaves returns the hashes of refs as an ordered have list, the ones
// the source most likely shares first. A fetch offers at most a capped
// number of haves from the front, so the order decides which get offered at
// all.
//
// The refs named in first come first, in their order. They are the refs the
// run is about to change, whose current values the new history most likely
// builds on. A ref with a history of its own, such as a checkpoint branch,
// shares nothing with main, so a pack for it is only small when its own old
// tip is offered. Names in first that refs lacks are skipped.
//
// Then comes defaultBranch, the target ref the source's HEAD maps to, as new
// branches most often fork from it. It may be empty. Then come main and
// master, then the other branches, then tags, then every other ref. Within
// each group refs are ordered by name, so the list is the same from run to
// run.
func OrderedHaves(
	refs map[plumbing.ReferenceName]plumbing.Hash,
	first []plumbing.ReferenceName,
	defaultBranch plumbing.ReferenceName,
) []plumbing.Hash {
	placed := make(map[plumbing.ReferenceName]struct{}, len(first))
	haves := make([]plumbing.Hash, 0, len(refs))
	for _, name := range first {
		if _, ok := placed[name]; ok {
			continue
		}
		if hash := refs[name]; !hash.IsZero() {
			placed[name] = struct{}{}
			haves = append(haves, hash)
		}
	}
	names := make([]plumbing.ReferenceName, 0, len(refs)-len(placed))
	for name, hash := range refs {
		if _, ok := placed[name]; !ok && !hash.IsZero() {
			names = append(names, name)
		}
	}
	slices.SortFunc(names, func(a, b plumbing.ReferenceName) int {
		if c := cmp.Compare(haveRank(a, defaultBranch), haveRank(b, defaultBranch)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	for _, name := range names {
		haves = append(haves, refs[name])
	}
	return haves
}

// PlannedHaveRefs names the target refs whose values a fetch for plans offers
// first: each planned ref, and the batched-bootstrap temp ref that holds the
// resume point of a create that did not finish.
func PlannedHaveRefs(plans []BranchPlan) []plumbing.ReferenceName {
	names := make([]plumbing.ReferenceName, 0, 2*len(plans))
	for _, plan := range plans {
		names = append(names, plan.TargetRef, BootstrapTempRef(plan.TargetRef))
	}
	return names
}

// HaveGroups splits plans, in their order, into groups whose own haves number
// at most budget each. A plan's own haves are the values refs holds for its
// PlannedHaveRefs: the old value of a ref it updates, and the resume point of
// a create that did not finish. A ref with a history of its own fetches small
// only when its old value is offered, so a fetch for one group can offer all
// of them within the have cap. A plan whose own haves exceed budget forms a
// group alone. Within budget, plans are one group.
func HaveGroups(plans []BranchPlan, refs map[plumbing.ReferenceName]plumbing.Hash, budget int) [][]BranchPlan {
	var groups [][]BranchPlan
	start, used := 0, 0
	for i, plan := range plans {
		own := 0
		for _, name := range PlannedHaveRefs([]BranchPlan{plan}) {
			if !refs[name].IsZero() {
				own++
			}
		}
		if used+own > budget && i > start {
			groups = append(groups, plans[start:i:i])
			start, used = i, 0
		}
		used += own
	}
	if start < len(plans) {
		groups = append(groups, plans[start:])
	}
	return groups
}

// ChangedHaveRefs names, in name order, the desired target refs that refs
// holds with a value other than the source's. They are the refs a fetch of
// desired is about to change, before any plan exists.
func ChangedHaveRefs(desired map[plumbing.ReferenceName]DesiredRef, refs map[plumbing.ReferenceName]plumbing.Hash) []plumbing.ReferenceName {
	names := make([]plumbing.ReferenceName, 0, len(desired))
	for _, ref := range desired {
		if hash := refs[ref.TargetRef]; !hash.IsZero() && hash != ref.SourceHash {
			names = append(names, ref.TargetRef)
		}
	}
	slices.Sort(names)
	return names
}

// DefaultBranchTargetRef returns the target ref that sourceHead, the branch
// the source's HEAD points to, syncs to. It is empty when sourceHead is empty
// or not among desired.
func DefaultBranchTargetRef(desired map[plumbing.ReferenceName]DesiredRef, sourceHead plumbing.ReferenceName) plumbing.ReferenceName {
	if sourceHead == "" {
		return ""
	}
	for _, ref := range desired {
		if ref.SourceRef == sourceHead {
			return ref.TargetRef
		}
	}
	return ""
}

func haveRank(name, defaultBranch plumbing.ReferenceName) int {
	switch {
	case name == defaultBranch:
		return 0
	case name == "refs/heads/main" || name == "refs/heads/master":
		return 1
	case name.IsBranch():
		return 2
	case name.IsTag():
		return 3
	default:
		return 4
	}
}

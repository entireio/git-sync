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
// the source most likely shares first. A fetch offers haves in rounds from
// the front and stops once the source is ready, so the order decides how
// many get offered.
//
// main and master come first, as most history builds on them, then the
// other branches, then tags, then every other ref. Within each group refs
// are ordered by name, so the list is the same from run to run.
func OrderedHaves(refs map[plumbing.ReferenceName]plumbing.Hash) []plumbing.Hash {
	names := make([]plumbing.ReferenceName, 0, len(refs))
	for name, hash := range refs {
		if !hash.IsZero() {
			names = append(names, name)
		}
	}
	slices.SortFunc(names, func(a, b plumbing.ReferenceName) int {
		if c := cmp.Compare(haveRank(a), haveRank(b)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	haves := make([]plumbing.Hash, len(names))
	for i, name := range names {
		haves[i] = refs[name]
	}
	return haves
}

func haveRank(name plumbing.ReferenceName) int {
	switch {
	case name == "refs/heads/main" || name == "refs/heads/master":
		return 0
	case name.IsBranch():
		return 1
	case name.IsTag():
		return 2
	default:
		return 3
	}
}

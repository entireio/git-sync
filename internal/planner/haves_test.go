package planner

import (
	"maps"
	"slices"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
)

const checkpointPrefix = "refs/entire/checkpoints/"

func haveTargetRefs() map[plumbing.ReferenceName]plumbing.Hash {
	return map[plumbing.ReferenceName]plumbing.Hash{
		"refs/heads/main":                    hash("1"),
		"refs/tags/v1":                       hash("2"),
		"refs/entire/checkpoints/aa/one":     hash("3"),
		"refs/entire/checkpoints/bb/two":     hash("4"),
		"refs/entire/checkpoints/cc/three":   hash("5"),
		"refs/entire/checkpointsish/sibling": hash("6"),
	}
}

func haveNames(haves map[plumbing.ReferenceName]plumbing.Hash) []string {
	names := make([]string, 0, len(haves))
	for name := range haves {
		names = append(names, name.String())
	}
	slices.Sort(names)
	return names
}

func TestFetchHavesWithoutPrefixesReturnsTargetRefs(t *testing.T) {
	target := haveTargetRefs()
	got := FetchHaves(target, []BranchPlan{{TargetRef: "refs/heads/main", Action: ActionUpdate}}, nil)
	if !maps.Equal(got, target) {
		t.Fatalf("FetchHaves without prefixes = %v, want the target refs unchanged", got)
	}
}

// A branch update shares nothing with the checkpoint histories, so none of
// their tips is offered. Everything outside the prefix stays, including a
// sibling namespace the prefix's trailing slash keeps out.
func TestFetchHavesDropsUnchangedIndependentRefs(t *testing.T) {
	plans := []BranchPlan{{TargetRef: "refs/heads/main", Action: ActionUpdate}}
	got := FetchHaves(haveTargetRefs(), plans, []string{checkpointPrefix})
	assertNames(t, "haves", haveNames(got), []string{
		"refs/entire/checkpointsish/sibling",
		"refs/heads/main",
		"refs/tags/v1",
	})
}

// An updated checkpoint ref keeps its own old value: its new history builds
// on it. Its unchanged neighbours still go.
func TestFetchHavesKeepsUpdatedIndependentRef(t *testing.T) {
	plans := []BranchPlan{{TargetRef: "refs/entire/checkpoints/bb/two", Action: ActionUpdate}}
	got := FetchHaves(haveTargetRefs(), plans, []string{checkpointPrefix})
	assertNames(t, "haves", haveNames(got), []string{
		"refs/entire/checkpoints/bb/two",
		"refs/entire/checkpointsish/sibling",
		"refs/heads/main",
		"refs/tags/v1",
	})
	if got["refs/entire/checkpoints/bb/two"] != hash("4") {
		t.Fatalf("updated ref offered %s, want its target value %s", got["refs/entire/checkpoints/bb/two"], hash("4"))
	}
}

// Only an update keeps an independent ref. A delete's tip is about to go and
// a skip is unchanged, so neither helps the pack.
func TestFetchHavesIgnoresNonUpdatePlans(t *testing.T) {
	plans := []BranchPlan{
		{TargetRef: "refs/entire/checkpoints/aa/one", Action: ActionDelete},
		{TargetRef: "refs/entire/checkpoints/bb/two", Action: ActionSkip},
		{TargetRef: "refs/entire/checkpoints/new", Action: ActionCreate},
	}
	got := FetchHaves(haveTargetRefs(), plans, []string{checkpointPrefix})
	assertNames(t, "haves", haveNames(got), []string{
		"refs/entire/checkpointsish/sibling",
		"refs/heads/main",
		"refs/tags/v1",
	})
}

func TestFetchHavesLeavesInputUntouched(t *testing.T) {
	target := haveTargetRefs()
	FetchHaves(target, nil, []string{checkpointPrefix})
	if !maps.Equal(target, haveTargetRefs()) {
		t.Fatalf("FetchHaves modified its input: %v", target)
	}
}

func TestOrderedHaves(t *testing.T) {
	t.Parallel()
	refs := map[plumbing.ReferenceName]plumbing.Hash{
		"refs/entire/checkpoints/v1": hash("1"),
		"refs/tags/v1":               hash("2"),
		"refs/heads/zeta":            hash("3"),
		"refs/heads/alpha":           hash("4"),
		"refs/heads/main":            hash("5"),
		"refs/heads/gone":            plumbing.ZeroHash,
	}
	got := OrderedHaves(refs, nil, "")
	want := []plumbing.Hash{hash("5"), hash("4"), hash("3"), hash("2"), hash("1")}
	if !slices.Equal(got, want) {
		t.Fatalf("OrderedHaves = %v, want %v", got, want)
	}
}

// A ref the run changes goes ahead of main, however late its name sorts, so
// a capped have list cannot drop the base its new history builds on.
func TestOrderedHavesPutsFirstRefsAhead(t *testing.T) {
	t.Parallel()
	refs := map[plumbing.ReferenceName]plumbing.Hash{
		"refs/heads/main":                  hash("1"),
		"refs/heads/alpha":                 hash("2"),
		"refs/heads/entire/checkpoints/v1": hash("3"),
		"refs/gitsync/bootstrap/heads/zz":  hash("4"),
	}
	first := []plumbing.ReferenceName{
		"refs/heads/entire/checkpoints/v1",
		"refs/heads/absent",
		"refs/gitsync/bootstrap/heads/zz",
		"refs/heads/entire/checkpoints/v1",
	}
	got := OrderedHaves(refs, first, "")
	want := []plumbing.Hash{hash("3"), hash("4"), hash("1"), hash("2")}
	if !slices.Equal(got, want) {
		t.Fatalf("OrderedHaves = %v, want %v", got, want)
	}
}

// The branch the source's HEAD maps to goes ahead of main and every other
// branch, however late its name sorts, but after the refs the run changes.
func TestOrderedHavesPutsDefaultBranchAheadOfMain(t *testing.T) {
	t.Parallel()
	refs := map[plumbing.ReferenceName]plumbing.Hash{
		"refs/heads/main":    hash("1"),
		"refs/heads/alpha":   hash("2"),
		"refs/heads/develop": hash("3"),
		"refs/heads/feature": hash("4"),
		"refs/tags/v1":       hash("5"),
	}
	got := OrderedHaves(refs, []plumbing.ReferenceName{"refs/heads/feature"}, "refs/heads/develop")
	want := []plumbing.Hash{hash("4"), hash("3"), hash("1"), hash("2"), hash("5")}
	if !slices.Equal(got, want) {
		t.Fatalf("OrderedHaves = %v, want %v", got, want)
	}
}

func TestDefaultBranchTargetRef(t *testing.T) {
	t.Parallel()
	desired := map[plumbing.ReferenceName]DesiredRef{
		"refs/heads/mirror/develop": {SourceRef: "refs/heads/develop", TargetRef: "refs/heads/mirror/develop"},
		"refs/heads/mirror/main":    {SourceRef: "refs/heads/main", TargetRef: "refs/heads/mirror/main"},
	}
	tests := []struct {
		name       string
		sourceHead plumbing.ReferenceName
		want       plumbing.ReferenceName
	}{
		{name: "mapped", sourceHead: "refs/heads/develop", want: "refs/heads/mirror/develop"},
		{name: "not desired", sourceHead: "refs/heads/trunk", want: ""},
		{name: "not advertised", sourceHead: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := DefaultBranchTargetRef(desired, tt.sourceHead); got != tt.want {
				t.Fatalf("DefaultBranchTargetRef(%q) = %q, want %q", tt.sourceHead, got, tt.want)
			}
		})
	}
}

func TestPlannedHaveRefs(t *testing.T) {
	t.Parallel()
	plans := []BranchPlan{
		{TargetRef: "refs/heads/feature", Action: ActionUpdate},
		{TargetRef: "refs/tags/v1", Action: ActionCreate},
	}
	got := PlannedHaveRefs(plans)
	want := []plumbing.ReferenceName{
		"refs/heads/feature",
		BootstrapTempRef("refs/heads/feature"),
		"refs/tags/v1",
		BootstrapTempRef("refs/tags/v1"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("PlannedHaveRefs = %v, want %v", got, want)
	}
}

// A group closes before the plan whose own haves would take it past the
// budget. A create costs nothing, and a resumed create costs its temp ref too.
func TestHaveGroups(t *testing.T) {
	t.Parallel()
	refs := map[plumbing.ReferenceName]plumbing.Hash{
		"refs/heads/a":                       hash("1"),
		"refs/heads/b":                       hash("2"),
		"refs/heads/c":                       hash("3"),
		BootstrapTempRef("refs/heads/fresh"): hash("4"),
		"refs/heads/d":                       hash("5"),
	}
	plans := []BranchPlan{
		{TargetRef: "refs/heads/a", Action: ActionUpdate},
		{TargetRef: "refs/heads/new", Action: ActionCreate},
		{TargetRef: "refs/heads/b", Action: ActionUpdate},
		{TargetRef: "refs/heads/c", Action: ActionUpdate},
		{TargetRef: "refs/heads/fresh", Action: ActionCreate},
		{TargetRef: "refs/heads/d", Action: ActionUpdate},
	}
	got := HaveGroups(plans, refs, 2)
	want := [][]BranchPlan{plans[0:3], plans[3:5], plans[5:]}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("HaveGroups = %v, want %v", got, want)
	}
}

func TestHaveGroupsWithinBudgetIsOneGroup(t *testing.T) {
	t.Parallel()
	plans := []BranchPlan{
		{TargetRef: "refs/heads/main", Action: ActionUpdate},
		{TargetRef: "refs/tags/v1", Action: ActionCreate},
	}
	got := HaveGroups(plans, haveTargetRefs(), 2)
	if len(got) != 1 || !slices.Equal(got[0], plans) {
		t.Fatalf("HaveGroups = %v, want the plans as one group", got)
	}
	if got := HaveGroups(nil, haveTargetRefs(), 2); len(got) != 0 {
		t.Fatalf("HaveGroups of no plans = %v, want none", got)
	}
}

// Only a target ref that holds a value other than the source's is about to
// change. An unchanged ref or one the target lacks is left to the usual order.
func TestChangedHaveRefs(t *testing.T) {
	t.Parallel()
	desired := map[plumbing.ReferenceName]DesiredRef{
		"refs/heads/zeta":  {TargetRef: "refs/heads/zeta", SourceHash: hash("9")},
		"refs/heads/alpha": {TargetRef: "refs/heads/alpha", SourceHash: hash("8")},
		"refs/heads/same":  {TargetRef: "refs/heads/same", SourceHash: hash("3")},
		"refs/heads/new":   {TargetRef: "refs/heads/new", SourceHash: hash("4")},
	}
	refs := map[plumbing.ReferenceName]plumbing.Hash{
		"refs/heads/zeta":  hash("1"),
		"refs/heads/alpha": hash("2"),
		"refs/heads/same":  hash("3"),
	}
	got := ChangedHaveRefs(desired, refs)
	want := []plumbing.ReferenceName{"refs/heads/alpha", "refs/heads/zeta"}
	if !slices.Equal(got, want) {
		t.Fatalf("ChangedHaveRefs = %v, want %v", got, want)
	}
}

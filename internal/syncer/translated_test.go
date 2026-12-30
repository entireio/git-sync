package syncer

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage/memory"

	"entire.io/entire/git-sync/internal/gitproto"
	"entire.io/entire/git-sync/internal/planner"
	"entire.io/entire/git-sync/internal/translate"
)

type translatedFixture struct {
	store                    *memory.Storage
	base, next, sibling      plumbing.Hash
	baseTree, nextTree       plumbing.Hash
	shared, sharedBlob, oldA plumbing.Hash
	newA                     plumbing.Hash
}

// newTranslatedFixture builds base, then next and sibling on top of it. next
// changes a.txt and keeps the sub directory, so the only objects next adds
// are itself, its root tree and the new a.txt.
func newTranslatedFixture(t *testing.T) translatedFixture {
	t.Helper()
	f := translatedFixture{store: memory.NewStorage()}
	f.oldA = storeBlob(t, f.store, "a\n")
	f.newA = storeBlob(t, f.store, "a2\n")
	f.sharedBlob = storeBlob(t, f.store, "x\n")
	f.shared = storeTree(t, f.store, object.TreeEntry{Name: "x.txt", Mode: filemode.Regular, Hash: f.sharedBlob})
	f.baseTree = storeTree(t, f.store,
		object.TreeEntry{Name: "a.txt", Mode: filemode.Regular, Hash: f.oldA},
		object.TreeEntry{Name: "sub", Mode: filemode.Dir, Hash: f.shared})
	f.nextTree = storeTree(t, f.store,
		object.TreeEntry{Name: "a.txt", Mode: filemode.Regular, Hash: f.newA},
		object.TreeEntry{Name: "sub", Mode: filemode.Dir, Hash: f.shared})
	f.base = storeCommit(t, f.store, f.baseTree, "base")
	f.next = storeCommit(t, f.store, f.nextTree, "next", f.base)
	f.sibling = storeCommit(t, f.store, f.baseTree, "sibling", f.base)
	return f
}

func TestObjectsMissingFromTarget(t *testing.T) {
	t.Parallel()
	f := newTranslatedFixture(t)

	got, err := objectsMissingFromTarget(f.store, formatcfg.SHA1, []plumbing.Hash{f.next}, map[plumbing.Hash]struct{}{f.base: {}}, treeKnown)
	if err != nil {
		t.Fatal(err)
	}
	want := []plumbing.Hash{f.next, f.nextTree, f.newA}
	slices.SortFunc(got, func(a, b plumbing.Hash) int { return strings.Compare(a.String(), b.String()) })
	slices.SortFunc(want, func(a, b plumbing.Hash) int { return strings.Compare(a.String(), b.String()) })
	if !slices.Equal(got, want) {
		t.Fatalf("objects to push: got %v, want %v", got, want)
	}
}

// TestObjectsMissingFromTarget_TreeNotOnTarget has a boundary commit whose
// tree may not translate to the tree the target holds, as with a repository
// an older convert-sha256 converted. The trees next shares with it are
// pushed. Blobs translate unchanged, so they are not.
func TestObjectsMissingFromTarget_TreeNotOnTarget(t *testing.T) {
	t.Parallel()
	f := newTranslatedFixture(t)

	got, err := objectsMissingFromTarget(f.store, formatcfg.SHA1, []plumbing.Hash{f.next}, map[plumbing.Hash]struct{}{f.base: {}},
		func(plumbing.Hash) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	want := []plumbing.Hash{f.next, f.nextTree, f.newA, f.shared}
	slices.SortFunc(got, func(a, b plumbing.Hash) int { return strings.Compare(a.String(), b.String()) })
	slices.SortFunc(want, func(a, b plumbing.Hash) int { return strings.Compare(a.String(), b.String()) })
	if !slices.Equal(got, want) {
		t.Fatalf("objects to push: got %v, want %v", got, want)
	}
}

func TestRoundTrips(t *testing.T) {
	t.Parallel()
	f := newTranslatedFixture(t)
	exact, err := translate.New(f.store, memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256)),
		formatcfg.SHA1, formatcfg.SHA256, nil).Translate(f.next)
	if err != nil {
		t.Fatal(err)
	}
	other := plumbing.NewHash(strings.Repeat("ab", 32))
	absent := plumbing.NewHash(strings.Repeat("cd", 20))

	tests := []struct {
		name   string
		object plumbing.Hash
		seed   map[plumbing.Hash]plumbing.Hash
		want   bool
	}{
		{name: "exact", seed: map[plumbing.Hash]plumbing.Hash{f.next: exact}, want: true},
		{name: "normalized elsewhere", seed: map[plumbing.Hash]plumbing.Hash{f.next: other}, want: false},
		{name: "unknown", want: false},
		{name: "not in the source", object: absent, seed: map[plumbing.Hash]plumbing.Hash{absent: other}, want: false},
	}
	for _, tt := range tests {
		tr := translate.New(f.store, memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256)),
			formatcfg.SHA1, formatcfg.SHA256, tt.seed)
		object := f.next
		if !tt.object.IsZero() {
			object = tt.object
		}
		got, err := newBackConverter(f.store, formatcfg.SHA1, formatcfg.SHA256, tr).roundTrips(object)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
		if used := tr.SeedsUsed(); len(used) != 0 {
			t.Errorf("%s: checking reported seeds as used: %v", tt.name, used)
		}
	}
}

func TestUnverifiedSeeds(t *testing.T) {
	t.Parallel()
	f := newTranslatedFixture(t)
	honest := translate.New(f.store, memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256)),
		formatcfg.SHA1, formatcfg.SHA256, nil)
	base, err := honest.Translate(f.base)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := honest.Translate(f.sibling)
	if err != nil {
		t.Fatal(err)
	}
	baseTree, _ := honest.Lookup(f.baseTree)

	seed := map[plumbing.Hash]plumbing.Hash{f.base: base, f.sibling: base, f.nextTree: baseTree}
	tr := translate.New(f.store, memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256)),
		formatcfg.SHA1, formatcfg.SHA256, seed)
	used := []translate.Pair{
		{Source: f.base, Target: base},
		{Source: f.sibling, Target: base},
		{Source: f.nextTree, Target: baseTree},
	}
	got, err := unverifiedSeeds(newBackConverter(f.store, formatcfg.SHA1, formatcfg.SHA256, tr), used)
	if err != nil {
		t.Fatal(err)
	}
	want := []translate.Pair{{Source: f.sibling, Target: base}, {Source: f.nextTree, Target: baseTree}}
	if !slices.Equal(got, want) {
		t.Fatalf("unverified seeds: got %v, want %v (sibling translates to %s)", got, want, sibling)
	}
}

func TestDropConvertedTags(t *testing.T) {
	t.Parallel()
	desired := map[plumbing.ReferenceName]planner.DesiredRef{
		"refs/heads/main":                {SourceRef: "refs/heads/main", TargetRef: "refs/heads/main"},
		"refs/tags/v1":                   {SourceRef: "refs/tags/v1", TargetRef: "refs/tags/v1"},
		"refs/tags/converted/main":       {SourceRef: "refs/tags/converted/main", TargetRef: "refs/tags/converted/main"},
		"refs/tags/attestation":          {SourceRef: "refs/tags/converted/main", TargetRef: "refs/tags/attestation"},
		"refs/tags/converted/from-other": {SourceRef: "refs/tags/v2", TargetRef: "refs/tags/converted/from-other"},
	}
	dropConvertedTags(desired)
	got := slices.Sorted(maps.Keys(desired))
	want := []plumbing.ReferenceName{"refs/heads/main", "refs/tags/v1"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func treeKnown(plumbing.Hash) (bool, error) { return true, nil }

func TestObjectsMissingFromTarget_HeaderOnlyTag(t *testing.T) {
	t.Parallel()
	f := newTranslatedFixture(t)
	obj := f.store.NewEncodedObject()
	obj.SetType(plumbing.TagObject)
	w, err := obj.Writer()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("object " + f.next.String() + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	tag, err := f.store.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}

	got, err := objectsMissingFromTarget(f.store, formatcfg.SHA1, []plumbing.Hash{tag}, map[plumbing.Hash]struct{}{f.base: {}}, treeKnown)
	if err != nil {
		t.Fatal(err)
	}
	want := []plumbing.Hash{tag, f.next, f.nextTree, f.newA}
	slices.SortFunc(got, func(a, b plumbing.Hash) int { return strings.Compare(a.String(), b.String()) })
	slices.SortFunc(want, func(a, b plumbing.Hash) int { return strings.Compare(a.String(), b.String()) })
	if !slices.Equal(got, want) {
		t.Fatalf("objects to push: got %v, want %v", got, want)
	}
}

func TestPlanTranslatedRef(t *testing.T) {
	t.Parallel()
	f := newTranslatedFixture(t)

	sha1Base := plumbing.NewHash(strings.Repeat("1b", 20))
	sha1Next := plumbing.NewHash(strings.Repeat("1e", 20))
	sha1Sibling := plumbing.NewHash(strings.Repeat("15", 20))
	unknown := plumbing.NewHash(strings.Repeat("ff", 20))
	reverse := map[plumbing.Hash]plumbing.Hash{sha1Base: f.base, sha1Sibling: f.sibling}
	branch := planner.DesiredRef{Kind: planner.RefKindBranch, SourceRef: "refs/heads/main", TargetRef: "refs/heads/main", SourceHash: f.next}
	tag := planner.DesiredRef{Kind: planner.RefKindTag, SourceRef: "refs/tags/v1", TargetRef: "refs/tags/v1", SourceHash: f.next}

	tests := []struct {
		name       string
		want       planner.DesiredRef
		target     plumbing.Hash
		translated plumbing.Hash
		action     planner.Action
	}{
		{"tag already on target", tag, unknown, plumbing.ZeroHash, planner.ActionSkip},
		{"retranslated tag matches target", tag, sha1Next, sha1Next, planner.ActionSkip},
		{"retranslated tag differs from target", tag, unknown, sha1Next, planner.ActionSkip},
		{"new tag", tag, plumbing.ZeroHash, sha1Next, planner.ActionCreate},
		{"new branch", branch, plumbing.ZeroHash, sha1Next, planner.ActionCreate},
		{"already current", branch, sha1Next, sha1Next, planner.ActionSkip},
		{"fast-forward", branch, sha1Base, sha1Next, planner.ActionUpdate},
		{"target written directly", branch, unknown, sha1Next, planner.ActionBlock},
		{"diverged", branch, sha1Sibling, sha1Next, planner.ActionBlock},
	}
	for _, tt := range tests {
		got := planTranslatedRef(f.store, tt.want, tt.target, tt.translated, reverse)
		if got.Action != tt.action {
			t.Errorf("%s: action %s (%s), want %s", tt.name, got.Action, got.Reason, tt.action)
		}
		if got.SourceHash != tt.want.SourceHash {
			t.Errorf("%s: plan reports source %s, want the source's own hash %s", tt.name, got.SourceHash, tt.want.SourceHash)
		}
	}
}

func TestValidateTranslation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{name: "sync"},
		{name: "replicate", cfg: Config{Mode: modeReplicate}, wantErr: "replicate"},
		{name: "force", cfg: Config{ForceWithLease: true}, wantErr: "force"},
		{name: "prune", cfg: Config{Prune: true}, wantErr: "--prune"},
		{name: "all refs", cfg: Config{AllRefs: true}, wantErr: "--all-refs"},
		{name: "best effort", cfg: Config{BestEffort: true}, wantErr: "best-effort"},
	}
	for _, tt := range tests {
		err := validateTranslation(tt.cfg)
		switch {
		case tt.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tt.name, err)
		case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
			t.Errorf("%s: got %v, want error mentioning %q", tt.name, err, tt.wantErr)
		}
	}
}

func storeBlob(t *testing.T, store *memory.Storage, content string) plumbing.Hash {
	t.Helper()
	obj := store.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, err := obj.Writer()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	h, err := store.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func storeTree(t *testing.T, store *memory.Storage, entries ...object.TreeEntry) plumbing.Hash {
	t.Helper()
	obj := store.NewEncodedObject()
	if err := (&object.Tree{Entries: entries}).Encode(obj); err != nil {
		t.Fatal(err)
	}
	h, err := store.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func storeCommit(t *testing.T, store *memory.Storage, tree plumbing.Hash, msg string, parents ...plumbing.Hash) plumbing.Hash {
	t.Helper()
	sig := object.Signature{Name: "A", Email: "a@example.com", When: time.Unix(1700000000, 0).UTC()}
	obj := store.NewEncodedObject()
	c := &object.Commit{Author: sig, Committer: sig, Message: msg, TreeHash: tree, ParentHashes: parents}
	if err := c.Encode(obj); err != nil {
		t.Fatal(err)
	}
	h, err := store.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestValidateTranslationFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		atomic       bool
		translating  bool
		targetAtomic bool
		retranslate  bool
		trustNotes   bool
		wantErr      string
	}{
		{name: "off", translating: true},
		{name: "off without translation"},
		{name: "on", atomic: true, translating: true, targetAtomic: true},
		{name: "without translation", atomic: true, targetAtomic: true, wantErr: "--atomic"},
		{name: "target lacks atomic", atomic: true, translating: true, wantErr: "atomic"},
		{name: "retranslate tags", retranslate: true, translating: true},
		{name: "retranslate tags without translation", retranslate: true, wantErr: "--retranslate-tags"},
		{name: "trust origin notes", trustNotes: true, translating: true},
		{name: "trust origin notes without translation", trustNotes: true, wantErr: "--trust-origin-notes"},
	}
	for _, tt := range tests {
		err := validateTranslationFlags(Config{Atomic: tt.atomic, RetranslateTags: tt.retranslate, TrustOriginNotes: tt.trustNotes}, tt.translating, tt.targetAtomic)
		switch {
		case tt.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tt.name, err)
		case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
			t.Errorf("%s: got %v, want error mentioning %q", tt.name, err, tt.wantErr)
		}
	}
	if err := validateTranslationFlags(Config{Atomic: true}, true, false); !errors.Is(err, gitproto.ErrAtomicPushUnsupported) {
		t.Errorf("target lacks atomic: got %v, want ErrAtomicPushUnsupported", err)
	}
}

func TestValidateTranslationFlags_CommitHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		copyHeaders []string
		translate   []string
		translating bool
		wantErr     string
	}{
		{name: "translating", copyHeaders: []string{"x-meta"}, translate: []string{"x-base"}, translating: true},
		{name: "copy without translation", copyHeaders: []string{"x-meta"}, wantErr: "--copy-commit-header"},
		{name: "translate without translation", translate: []string{"x-base"}, wantErr: "--translate-commit-header"},
		{name: "invalid name", copyHeaders: []string{"parent"}, translating: true, wantErr: "one git converts"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateTranslationFlags(Config{CopyCommitHeaders: tt.copyHeaders, TranslateCommitHeaders: tt.translate}, tt.translating, false)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateTranslationFlags: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateTranslationFlags: got %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestReachableCommits(t *testing.T) {
	t.Parallel()
	f := newTranslatedFixture(t)

	tests := []struct {
		name  string
		roots []plumbing.Hash
		stop  []plumbing.Hash
		want  []plumbing.Hash
	}{
		{"everything", []plumbing.Hash{f.next}, nil, []plumbing.Hash{f.next, f.base}},
		{"stops at known commits", []plumbing.Hash{f.next, f.sibling}, []plumbing.Hash{f.base}, []plumbing.Hash{f.next, f.sibling}},
		{"root already known", []plumbing.Hash{f.base}, []plumbing.Hash{f.base}, nil},
	}
	for _, tt := range tests {
		stop := make(map[plumbing.Hash]plumbing.Hash)
		for _, h := range tt.stop {
			stop[h] = plumbing.ZeroHash
		}
		got, err := reachableCommits(f.store, formatcfg.SHA1, tt.roots, stop)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		want := make(map[plumbing.Hash]struct{})
		for _, h := range tt.want {
			want[h] = struct{}{}
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", tt.name, got, want)
		}
	}
}

func TestAddTargetNoteSeeds(t *testing.T) {
	t.Parallel()
	h := func(c string) plumbing.Hash { return plumbing.NewHash(strings.Repeat(c, 40)) }
	converted, translated := plumbing.NewHash(strings.Repeat("c", 64)), plumbing.NewHash(strings.Repeat("d", 64))
	seed := map[plumbing.Hash]plumbing.Hash{converted: h("a")}
	synced := map[plumbing.Hash]plumbing.Hash{h("b"): converted, h("e"): translated}

	fromTarget := addTargetNoteSeeds(seed, synced)

	want := map[plumbing.Hash]plumbing.Hash{converted: h("a"), translated: h("e")}
	if !maps.Equal(seed, want) {
		t.Errorf("seed: got %v, want %v", seed, want)
	}
	if !maps.Equal(fromTarget, map[plumbing.Hash]struct{}{translated: {}}) {
		t.Errorf("fromTarget: got %v, want only %s", fromTarget, translated)
	}
}

func TestCheckRecordedHeaders(t *testing.T) {
	t.Parallel()

	store := memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256))
	tree := storeTree(t, store)
	title := "git-sync convert-sha256: SHA1 origin notes\n"
	recorded := storeCommit(t, store, tree, title+translate.Headers{Copy: []string{"x-review"}}.Trailers())
	unrecorded := storeCommit(t, store, tree, title)

	for _, tc := range []struct {
		name    string
		notes   plumbing.Hash
		headers translate.Headers
		wantErr bool
	}{
		{"same lists", recorded, translate.Headers{Copy: []string{"x-review", "change-id"}}, false},
		{"missing copy", recorded, translate.Headers{}, true},
		{"copy translated instead", recorded, translate.Headers{Translate: []string{"x-review"}}, true},
		{"extra header", recorded, translate.Headers{Copy: []string{"x-review", "x-other"}}, true},
		{"nothing recorded", unrecorded, translate.Headers{Copy: []string{"x-review"}}, false},
		{"notes tree tip", tree, translate.Headers{Copy: []string{"x-review"}}, false},
	} {
		err := checkRecordedHeaders(store, tc.notes, tc.headers)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: got %v, want error %v", tc.name, err, tc.wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), "--copy-commit-header x-review") {
			t.Errorf("%s: error %q does not name the recorded lists", tc.name, err)
		}
	}
}

func TestDropNonCommitSeeds(t *testing.T) {
	t.Parallel()
	f := newTranslatedFixture(t)
	absent := plumbing.NewHash(strings.Repeat("cd", 20))
	sha1 := plumbing.NewHash(strings.Repeat("1b", 20))
	seed := map[plumbing.Hash]plumbing.Hash{f.base: sha1, f.baseTree: sha1, f.oldA: sha1, absent: sha1}
	fromTarget := map[plumbing.Hash]struct{}{f.baseTree: {}, absent: {}}

	if err := dropNonCommitSeeds(f.store, seed, fromTarget); err != nil {
		t.Fatal(err)
	}
	if want := map[plumbing.Hash]plumbing.Hash{f.base: sha1, absent: sha1}; !maps.Equal(seed, want) {
		t.Errorf("seeds: got %v, want %v", seed, want)
	}
	if want := map[plumbing.Hash]struct{}{absent: {}}; !maps.Equal(fromTarget, want) {
		t.Errorf("seeds from target notes: got %v, want %v", fromTarget, want)
	}
}

func TestBackConverter_StoresNothing(t *testing.T) {
	t.Parallel()
	f := newTranslatedFixture(t)
	honest := translate.New(f.store, memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256)),
		formatcfg.SHA1, formatcfg.SHA256, nil)
	base, err := honest.Translate(f.base)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := honest.Translate(f.sibling)
	if err != nil {
		t.Fatal(err)
	}

	out := memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256))
	tr := translate.New(f.store, out, formatcfg.SHA1, formatcfg.SHA256,
		map[plumbing.Hash]plumbing.Hash{f.base: base, f.sibling: sibling})
	c := newBackConverter(f.store, formatcfg.SHA1, formatcfg.SHA256, tr)
	for _, h := range []plumbing.Hash{f.base, f.sibling} {
		ok, err := c.roundTrips(h)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			t.Errorf("%s does not round-trip", h)
		}
	}
	if n := len(out.Objects); n != 0 {
		t.Errorf("the check stored %d objects", n)
	}
	byHash := func(a, b plumbing.Hash) int { return a.Compare(b.Bytes()) }
	got := slices.SortedFunc(maps.Keys(c.ids), byHash)
	want := []plumbing.Hash{f.baseTree, f.oldA, f.shared, f.sharedBlob}
	slices.SortFunc(want, byHash)
	if !slices.Equal(got, want) {
		t.Errorf("converted %v, want the shared tree's objects once each %v", got, want)
	}
}

func TestBackConverter_LoadErrorIsAnError(t *testing.T) {
	t.Parallel()
	f := newTranslatedFixture(t)
	honest := translate.New(f.store, memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256)),
		formatcfg.SHA1, formatcfg.SHA256, nil)
	base, err := honest.Translate(f.base)
	if err != nil {
		t.Fatal(err)
	}
	broken := errors.New("disk on fire")
	store := failingLoadStore{Storage: f.store, fail: f.oldA, err: broken}
	tr := translate.New(store, memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256)),
		formatcfg.SHA1, formatcfg.SHA256, map[plumbing.Hash]plumbing.Hash{f.base: base})

	_, err = newBackConverter(store, formatcfg.SHA1, formatcfg.SHA256, tr).roundTrips(f.base)
	if !errors.Is(err, broken) {
		t.Fatalf("got %v, want the load error", err)
	}
}

type failingLoadStore struct {
	*memory.Storage

	fail plumbing.Hash
	err  error
}

func (s failingLoadStore) EncodedObject(typ plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	if h == s.fail {
		return nil, s.err
	}
	return s.Storage.EncodedObject(typ, h)
}

func TestDropTargetNoteSeeds(t *testing.T) {
	t.Parallel()
	h := func(c string, n int) plumbing.Hash { return plumbing.NewHash(strings.Repeat(c, n)) }
	forged, kept := h("a", 64), h("b", 64)
	seed := map[plumbing.Hash]plumbing.Hash{forged: h("1", 40), kept: h("2", 40)}
	fromTarget := map[plumbing.Hash]struct{}{forged: {}, kept: {}}
	entries := []translate.NoteEntry{
		{Object: h("1", 40), Blob: h("3", 40)},
		{Object: h("2", 40), Blob: h("4", 40)},
	}

	got := dropTargetNoteSeeds([]plumbing.Hash{forged}, seed, fromTarget, entries)

	if want := []translate.NoteEntry{{Object: h("2", 40), Blob: h("4", 40)}}; !slices.Equal(got, want) {
		t.Errorf("entries: got %v, want %v", got, want)
	}
	if want := map[plumbing.Hash]plumbing.Hash{kept: h("2", 40)}; !maps.Equal(seed, want) {
		t.Errorf("seed: got %v, want %v", seed, want)
	}
	if want := map[plumbing.Hash]struct{}{kept: {}}; !maps.Equal(fromTarget, want) {
		t.Errorf("fromTarget: got %v, want %v", fromTarget, want)
	}
}

func TestPlannedTips(t *testing.T) {
	t.Parallel()
	h := func(c string) plumbing.Hash { return plumbing.NewHash(strings.Repeat(c, 40)) }
	s := &syncSession{target: &targetSession{refMap: map[plumbing.ReferenceName]plumbing.Hash{
		"refs/heads/main":    h("1"),
		"refs/heads/current": h("2"),
		"refs/heads/other":   h("3"),
		"refs/tags/v1":       h("4"),
	}}}
	desired := map[plumbing.ReferenceName]planner.DesiredRef{
		"refs/heads/main":    {TargetRef: "refs/heads/main", Kind: planner.RefKindBranch},
		"refs/heads/current": {TargetRef: "refs/heads/current", Kind: planner.RefKindBranch},
		"refs/heads/new":     {TargetRef: "refs/heads/new", Kind: planner.RefKindBranch},
		"refs/tags/v1":       {TargetRef: "refs/tags/v1", Kind: planner.RefKindTag},
	}
	translated := map[plumbing.ReferenceName]plumbing.Hash{
		"refs/heads/main":    h("5"),
		"refs/heads/current": h("2"),
		"refs/heads/new":     h("6"),
		"refs/tags/v1":       h("7"),
	}

	got := s.plannedTips(desired, translated)

	if want := map[plumbing.Hash]struct{}{h("1"): {}}; !maps.Equal(got, want) {
		t.Errorf("got %v, want only the main tip", got)
	}
}

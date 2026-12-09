package sha256convert

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

// convertedFixture is a converted repository with two branches and an
// annotated tag, plus the SHA1 tips the conversion started from.
type convertedFixture struct {
	dst  *git.Repository
	tips []tip
}

func newConvertedFixture(t *testing.T) convertedFixture {
	t.Helper()
	root := t.TempDir()
	src := initSHA1(t, filepath.Join(root, "src.git"))
	dst := initSHA256(t, filepath.Join(root, "dst.git"))

	blob := writeBlob(t, src.Storer, []byte("hello\n"))
	tree := writeTree(t, src.Storer, []object.TreeEntry{{Name: "README", Mode: filemode.Regular, Hash: blob}})
	sig := object.Signature{Name: "Test", Email: "test@example.com", When: time.Unix(1700000000, 0).UTC()}
	c1 := writeObject(t, src.Storer, (&object.Commit{
		Author: sig, Committer: sig, Message: "initial\n", TreeHash: tree,
		Signature: "-----BEGIN PGP SIGNATURE-----\nfake\n-----END PGP SIGNATURE-----",
	}).Encode)
	c2 := writeObject(t, src.Storer, (&object.Commit{
		Author: sig, Committer: sig, Message: "second\n", TreeHash: tree, ParentHashes: []plumbing.Hash{c1},
	}).Encode)
	tag := writeObject(t, src.Storer, (&object.Tag{
		Name: "v1", Tagger: sig, Message: "tag\n", TargetType: plumbing.CommitObject, Target: c1,
	}).Encode)

	sources := map[plumbing.ReferenceName]plumbing.Hash{
		"refs/heads/main":  c2,
		"refs/heads/old":   c1,
		"refs/tags/v1":     tag,
		"refs/heads/other": c2,
	}
	roots := make([]plumbing.Hash, 0, len(sources))
	for _, h := range sources {
		roots = append(roots, h)
	}
	reachable, err := discoverReachable(t.Context(), src.Storer, roots, nil)
	if err != nil {
		t.Fatalf("discoverReachable: %v", err)
	}
	tr := mustTranslator(t, src.Storer, dst.Storer, false, reachable)
	var tips []tip
	for name, h := range sources {
		converted, err := tr.translate(h)
		if err != nil {
			t.Fatalf("translate %s: %v", name, err)
		}
		tips = append(tips, tip{Ref: name, SHA1: h, SHA256: converted})
	}
	return convertedFixture{dst: dst, tips: tips}
}

func TestVerifyTips_AllRoundTrip(t *testing.T) {
	t.Parallel()
	f := newConvertedFixture(t)

	c := verifyTips(t.Context(), f.dst.Storer, Request{}.CommitHeaders, f.tips, nil)
	if !c.OK || c.Skipped {
		t.Fatalf("verifyTips = %+v, want OK", c)
	}
	if c.Name != checkTips {
		t.Errorf("Name = %q, want %q", c.Name, checkTips)
	}
	if want := "4 / 4 convert back to their source SHA1"; c.Detail != want {
		t.Errorf("Detail = %q, want %q", c.Detail, want)
	}
}

func TestVerifyTips_ReportsMismatch(t *testing.T) {
	t.Parallel()
	f := newConvertedFixture(t)
	for i := range f.tips {
		if f.tips[i].Ref == "refs/heads/old" {
			f.tips[i].SHA1 = plumbing.NewHash(strings.Repeat("ab", 20))
		}
	}

	c := verifyTips(t.Context(), f.dst.Storer, Request{}.CommitHeaders, f.tips, nil)
	if c.OK {
		t.Fatalf("verifyTips = %+v, want a failure", c)
	}
	for _, want := range []string{"3 / 4", "refs/heads/old", strings.Repeat("ab", 20)} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("Detail %q does not mention %q", c.Detail, want)
		}
	}
}

// A converted commit whose tree was swapped for another object no longer
// converts back to its source, even though the commit itself is intact.
func TestVerifyTips_DetectsAlteredHistory(t *testing.T) {
	t.Parallel()
	f := newConvertedFixture(t)
	otherBlob := writeBlob(t, f.dst.Storer, []byte("tampered\n"))
	otherTree := writeTree(t, f.dst.Storer, []object.TreeEntry{{Name: "README", Mode: filemode.Regular, Hash: otherBlob}})
	sig := object.Signature{Name: "Test", Email: "test@example.com", When: time.Unix(1700000000, 0).UTC()}
	forged := writeObject(t, f.dst.Storer, (&object.Commit{
		Author: sig, Committer: sig, Message: "second\n", TreeHash: otherTree,
	}).Encode)

	var main tip
	for _, tp := range f.tips {
		if tp.Ref == "refs/heads/main" {
			main = tp
		}
	}
	main.SHA256 = forged

	c := verifyTips(t.Context(), f.dst.Storer, Request{}.CommitHeaders, []tip{main}, nil)
	if c.OK {
		t.Fatalf("verifyTips accepted a commit whose tree changed: %+v", c)
	}
	if !strings.Contains(c.Detail, "refs/heads/main") {
		t.Errorf("Detail %q does not name the ref", c.Detail)
	}
}

func TestVerifyTips_MissingObject(t *testing.T) {
	t.Parallel()
	f := newConvertedFixture(t)
	missing := tip{
		Ref:    "refs/heads/gone",
		SHA1:   plumbing.NewHash(strings.Repeat("cd", 20)),
		SHA256: plumbing.NewHash(strings.Repeat("ef", 32)),
	}

	c := verifyTips(t.Context(), f.dst.Storer, Request{}.CommitHeaders, append(f.tips, missing), nil)
	if c.OK {
		t.Fatalf("verifyTips = %+v, want a failure", c)
	}
	if !strings.Contains(c.Detail, "refs/heads/gone") {
		t.Errorf("Detail %q does not name the ref", c.Detail)
	}
}

func TestVerifyTips_CountsObjects(t *testing.T) {
	t.Parallel()
	f := newConvertedFixture(t)
	var counter atomic.Int64
	verifyTips(t.Context(), f.dst.Storer, Request{}.CommitHeaders, f.tips, &counter)
	// blob, tree, two commits and a tag, each converted back once.
	if got := counter.Load(); got != 5 {
		t.Errorf("objects verified = %d, want 5", got)
	}
}

func TestVerifyTips_HonorsCancellation(t *testing.T) {
	t.Parallel()
	f := newConvertedFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	c := verifyTips(ctx, f.dst.Storer, Request{}.CommitHeaders, f.tips, nil)
	if c.OK || !strings.HasPrefix(c.Detail, "interrupted") {
		t.Fatalf("verifyTips = %+v, want an interrupted failure", c)
	}
}

// A cancel that lands while the last object of the last tip is read must
// not pass the check, though nothing is left to notice it on the way out.
func TestVerifyTips_CancelDuringLastObject(t *testing.T) {
	t.Parallel()
	f := newConvertedFixture(t)
	content := []byte("a blob tip\n")
	blob := writeBlob(t, f.dst.Storer, content)
	hasher := plumbing.NewHasher(formatcfg.SHA1, plumbing.BlobObject, int64(len(content)))
	_, _ = hasher.Write(content)
	tips := []tip{{Ref: "refs/tags/blob", SHA1: hasher.Sum(), SHA256: blob}}

	if c := verifyTips(t.Context(), f.dst.Storer, Request{}.CommitHeaders, tips, nil); !c.OK {
		t.Fatalf("verifyTips = %+v, want the blob tip to match", c)
	}
	ctx, cancel := context.WithCancel(t.Context())
	store := cancelAfterReads{EncodedObjectStorer: f.dst.Storer, cancel: cancel, after: 1, reads: new(int)}
	if c := verifyTips(ctx, store, Request{}.CommitHeaders, tips, nil); c.OK {
		t.Fatalf("verifyTips passed a cancelled run: %+v", c)
	}
}

func TestHashBlobSHA1_HonorsCancellation(t *testing.T) {
	t.Parallel()
	f := newConvertedFixture(t)
	blob := writeBlob(t, f.dst.Storer, []byte("data\n"))
	obj, err := f.dst.Storer.EncodedObject(plumbing.BlobObject, blob)
	if err != nil {
		t.Fatalf("read blob: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := hashBlobSHA1(ctx, obj); !errors.Is(err, context.Canceled) {
		t.Errorf("hashBlobSHA1 = %v, want context.Canceled", err)
	}
}

// cancelAfterReads cancels once it has served after objects.
type cancelAfterReads struct {
	storer.EncodedObjectStorer

	cancel func()
	after  int
	reads  *int
}

func (c cancelAfterReads) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	obj, err := c.EncodedObjectStorer.EncodedObject(t, h)
	*c.reads++
	if *c.reads >= c.after {
		c.cancel()
	}
	return obj, err
}

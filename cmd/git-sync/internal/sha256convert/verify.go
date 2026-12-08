package sha256convert

import (
	"context"
	"fmt"
	"io"
	"sort"
	"sync/atomic"

	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/storer"

	"entire.io/entire/git-sync/internal/translate"
)

// checkTips is the --verify-tips check, reported after the --check ones.
const checkTips = "tips"

// tip is a converted ref with the SHA1 object it pointed at on the source
// and the SHA256 object it points at in the converted repository.
type tip struct {
	Ref    plumbing.ReferenceName
	SHA1   plumbing.Hash
	SHA256 plumbing.Hash
}

// verifyTips converts every tip back to SHA1 and compares the result with
// the source tip. Each object is converted back from what the SHA256
// repository holds, the objects it references first, so a tip matches only
// when its whole history converts back to the source byte for byte. The
// mapping the conversion built is never consulted. progress, when not nil,
// counts the objects converted back.
func verifyTips(ctx context.Context, store storer.EncodedObjectStorer, headers translate.Headers, tips []tip, progress *atomic.Int64) Check {
	rt := &roundTrip{
		ctx:        ctx,
		store:      store,
		headers:    headers,
		sha1:       make(map[plumbing.Hash]plumbing.Hash),
		inProgress: make(map[plumbing.Hash]struct{}),
		progress:   progress,
	}
	sorted := append([]tip(nil), tips...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Ref < sorted[j].Ref })

	var failures []string
	for _, tp := range sorted {
		got, err := rt.convert(tp.SHA256)
		// A cancelled run may have cut a tip short without an error, so
		// it says nothing about the tips, matched or not.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Check{Name: checkTips, OK: false, Detail: fmt.Sprintf("interrupted: %v", ctxErr)}
		}
		switch {
		case err != nil:
			failures = append(failures, fmt.Sprintf("%s: %v", tp.Ref, err))
		case got != tp.SHA1:
			failures = append(failures, fmt.Sprintf("%s: converts back to %s, source has %s", tp.Ref, got, tp.SHA1))
		}
	}
	matched := len(sorted) - len(failures)
	if len(failures) == 0 {
		return Check{Name: checkTips, OK: true, Detail: fmt.Sprintf("%d / %d convert back to their source SHA1", matched, len(sorted))}
	}
	return Check{
		Name:   checkTips,
		OK:     false,
		Detail: fmt.Sprintf("only %d / %d convert back to their source SHA1: %s", matched, len(sorted), previewJoin(failures, "")),
	}
}

// roundTrip computes the SHA1 id of SHA256 objects by converting them back
// the way git does for extensions.compatObjectFormat.
type roundTrip struct {
	ctx     context.Context //nolint:containedctx // convert recurses through translate.MapFunc, which takes no context.
	store   storer.EncodedObjectStorer
	headers translate.Headers
	// sha1 memoizes the SHA1 id of every object converted back so far.
	sha1 map[plumbing.Hash]plumbing.Hash
	// inProgress turns a reference cycle into an error rather than a
	// stack overflow, as in translator.translate.
	inProgress map[plumbing.Hash]struct{}
	progress   *atomic.Int64
}

// convert returns the SHA1 id of the SHA256 object h. Recursion depth is
// bounded by the longest dependency chain, as for translator.translate.
func (r *roundTrip) convert(h plumbing.Hash) (plumbing.Hash, error) {
	if err := r.ctx.Err(); err != nil {
		return plumbing.ZeroHash, err //nolint:wrapcheck // the caller names the ref.
	}
	if id, ok := r.sha1[h]; ok {
		return id, nil
	}
	if _, busy := r.inProgress[h]; busy {
		return plumbing.ZeroHash, fmt.Errorf("reference cycle at %s", h)
	}
	r.inProgress[h] = struct{}{}
	defer delete(r.inProgress, h)

	obj, err := r.store.EncodedObject(plumbing.AnyObject, h)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("read %s: %w", h, err)
	}
	var id plumbing.Hash
	if obj.Type() == plumbing.BlobObject {
		id, err = hashBlobSHA1(r.ctx, obj)
	} else {
		id, err = r.convertObject(obj)
	}
	if err != nil {
		return plumbing.ZeroHash, err
	}
	r.sha1[h] = id
	if r.progress != nil {
		r.progress.Add(1)
	}
	return id, nil
}

func (r *roundTrip) convertObject(obj plumbing.EncodedObject) (plumbing.Hash, error) {
	raw, err := readObject(obj)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("%s %s: %w", obj.Type(), obj.Hash(), err)
	}
	content, err := translate.ConvertObject(obj.Type(), raw, formatcfg.SHA256, formatcfg.SHA1, r.headers, r.mapOID)
	if err != nil {
		return plumbing.ZeroHash, translate.NewObjectError(obj.Type(), obj.Hash(), err) //nolint:wrapcheck // ObjectError names the object that failed.
	}
	hasher := plumbing.NewHasher(formatcfg.SHA1, obj.Type(), int64(len(content)))
	_, _ = hasher.Write(content)
	return hasher.Sum(), nil
}

// mapOID refuses gitlinks for the same reason the conversion does.
func (r *roundTrip) mapOID(oid plumbing.Hash, gitlink bool) (plumbing.Hash, error) {
	if gitlink {
		return plumbing.ZeroHash, fmt.Errorf("submodule commit %s: convert-sha256 does not support submodules", oid)
	}
	return r.convert(oid)
}

// hashBlobSHA1 streams a blob through a SHA1 hasher, since blob content
// is the same in both formats and may be large. It stops when ctx is
// cancelled.
func hashBlobSHA1(ctx context.Context, obj plumbing.EncodedObject) (plumbing.Hash, error) {
	rd, err := obj.Reader()
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("blob %s: %w", obj.Hash(), err)
	}
	defer rd.Close()
	hasher := plumbing.NewHasher(formatcfg.SHA1, plumbing.BlobObject, obj.Size())
	if _, err := io.Copy(hasher, ctxReader{ctx: ctx, r: rd}); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("blob %s: %w", obj.Hash(), err)
	}
	return hasher.Sum(), nil
}

// ctxReader fails its reads once ctx is cancelled.
type ctxReader struct {
	ctx context.Context //nolint:containedctx // io.Reader takes no context.
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err //nolint:wrapcheck // hashBlobSHA1 names the blob.
	}
	return c.r.Read(p) //nolint:wrapcheck // hashBlobSHA1 names the blob.
}

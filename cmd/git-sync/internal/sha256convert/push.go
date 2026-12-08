package sha256convert

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/plumbing/transport"

	"entire.io/entire/git-sync/internal/gitproto"
)

// openTarget connects to req.TargetURL, reads its receive-pack
// advertisement and refuses a repository that does not store SHA256
// objects. The caller closes the returned connection.
func openTarget(ctx context.Context, req Request) (gitproto.Conn, *packp.AdvRefs, error) {
	conn, err := newTargetConn(req)
	if err != nil {
		return nil, nil, err
	}
	adv, err := gitproto.AdvertisedRefsV1(ctx, conn, transport.ReceivePackService)
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("list target refs: %w", err)
	}
	format := gitproto.AdvRefsObjectFormat(adv)
	if format == formatcfg.UnsetObjectFormat {
		format = formatcfg.SHA1
	}
	if format != formatcfg.SHA256 {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("target repository uses %s objects, want sha256; create it with `git init --bare --object-format=sha256`", format)
	}
	return conn, adv, nil
}

// pushOutcome is what pushConverted did to the target.
type pushOutcome struct {
	Refs    int
	Objects int
	// Kept lists the attestation tags an earlier signed run pushed, which
	// the target keeps in place of the ones this run minted.
	Kept []string
}

// pushConverted pushes every ref of the converted repository, and every
// object in it, to req.TargetURL. signed says the run minted attestation
// tags.
func pushConverted(ctx context.Context, req Request, store storer.Storer, head plumbing.ReferenceName, signed bool) (pushOutcome, error) {
	conn, adv, err := openTarget(ctx, req)
	if err != nil {
		return pushOutcome{}, err
	}
	defer conn.Close()

	remote, err := targetRefs(adv)
	if err != nil {
		return pushOutcome{}, err
	}
	local, err := localRefs(store)
	if err != nil {
		return pushOutcome{}, err
	}
	var kept map[plumbing.ReferenceName]plumbing.Hash
	if signed {
		if kept, err = attestationsToKeep(ctx, req, store, local, remote); err != nil {
			return pushOutcome{}, err
		}
	}
	commands, err := planPush(local, remote, kept, head)
	if err != nil {
		return pushOutcome{}, err
	}
	out := pushOutcome{Kept: make([]string, 0, len(kept))}
	for name := range kept {
		out.Kept = append(out.Kept, name.String())
	}
	sort.Strings(out.Kept)
	if len(commands) == 0 {
		return out, nil
	}
	hashes, err := allObjects(store)
	if err != nil {
		return out, err
	}

	pusher := gitproto.NewPusher(conn, adv, req.Verbose)
	// The pack goes with the first command. receive-pack keeps every object
	// it receives, so the remaining commands only move ref pointers.
	if err := pusher.PushObjects(ctx, commands[:1], store, hashes); err != nil {
		// The target may have taken the pack and the ref even though the
		// response was lost.
		if out.Refs = landedRefs(ctx, req, commands[:1], 0); out.Refs > 0 {
			out.Objects = len(hashes)
		}
		return out, fmt.Errorf("push %s: %w", commands[0].Name, err)
	}
	out.Objects = len(hashes)
	if len(commands) > 1 {
		if err := pusher.PushCommands(ctx, commands[1:]); err != nil {
			out.Refs = landedRefs(ctx, req, commands, 1)
			return out, fmt.Errorf("push refs: %w", err)
		}
	}
	out.Refs = len(commands)
	return out, nil
}

// attestationsToKeep returns the attestation tags the target holds at
// another tag object that tags the same commit as the one in local. `git
// tag -s` puts a new timestamp in every signature, so a rerun mints a new
// tag object for an unchanged tip, and the one an earlier run pushed still
// attests it. A tag that names another commit, or is not an annotated tag,
// is left out, so the push refuses it.
func attestationsToKeep(ctx context.Context, req Request, store storer.EncodedObjectStorer, local, remote map[plumbing.ReferenceName]plumbing.Hash) (map[plumbing.ReferenceName]plumbing.Hash, error) {
	var differ []plumbing.ReferenceName
	for name, hash := range local {
		if existing, ok := remote[name]; ok && existing != hash && strings.HasPrefix(name.String(), attestationTagPrefix) {
			differ = append(differ, name)
		}
	}
	kept := make(map[plumbing.ReferenceName]plumbing.Hash, len(differ))
	if len(differ) == 0 {
		return kept, nil
	}
	peeled, err := targetPeeledTags(ctx, req)
	if err != nil {
		return nil, err
	}
	for _, name := range differ {
		tag, err := object.GetTag(store, local[name])
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		if target, ok := peeled[name]; ok && target == tag.Target {
			kept[name] = remote[name]
		}
	}
	return kept, nil
}

// targetPeeledTags returns the object each annotated tag on the target
// points at. receive-pack advertises no peeled values, so this reads the
// upload-pack advertisement, which does.
func targetPeeledTags(ctx context.Context, req Request) (map[plumbing.ReferenceName]plumbing.Hash, error) {
	conn, err := newTargetConn(req)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	adv, err := gitproto.AdvertisedRefsV1(ctx, conn, transport.UploadPackService)
	if err != nil {
		return nil, fmt.Errorf("list target tags: %w", err)
	}
	peeled := make(map[plumbing.ReferenceName]plumbing.Hash)
	for _, ref := range adv.References {
		if name, ok := strings.CutSuffix(ref.Name().String(), "^{}"); ok {
			peeled[plumbing.ReferenceName(name)] = ref.Hash()
		}
	}
	return peeled, nil
}

// landedRefs counts the commands the target now holds, after a push that
// failed. A failed push may still have landed some of them: PushCommands
// splits a large push into several requests, and a lost response says
// nothing of what the target applied. known is how many are known to have
// landed, returned when the target cannot be read again.
func landedRefs(ctx context.Context, req Request, commands []gitproto.PushCommand, known int) int {
	conn, adv, err := openTarget(ctx, req)
	if err != nil {
		return known
	}
	defer conn.Close()
	remote, err := targetRefs(adv)
	if err != nil {
		return known
	}
	landed := 0
	for _, c := range commands {
		if remote[c.Name] == c.New {
			landed++
		}
	}
	return max(landed, known)
}

func targetRefs(adv *packp.AdvRefs) (map[plumbing.ReferenceName]plumbing.Hash, error) {
	refs, _, err := gitproto.AdvRefsToSlice(adv)
	if err != nil {
		return nil, fmt.Errorf("decode target refs: %w", err)
	}
	return gitproto.RefHashMap(refs), nil
}

// planPush lists the ref creations that publish every ref in local on the
// target. A ref the target already has at the same object is left out, so a
// rerun after a failed push resumes it. A ref the target has at another
// object fails the push, since the conversion never replaces target history,
// unless kept holds that object for the ref (see attestationsToKeep). head
// goes first, because a host that has no default branch yet takes the first
// branch pushed to it.
func planPush(local, remote, kept map[plumbing.ReferenceName]plumbing.Hash, head plumbing.ReferenceName) ([]gitproto.PushCommand, error) {
	names := make([]plumbing.ReferenceName, 0, len(local))
	var conflicts []string
	for name, hash := range local {
		existing, ok := remote[name]
		switch {
		case !ok:
			names = append(names, name)
		case existing == hash:
		case kept[name] == existing:
		default:
			conflicts = append(conflicts, fmt.Sprintf("%s (%s)", name, existing))
		}
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return nil, fmt.Errorf("target already has %s at other objects; convert-sha256 only creates refs", strings.Join(conflicts, ", "))
	}
	sort.Slice(names, func(i, j int) bool {
		if (names[i] == head) != (names[j] == head) {
			return names[i] == head
		}
		return names[i] < names[j]
	})
	commands := make([]gitproto.PushCommand, 0, len(names))
	for _, name := range names {
		commands = append(commands, gitproto.PushCommand{Name: name, Old: plumbing.ZeroHash, New: local[name]})
	}
	return commands, nil
}

// localRefs returns every hash ref in store. HEAD is symbolic and skipped.
func localRefs(store storer.ReferenceStorer) (map[plumbing.ReferenceName]plumbing.Hash, error) {
	iter, err := store.IterReferences()
	if err != nil {
		return nil, fmt.Errorf("list converted refs: %w", err)
	}
	refs := map[plumbing.ReferenceName]plumbing.Hash{}
	err = iter.ForEach(func(r *plumbing.Reference) error {
		if r.Type() == plumbing.HashReference && r.Name() != plumbing.HEAD {
			refs[r.Name()] = r.Hash()
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list converted refs: %w", err)
	}
	return refs, nil
}

// allObjects returns the hash of every object in store. The converted
// repository holds only what the conversion wrote, so all of it is pushed.
func allObjects(store storer.EncodedObjectStorer) ([]plumbing.Hash, error) {
	iter, err := store.IterEncodedObjects(plumbing.AnyObject)
	if err != nil {
		return nil, fmt.Errorf("list converted objects: %w", err)
	}
	var hashes []plumbing.Hash
	err = iter.ForEach(func(o plumbing.EncodedObject) error {
		hashes = append(hashes, o.Hash())
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list converted objects: %w", err)
	}
	if len(hashes) == 0 {
		return nil, errors.New("converted repository holds no objects")
	}
	return hashes, nil
}

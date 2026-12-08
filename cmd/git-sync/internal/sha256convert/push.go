package sha256convert

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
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

// pushConverted pushes every ref of the converted repository, and every
// object in it, to req.TargetURL. It returns how many refs it updated and
// how many objects it sent. signed says the run minted attestation tags.
func pushConverted(ctx context.Context, req Request, store storer.Storer, head plumbing.ReferenceName, signed bool) (int, int, error) {
	conn, adv, err := openTarget(ctx, req)
	if err != nil {
		return 0, 0, err
	}
	defer conn.Close()

	remote, err := targetRefs(adv)
	if err != nil {
		return 0, 0, err
	}
	local, err := localRefs(store)
	if err != nil {
		return 0, 0, err
	}
	commands, err := planPush(local, remote, head, signed)
	if err != nil || len(commands) == 0 {
		return 0, 0, err
	}
	hashes, err := allObjects(store)
	if err != nil {
		return 0, 0, err
	}

	pusher := gitproto.NewPusher(conn, adv, req.Verbose)
	// The pack goes with the first command. receive-pack keeps every object
	// it receives, so the remaining commands only move ref pointers.
	if err := pusher.PushObjects(ctx, commands[:1], store, hashes); err != nil {
		return 0, 0, fmt.Errorf("push %s: %w", commands[0].Name, err)
	}
	if len(commands) > 1 {
		if err := pusher.PushCommands(ctx, commands[1:]); err != nil {
			return landedRefs(ctx, req, commands), len(hashes), fmt.Errorf("push refs: %w", err)
		}
	}
	return len(commands), len(hashes), nil
}

// landedRefs counts the commands the target now holds. PushCommands splits
// a large push into several requests, so some may have landed before the
// one that failed. When the target cannot be read again, only the first
// command, which carried the pack, is known to have landed.
func landedRefs(ctx context.Context, req Request, commands []gitproto.PushCommand) int {
	conn, adv, err := openTarget(ctx, req)
	if err != nil {
		return 1
	}
	defer conn.Close()
	remote, err := targetRefs(adv)
	if err != nil {
		return 1
	}
	landed := 0
	for _, c := range commands {
		if remote[c.Name] == c.New {
			landed++
		}
	}
	return max(landed, 1)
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
// object fails the push, since the conversion never replaces target history.
// The exception is an attestation tag when signed is set. `git tag -s` puts
// a new timestamp in every signature, so a rerun mints a new tag object for
// the same tip, and the one an earlier run pushed is kept. head goes first,
// because a host that has no default branch yet takes the first branch
// pushed to it.
func planPush(local, remote map[plumbing.ReferenceName]plumbing.Hash, head plumbing.ReferenceName, signed bool) ([]gitproto.PushCommand, error) {
	names := make([]plumbing.ReferenceName, 0, len(local))
	var conflicts []string
	for name, hash := range local {
		existing, ok := remote[name]
		switch {
		case !ok:
			names = append(names, name)
		case existing == hash:
		case signed && strings.HasPrefix(name.String(), attestationTagPrefix):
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

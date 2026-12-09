package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/transport"
)

// PeeledTags returns the object each annotated tag under prefix points at on
// the remote, read from upload-pack. A lightweight tag has no entry.
//
// It asks for protocol v2, as ListSourceRefs does, and reads the peeled
// attribute of ls-refs. A remote that answers with a v0/v1 advertisement
// is read from its name^{} lines instead. receive-pack advertises no peeled
// values, so a push cannot learn them from its own advertisement.
func PeeledTags(ctx context.Context, conn Conn, prefix string) (map[plumbing.ReferenceName]plumbing.Hash, error) {
	data, err := RequestInfoRefs(ctx, conn, transport.UploadPackService, GitProtocolV2)
	if err != nil {
		return nil, err
	}
	caps, err := DecodeV2Capabilities(bytes.NewReader(data))
	if err != nil {
		adv, err := decodeV1AdvRefs(data)
		if err != nil {
			return nil, err
		}
		return peeledFromAdv(adv, prefix), nil
	}
	if !caps.Supports("ls-refs") {
		return nil, errors.New("remote does not advertise the protocol v2 ls-refs command")
	}
	if err := ValidateObjectFormat(caps.ObjectFormat()); err != nil {
		return nil, err
	}
	body, err := encodeV2Command("ls-refs", caps, &packp.LsRefsArgs{Peel: true, RefPrefixes: []string{prefix}})
	if err != nil {
		return nil, err
	}
	resp, err := PostRPC(ctx, conn, transport.UploadPackService, body, true, "upload-pack ls-refs")
	if err != nil {
		return nil, err
	}
	return decodeV2Peeled(bytes.NewReader(resp), prefix)
}

func peeledFromAdv(adv *packp.AdvRefs, prefix string) map[plumbing.ReferenceName]plumbing.Hash {
	peeled := make(map[plumbing.ReferenceName]plumbing.Hash)
	for _, ref := range adv.References {
		name, ok := strings.CutSuffix(ref.Name().String(), "^{}")
		if ok && strings.HasPrefix(name, prefix) {
			peeled[plumbing.ReferenceName(name)] = ref.Hash()
		}
	}
	return peeled
}

// decodeV2Peeled reads the peeled attribute of each ref line in an ls-refs
// response, as in "<oid> refs/tags/v1 peeled:<oid>".
func decodeV2Peeled(r io.Reader, prefix string) (map[plumbing.ReferenceName]plumbing.Hash, error) {
	reader := NewPacketReader(r)
	peeled := make(map[plumbing.ReferenceName]plumbing.Hash)
	for {
		kind, payload, err := reader.ReadPacket()
		if err != nil {
			return nil, err
		}
		if kind == PacketFlush {
			return peeled, nil
		}
		if kind != PacketData {
			return nil, fmt.Errorf("unexpected packet type %v in ls-refs response", kind)
		}
		fields := strings.Fields(string(payload))
		if len(fields) < 2 {
			return nil, fmt.Errorf("malformed ls-refs response line %q", payload)
		}
		if !strings.HasPrefix(fields[1], prefix) {
			continue
		}
		for _, attr := range fields[2:] {
			if hex, ok := strings.CutPrefix(attr, "peeled:"); ok {
				h, ok := plumbing.FromHex(hex)
				if !ok {
					return nil, fmt.Errorf("malformed peeled value in ls-refs response line %q", payload)
				}
				peeled[plumbing.ReferenceName(fields[1])] = h
			}
		}
	}
}

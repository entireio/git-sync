package gitproto

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp/sideband"
	"github.com/go-git/go-git/v6/plumbing/transport"
)

// RecommendedMaxHaves is the cap to give RefService.MaxHaves when a target
// holds so many refs that offering them all slows the source down. It is the
// limit git fetch uses. Each have costs the source a lookup before it sends
// the first pack byte, and a have the source does not share costs it a
// lookup for nothing.
//
// A cap is a trade. The source resends whatever only the haves past the cap
// would have covered, so the cap is off unless a caller sets it.
const RecommendedMaxHaves = 256

// LimitHaves returns the haves a fetch offers out of haves: in their order,
// without the zero hash and without repeats. With maxHaves above zero it
// returns at most that many. It never writes to haves.
func LimitHaves(haves []plumbing.Hash, maxHaves int) []plumbing.Hash {
	size := len(haves)
	if maxHaves > 0 {
		size = min(size, maxHaves)
	}
	seen := make(map[plumbing.Hash]struct{}, size)
	out := make([]plumbing.Hash, 0, size)
	for _, h := range haves {
		if maxHaves > 0 && len(out) == maxHaves {
			break
		}
		if h.IsZero() {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	return out
}

// v2FetchRequest is a protocol v2 fetch as git-sync sends it.
type v2FetchRequest struct {
	wants []plumbing.Hash
	// haves are offered in this order. RefService.MaxHaves may already have
	// cut the list short, so put first the ones the source most likely
	// shares.
	haves      []plumbing.Hash
	filter     packp.Filter
	includeTag bool
	thin       bool
	verbose    bool
}

// fetchV2 sends a protocol v2 fetch as one request that ends in "done" and
// returns the pack the source sends, demultiplexed. The caller closes it.
//
// The haves all go in that one request rather than in rounds. A source
// says it is ready once every want reaches a have it shares, and then
// leaves out only what those haves cover. git fetch offers its commits
// newest first, so the recent ones are in by then. git-sync offers ref tips
// in no such order, so a tip the new history merged in may not be offered
// yet, and the source would send its history again.
func fetchV2(ctx context.Context, conn Conn, caps *V2Capabilities, req v2FetchRequest) (io.ReadCloser, error) {
	pack, resp, err := fetchV2Response(ctx, conn, caps, req)
	if err != nil {
		return nil, err
	}
	return &wrappedRC{Reader: pack, Closer: resp}, nil
}

// fetchV2Response is fetchV2 that also returns the response the pack is read
// from. The pack stops at the flush that ends it. What the transport sends
// after that, such as a remote helper's response-end packet, is left in
// resp, so a caller that closes on success drains resp rather than the pack.
func fetchV2Response(ctx context.Context, conn Conn, caps *V2Capabilities, req v2FetchRequest) (pack io.Reader, resp io.ReadCloser, err error) {
	body, err := encodeV2Command("fetch", caps, &packp.FetchArgs{
		Wants:      req.wants,
		Haves:      LimitHaves(req.haves, 0),
		Done:       true,
		ThinPack:   req.thin,
		NoProgress: !req.verbose,
		IncludeTag: req.includeTag,
		OFSDelta:   true,
		Filter:     req.filter,
	})
	if err != nil {
		return nil, nil, err
	}
	rc, err := PostRPCStream(ctx, conn, transport.UploadPackService, body, true, "upload-pack fetch")
	if err != nil {
		return nil, nil, err
	}
	br := bufio.NewReaderSize(rc, 64<<10)
	buffered := &bufferedReadCloser{Reader: br, Closer: rc}
	// Decode takes a response without a single byte for the answer to a
	// fetch without wants. This one had wants, so it was cut short.
	if _, err := br.Peek(1); errors.Is(err, io.EOF) {
		_ = buffered.Close()
		return nil, nil, fetchResponseError(io.ErrUnexpectedEOF)
	}
	var out packp.FetchOutput
	if err := out.Decode(buffered); err != nil {
		_ = buffered.Close()
		return nil, nil, fetchResponseError(err)
	}
	if !out.Packfile {
		_ = buffered.Close()
		return nil, nil, errors.New("protocol v2 fetch response ended without packfile after done")
	}

	demux := sideband.NewDemuxer(sideband.Sideband64k, buffered)
	demux.Progress = progressSink(req.verbose, "source: ", conn.ProgressWriter())
	return demux, buffered, nil
}

// fetchResponseError maps an error from FetchOutput.Decode. An ERR line
// becomes a remoteError.
func fetchResponseError(err error) error {
	var errLine *pktline.ErrorLine
	if errors.As(err, &errLine) {
		return remoteError(errLine.Text)
	}
	return fmt.Errorf("decode protocol v2 fetch response: %w", err)
}

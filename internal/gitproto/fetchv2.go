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
	"github.com/go-git/go-git/v6/storage/memory"
	xtransport "github.com/go-git/go-git/v6/x/plumbing/transport"
)

// MaxHaves is the most haves a single fetch offers the source, however many
// refs the target holds. Each have costs the source a lookup before it sends
// the first pack byte, and a have the source does not share costs it a
// lookup for nothing.
//
// It matches the number of unacknowledged haves after which git stops
// negotiating and accepts a larger pack. A caller that orders its haves by
// how likely the source is to share them loses little to the cap.
const MaxHaves = 256

// limitHaves returns haves in their order, without the zero hash and
// without repeats, and at most MaxHaves of them. It never writes to haves.
func limitHaves(haves []plumbing.Hash) []plumbing.Hash {
	seen := make(map[plumbing.Hash]struct{}, min(len(haves), MaxHaves))
	out := make([]plumbing.Hash, 0, min(len(haves), MaxHaves))
	for _, h := range haves {
		if len(out) == MaxHaves {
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

// v2Session carries the fetch commands of one protocol v2 negotiation.
type v2Session interface {
	// command sends one encoded command and returns its response. A
	// response the caller has to close implements io.Closer. Otherwise it
	// belongs to the session and stays open for the next command.
	command(ctx context.Context, body []byte) (io.Reader, error)
	// Close ends the session.
	Close() error
}

// statelessV2Session sends each command as a request of its own, as smart
// HTTP and remote helpers do. The server remembers nothing between them.
type statelessV2Session struct {
	conn Conn
}

func (s statelessV2Session) command(ctx context.Context, body []byte) (io.Reader, error) {
	rc, err := PostRPCStream(ctx, s.conn, transport.UploadPackService, body, true, "upload-pack fetch")
	if err != nil {
		return nil, err
	}
	return &bufferedReadCloser{Reader: bufio.NewReaderSize(rc, 64<<10), Closer: rc}, nil
}

func (statelessV2Session) Close() error { return nil }

// v2FetchRequest is a protocol v2 fetch as git-sync sends it.
type v2FetchRequest struct {
	wants []plumbing.Hash
	// haves are offered in this order. Put first the ones the source most
	// likely shares.
	haves      []plumbing.Hash
	filter     packp.Filter
	includeTag bool
	thin       bool
	verbose    bool
}

// fetchV2 negotiates a protocol v2 fetch in rounds and returns the pack the
// source sends, demultiplexed. The caller closes it.
//
// A round offers a batch of haves without "done", and the source answers
// with the haves it shares. The rounds end when the source says it is
// ready to send the pack, when the haves run out, or when too many in a row
// went unacknowledged. Only then does a round say "done".
func fetchV2(ctx context.Context, conn Conn, caps *V2Capabilities, req v2FetchRequest) (io.ReadCloser, error) {
	// Over ssh every round goes to the same upload-pack. Smart HTTP and
	// remote helpers send each round as a request of its own.
	var session v2Session = statelessV2Session{conn: conn}
	if sshConn, ok := conn.(*SSHConn); ok {
		sshSession, err := sshConn.openUploadPackV2(ctx)
		if err != nil {
			return nil, err
		}
		session = sshSession
	}
	round := func(args *packp.FetchArgs) (*packp.FetchOutput, io.Reader, error) {
		args.ThinPack = req.thin
		args.NoProgress = !req.verbose
		return fetchRoundV2(ctx, session, caps, args)
	}

	xreq := &transport.FetchRequest{
		Wants:       req.wants,
		Haves:       limitHaves(req.haves),
		Filter:      req.filter,
		IncludeTags: req.includeTag,
	}
	// NegotiateV2 only reads the storer when it deepens a shallow fetch or
	// the source sends shallow lines, which it checks against the storer's
	// object format.
	st := memory.NewStorage(memory.WithObjectFormat(caps.ObjectFormat()))
	_, packReader, err := xtransport.NegotiateV2(ctx, st, xreq, round)
	if errors.Is(err, transport.ErrNoChange) {
		// The target holds every want already. NegotiateV2 then sends
		// nothing, but a relay still pushes the refs with the empty pack
		// the source sends for such a request.
		var out *packp.FetchOutput
		out, packReader, err = round(&packp.FetchArgs{
			Wants:      xreq.Wants,
			Haves:      xreq.Haves,
			Done:       true,
			OFSDelta:   true,
			IncludeTag: xreq.IncludeTags,
			Filter:     xreq.Filter,
		})
		if err == nil && !out.Packfile {
			closeRound(packReader)
			err = errors.New("protocol v2 fetch response ended without packfile after done")
		}
	}
	if err != nil {
		return nil, errors.Join(err, session.Close())
	}

	demux := sideband.NewDemuxer(sideband.Sideband64k, packReader)
	demux.Progress = progressSink(req.verbose, "source: ", conn.ProgressWriter())
	return &wrappedRC{Reader: demux, Closer: v2PackCloser{pack: packReader, session: session}}, nil
}

// fetchRoundV2 sends one fetch command and reads its response up to the
// packfile section, or to its end when it has none.
func fetchRoundV2(ctx context.Context, session v2Session, caps *V2Capabilities, args *packp.FetchArgs) (*packp.FetchOutput, io.Reader, error) {
	body, err := encodeV2Command("fetch", caps, args)
	if err != nil {
		return nil, nil, err
	}
	r, err := session.command(ctx, body)
	if err != nil {
		return nil, nil, err
	}
	var out packp.FetchOutput
	if err := out.Decode(r); err != nil {
		if c, ok := r.(io.Closer); ok {
			_ = c.Close()
		}
		return nil, nil, fetchResponseError(err)
	}
	return &out, r, nil
}

// closeRound releases the response of a round that sent no pack.
func closeRound(r io.Reader) {
	if c, ok := r.(io.Closer); ok {
		_ = c.Close()
	}
}

// v2PackCloser closes the response that holds the pack and then the
// session it came from.
type v2PackCloser struct {
	pack    io.Reader
	session v2Session
}

func (c v2PackCloser) Close() error {
	var err error
	if closer, ok := c.pack.(io.Closer); ok {
		err = closer.Close()
	}
	return errors.Join(err, c.session.Close())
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

package gitproto

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp/sideband"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

// DesiredRef describes a single ref we want to fetch from source.
type DesiredRef struct {
	SourceRef  plumbing.ReferenceName
	TargetRef  plumbing.ReferenceName
	SourceHash plumbing.Hash
	IsTag      bool
}

// SupportsBootstrapBatch centralizes the source-side capability check for the
// batched bootstrap strategy.
func (s *RefService) SupportsBootstrapBatch() bool {
	return s != nil && s.Protocol == "v2" && s.V2Caps != nil && s.V2Caps.FetchSupports("filter")
}

// ObjectBudget is implemented by stores that cap how many objects a single
// fetch may add to them. FetchToStore resets the budget before it streams, so
// the cap applies per fetch rather than cumulatively.
//
// That distinction matters because a store outlives a single fetch: the
// materialized strategy refills tag objects into the same store the closure was
// fetched into, and does so with no "have" lines, so the source resends objects
// the store already holds. Counting those against a cumulative budget would
// fail a run whose distinct object count is comfortably within the limit.
type ObjectBudget interface {
	ResetObjectBudget()
}

// FetchToStore fetches objects from source into the given store, using the
// appropriate protocol version.
func (s *RefService) FetchToStore(
	ctx context.Context,
	store storer.Storer,
	conn Conn,
	desired map[plumbing.ReferenceName]DesiredRef,
	targetRefs map[plumbing.ReferenceName]plumbing.Hash,
) error {
	if b, ok := store.(ObjectBudget); ok {
		b.ResetObjectBudget()
	}
	var err error
	switch s.Protocol {
	case "v2":
		err = fetchToStoreV2(ctx, store, conn, s.V2Caps, desired, targetRefs, s.Verbose)
	case "v1":
		err = fetchToStoreV1(ctx, store, conn, s.V1Adv, desired, targetRefs, s.Verbose)
	default:
		return fmt.Errorf("unsupported source protocol %q", s.Protocol)
	}
	// If the context was canceled, surface that as the primary error — any
	// downstream parse/network failure is a side effect of cancellation and
	// would race with ctx.Err() depending on read timing.
	if err != nil && ctx.Err() != nil {
		// errors.Is sees NoErrAlreadyUpToDate through a join, and callers treat it as success.
		if errors.Is(err, git.NoErrAlreadyUpToDate) {
			return fmt.Errorf("fetch canceled: %w", ctx.Err())
		}
		return errors.Join(ctx.Err(), err)
	}
	return err
}

// FetchPack fetches a packfile from source and returns the pack stream as a reader.
// Caller must close the returned ReadCloser. With ThinPack set, the pack may
// be thin (see RefService.ThinPack).
func (s *RefService) FetchPack(
	ctx context.Context,
	conn Conn,
	desired map[plumbing.ReferenceName]DesiredRef,
	targetRefs map[plumbing.ReferenceName]plumbing.Hash,
) (io.ReadCloser, error) {
	switch s.Protocol {
	case "v2":
		return fetchPackV2(ctx, conn, s.V2Caps, desired, targetRefs, s.Verbose, s.ThinPack)
	case "v1":
		return fetchPackV1(ctx, conn, s.V1Adv, desired, targetRefs, s.Verbose, s.ThinPack)
	default:
		return nil, fmt.Errorf("unsupported source protocol %q", s.Protocol)
	}
}

// FetchCommitParents fetches a commit graph (v2 fetch with tree:0 filter) and
// extracts (commit -> parent hashes) directly from the pack stream
// without materializing the full object set into a store. Peak memory
// during this call is dominated by the result map plus a small fixed
// delta-resolution cache; no commit content is retained.
//
// Every want is served by one request, so planning many branches costs one
// round trip, not one per branch. Optional haves let the source skip commits
// already reachable from those hashes, which is valuable when planning later
// branches that share history with an already-planned trunk.
// Returns an empty map (not nil) when the source has no new commits.
func (s *RefService) FetchCommitParents(
	ctx context.Context,
	conn Conn,
	wants []plumbing.Hash,
	haves []plumbing.Hash,
) (parents map[plumbing.Hash][]plumbing.Hash, err error) {
	if s.Protocol != "v2" {
		return nil, errors.New("commit parents fetch requires protocol v2")
	}
	if !s.V2Caps.FetchSupports("filter") {
		return nil, errors.New("source does not advertise fetch filter support")
	}
	sortedWants := SortedUniqueHashes(wants)
	if len(sortedWants) == 0 {
		return map[plumbing.Hash][]plumbing.Hash{}, nil
	}

	sortedHaves := SortedUniqueHashes(haves)
	cmdArgs := make([]string, 0, 4+len(sortedWants)+len(sortedHaves))
	cmdArgs = append(cmdArgs,
		"ofs-delta",
		"no-progress",
		"filter tree:0",
	)
	for _, h := range sortedWants {
		cmdArgs = append(cmdArgs, "want "+h.String())
	}
	for _, h := range sortedHaves {
		cmdArgs = append(cmdArgs, "have "+h.String())
	}
	cmdArgs = append(cmdArgs, "done")

	body, err := EncodeCommand("fetch", s.V2Caps.RequestCapabilities(), cmdArgs)
	if err != nil {
		return nil, err
	}
	reader, err := PostRPCStream(ctx, conn, transport.UploadPackService, body, true, "upload-pack fetch")
	if err != nil {
		return nil, err
	}
	defer ioutil.CheckClose(reader, &err)

	parents = map[plumbing.Hash][]plumbing.Hash{}
	consumeErr := consumeV2FetchPack(reader, false, nil, func(packReader io.Reader) error {
		got, perr := ExtractCommitParents(packReader, s.ObjectFormat())
		if perr != nil {
			return perr
		}
		parents = got
		return nil
	})
	if consumeErr != nil {
		return nil, consumeErr
	}
	return parents, nil
}

// ObjectFormat returns the object format the source advertised, or
// UnsetObjectFormat when it advertised none (implicitly sha1). Anything that
// decodes the source's packs or object ids must use it.
func (s *RefService) ObjectFormat() formatcfg.ObjectFormat {
	switch s.Protocol {
	case "v2":
		return s.V2Caps.ObjectFormat()
	case "v1":
		return AdvRefsObjectFormat(s.V1Adv)
	}
	return formatcfg.UnsetObjectFormat
}

// Capabilities returns the sorted capability list for display.
func (s *RefService) Capabilities() []string {
	switch s.Protocol {
	case "v2":
		return s.V2Caps.SortedKeys()
	case "v1":
		return AdvRefsCaps(s.V1Adv)
	default:
		return nil
	}
}

// --- V2 fetch implementation ---

func fetchToStoreV2(
	ctx context.Context,
	store storer.Storer,
	conn Conn,
	caps *V2Capabilities,
	desired map[plumbing.ReferenceName]DesiredRef,
	targetRefs map[plumbing.ReferenceName]plumbing.Hash,
	verbose bool,
) (err error) {
	wants := collectWants(desired)
	haves := SortedUniqueHashes(refValues(targetRefs))
	if len(wants) == 0 {
		return git.NoErrAlreadyUpToDate
	}

	cmdArgs := make([]string, 0, len(wants)+len(haves)+4)
	// NOTE: no "thin-pack" argument. The pack is decoded into store, so it
	// must be self-contained.
	cmdArgs = append(cmdArgs, "ofs-delta")
	if !verbose {
		cmdArgs = append(cmdArgs, "no-progress")
	}
	for _, h := range wants {
		cmdArgs = append(cmdArgs, "want "+h.String())
	}
	for _, h := range haves {
		cmdArgs = append(cmdArgs, "have "+h.String())
	}
	cmdArgs = append(cmdArgs, "done")

	body, err := EncodeCommand("fetch", caps.RequestCapabilities(), cmdArgs)
	if err != nil {
		return err
	}
	reader, err := PostRPCStream(ctx, conn, transport.UploadPackService, body, true, "upload-pack fetch")
	if err != nil {
		return err
	}
	defer closeJoin(reader, &err)
	return storeV2FetchPack(store, reader, verbose, conn.ProgressWriter())
}

// maxTrailingResponseBytes bounds how much closeJoin reads past the pack. Only
// a flush or response-end packet should follow it.
const maxTrailingResponseBytes = 64 << 10

// closeJoin keeps the stream's close error. On success it first drains what
// follows the pack: closing with those bytes unwritten makes ssh or the
// remote helper die on EPIPE, which would fail a fetch that stored every
// object.
func closeJoin(c io.ReadCloser, err *error) {
	if *err == nil {
		//nolint:errcheck // a read error here also surfaces from Close
		_, _ = io.CopyN(io.Discard, c, maxTrailingResponseBytes)
	}
	if cerr := c.Close(); cerr != nil {
		*err = errors.Join(*err, cerr)
	}
}

func fetchPackV2(
	ctx context.Context,
	conn Conn,
	caps *V2Capabilities,
	desired map[plumbing.ReferenceName]DesiredRef,
	targetRefs map[plumbing.ReferenceName]plumbing.Hash,
	verbose bool,
	thin bool,
) (io.ReadCloser, error) {
	wants := collectWants(desired)
	haves := SortedUniqueHashes(refValues(targetRefs))
	if len(wants) == 0 {
		return nil, git.NoErrAlreadyUpToDate
	}

	cmdArgs := make([]string, 0, len(wants)+len(haves)+5)
	cmdArgs = append(cmdArgs, "ofs-delta")
	// A thin pack only where RefService.ThinPack allows one; otherwise the
	// pack stays self-contained, as a "no-thin" receive-pack requires.
	if thin {
		cmdArgs = append(cmdArgs, "thin-pack")
	}
	if !verbose {
		cmdArgs = append(cmdArgs, "no-progress")
	}
	// Only request include-tag if the server supports it (issue #6).
	if hasTag(desired) && caps.FetchSupports("include-tag") {
		cmdArgs = append(cmdArgs, "include-tag")
	}
	for _, h := range wants {
		cmdArgs = append(cmdArgs, "want "+h.String())
	}
	for _, h := range haves {
		cmdArgs = append(cmdArgs, "have "+h.String())
	}
	cmdArgs = append(cmdArgs, "done")

	body, err := EncodeCommand("fetch", caps.RequestCapabilities(), cmdArgs)
	if err != nil {
		return nil, err
	}
	reader, err := PostRPCStream(ctx, conn, transport.UploadPackService, body, true, "upload-pack fetch")
	if err != nil {
		return nil, err
	}
	packStream, err := openV2PackStream(reader, verbose, conn.ProgressWriter())
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	return packStream, nil
}

func storeV2FetchPack(store storer.Storer, r io.Reader, verbose bool, progressOut io.Writer) error {
	return consumeV2FetchPack(r, verbose, progressOut, func(packReader io.Reader) error {
		if err := packfile.UpdateObjectStorage(store, packReader); err != nil {
			return fmt.Errorf("update object storage: %w", err)
		}
		return nil
	})
}

// consumeV2FetchPack walks a protocol v2 fetch response envelope
// (acknowledgments / shallow-info / packfile sections) and hands the
// demuxed packfile stream to consumer. A response that ends without ever
// delivering a packfile is reported as io.ErrUnexpectedEOF rather than as
// silent success: by the time we reach here wants is non-empty (callers
// short-circuit the up-to-date case earlier), so the server owes us a
// packfile section. This mirrors the sibling openV2PackStream — previously a
// truncated or pack-less response let a fetch "succeed" having stored nothing.
func consumeV2FetchPack(
	r io.Reader,
	verbose bool,
	progressOut io.Writer,
	consumer func(io.Reader) error,
) error {
	reader := NewPacketReader(r)
	expectPackfile := false
	for {
		kind, payload, err := reader.ReadPacket()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if expectPackfile {
					return errors.New("expected packfile to be sent after 'ready'")
				}
				return io.ErrUnexpectedEOF
			}
			return fmt.Errorf("decode protocol v2 fetch response: %w", err)
		}
		switch kind {
		case PacketFlush:
			if expectPackfile {
				return errors.New("expected packfile to be sent after 'ready'")
			}
			return io.ErrUnexpectedEOF
		case PacketDelim, PacketResponseEnd:
			continue
		case PacketData:
			line := string(payload)
			if strings.HasPrefix(line, "ERR ") {
				return remoteError(line[4:])
			}
			switch line {
			case "packfile\n":
				demux := sideband.NewDemuxer(sideband.Sideband64k, reader.BufReader())
				demux.Progress = progressSink(verbose, "source: ", progressOut)
				return consumer(demux)
			case "acknowledgments\n":
				ready, err := skipV2Acknowledgments(reader)
				if err != nil {
					return err
				}
				expectPackfile = ready
			case "shallow-info\n":
				expectPackfile = true
				if err := SkipSection(reader); err != nil {
					return err
				}
			default:
				return fmt.Errorf("unexpected protocol v2 fetch section %q", strings.TrimSpace(line))
			}
		}
	}
}

func openV2PackStream(body io.ReadCloser, verbose bool, progressOut io.Writer) (io.ReadCloser, error) {
	reader := NewPacketReader(body)
	for {
		kind, payload, err := reader.ReadPacket()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, fmt.Errorf("decode protocol v2 fetch response: %w", err)
		}
		switch kind {
		case PacketFlush:
			return nil, io.ErrUnexpectedEOF
		case PacketDelim, PacketResponseEnd:
			continue
		case PacketData:
			line := string(payload)
			if strings.HasPrefix(line, "ERR ") {
				return nil, remoteError(line[4:])
			}
			switch line {
			case "packfile\n":
				demux := sideband.NewDemuxer(sideband.Sideband64k, reader.BufReader())
				demux.Progress = progressSink(verbose, "source: ", progressOut)
				return &wrappedRC{
					Reader: demux,
					Closer: body,
				}, nil
			case "acknowledgments\n":
				if _, err := skipV2Acknowledgments(reader); err != nil {
					return nil, err
				}
			case "shallow-info\n":
				if err := SkipSection(reader); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("unexpected protocol v2 fetch section %q", strings.TrimSpace(line))
			}
		}
	}
}

func skipV2Acknowledgments(reader *PacketReader) (bool, error) {
	ready := false
	for {
		kind, payload, err := reader.ReadPacket()
		if err != nil {
			return false, err
		}
		switch kind {
		case PacketFlush:
			if ready {
				return false, errors.New("expected packfile to be sent after 'ready'")
			}
			return false, errors.New("protocol v2 fetch response ended without packfile after acknowledgments")
		case PacketDelim:
			if !ready {
				return false, errors.New("unexpected delimiter in acknowledgments section without 'ready'")
			}
			return true, nil
		case PacketData:
			line := string(payload)
			switch {
			case line == "NAK\n", strings.HasPrefix(line, "ACK "):
				continue
			case line == "ready\n":
				ready = true
			default:
				return false, fmt.Errorf("unexpected acknowledgment line %q", strings.TrimSpace(line))
			}
		case PacketResponseEnd:
			return false, fmt.Errorf("unexpected packet type %v in acknowledgments section", kind)
		default:
			return false, fmt.Errorf("unexpected packet type %v in acknowledgments section", kind)
		}
	}
}

// --- V1 fetch implementation ---

// buildV1UploadPackBody encodes a v1 upload-pack request body for stateless-rpc HTTP.
func buildV1UploadPackBody(
	adv *packp.AdvRefs,
	desired map[plumbing.ReferenceName]DesiredRef,
	targetRefs map[plumbing.ReferenceName]plumbing.Hash,
	includeTags bool,
	verbose bool,
	thin bool,
) ([]byte, *capability.List, error) {
	wants := collectWants(desired)
	haves := SortedUniqueHashes(refValues(targetRefs))
	if len(wants) == 0 {
		return nil, nil, git.NoErrAlreadyUpToDate
	}

	req := &packp.UploadRequest{}
	req.Wants = wants
	if !verbose && adv.Capabilities.Supports(capability.NoProgress) {
		req.Capabilities.Set(capability.NoProgress)
	}
	if includeTags && adv.Capabilities.Supports(capability.IncludeTag) {
		req.Capabilities.Set(capability.IncludeTag)
	}
	// Prefer sideband64k over sideband (issue #4).
	if sb := PreferredSideband(&adv.Capabilities); sb != "" {
		req.Capabilities.Set(sb)
	}
	if adv.Capabilities.Supports(capability.OFSDelta) {
		req.Capabilities.Set(capability.OFSDelta)
	}
	// Declare the object-format the source advertised, as git's own client
	// does: a client that omits it is assumed to be sha1. git's upload-pack
	// does not check this on v0/v1 today, but a stricter server may.
	if format := AdvRefsObjectFormat(adv); format != formatcfg.UnsetObjectFormat {
		req.Capabilities.Set(capability.ObjectFormat, string(format))
	}
	// A thin pack only where RefService.ThinPack allows one and the source
	// offers it; otherwise the pack stays self-contained.
	if thin && adv.Capabilities.Supports(capability.ThinPack) {
		req.Capabilities.Set(capability.ThinPack)
	}

	var buf bytes.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, nil, fmt.Errorf("encode upload-request: %w", err)
	}
	uphav := &packp.UploadHaves{Haves: haves, Done: true}
	if err := uphav.Encode(&buf); err != nil {
		return nil, nil, fmt.Errorf("encode upload-haves: %w", err)
	}
	return buf.Bytes(), &req.Capabilities, nil
}

func fetchToStoreV1(
	ctx context.Context,
	store storer.Storer,
	conn Conn,
	adv *packp.AdvRefs,
	desired map[plumbing.ReferenceName]DesiredRef,
	targetRefs map[plumbing.ReferenceName]plumbing.Hash,
	verbose bool,
) (err error) {
	// the pack is decoded into store, so it must be self-contained
	body, caps, err := buildV1UploadPackBody(adv, desired, targetRefs, hasTag(desired), verbose, false)
	if err != nil {
		return err
	}
	reader, err := PostRPCStream(ctx, conn, transport.UploadPackService, body, false, "upload-pack fetch")
	if err != nil {
		return fmt.Errorf("source upload-pack: %w", err)
	}
	defer closeJoin(reader, &err)

	// Decode server response (ACK/NAK) then read pack with sideband demux.
	buffered := bufio.NewReader(reader)
	var srvResp packp.ServerResponse
	if decErr := srvResp.Decode(buffered); decErr != nil {
		return fmt.Errorf("decode server response: %w", decErr)
	}
	if drainErr := drainTrailingAcks(buffered); drainErr != nil {
		return fmt.Errorf("drain server response: %w", drainErr)
	}
	sbReader := buildSidebandReader(caps, buffered, progressSink(verbose, "source: ", conn.ProgressWriter()))
	if err := packfile.UpdateObjectStorage(store, sbReader); err != nil {
		return fmt.Errorf("update object storage: %w", err)
	}
	return nil
}

func fetchPackV1(
	ctx context.Context,
	conn Conn,
	adv *packp.AdvRefs,
	desired map[plumbing.ReferenceName]DesiredRef,
	targetRefs map[plumbing.ReferenceName]plumbing.Hash,
	verbose bool,
	thin bool,
) (io.ReadCloser, error) {
	body, caps, err := buildV1UploadPackBody(adv, desired, targetRefs, hasTag(desired), verbose, thin)
	if err != nil {
		return nil, err
	}
	reader, err := PostRPCStream(ctx, conn, transport.UploadPackService, body, false, "upload-pack fetch")
	if err != nil {
		return nil, fmt.Errorf("source upload-pack: %w", err)
	}

	buffered := bufio.NewReader(reader)
	var srvResp packp.ServerResponse
	if decErr := srvResp.Decode(buffered); decErr != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("decode server response: %w", decErr)
	}
	if drainErr := drainTrailingAcks(buffered); drainErr != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("drain server response: %w", drainErr)
	}
	return &wrappedRC{
		Reader: buildSidebandReader(caps, buffered, progressSink(verbose, "source: ", conn.ProgressWriter())),
		Closer: reader,
	}, nil
}

// drainTrailingAcks consumes the "ACK" and "NAK" pktlines left in the stream
// after ServerResponse.Decode, which stops after the first one. The remainder
// would otherwise be misread by the sideband demuxer as a frame on channel
// 'A' or 'N' ("unknown channel ACK"). git-sync sends every have and "done"
// in one request without multi_ack, and upload-pack answers that with more
// than one line in two cases:
//
//   - When no have is common, it sends a NAK for the haves and another for
//     "done".
//   - It ACKs every have while only one object is known to be common. A
//     commit whose child came earlier in the haves is already known, so it
//     is ACKed too. See get_common_commits() in upload-pack.c.
//
// A sideband frame's payload starts with its channel byte and a bare pack
// starts with "PACK", so neither is mistaken for one of these lines. A stream
// that runs out before a whole line can be peeked carries no line to drain,
// so we silently stop. The downstream consumer observes the same underlying
// read error on its first read.
func drainTrailingAcks(r *bufio.Reader) error {
	for {
		n := ackOrNakLen(r)
		if n == 0 {
			return nil
		}
		if _, err := r.Discard(n); err != nil {
			return fmt.Errorf("discard trailing ACK or NAK: %w", err)
		}
	}
}

// ackOrNakLen returns the length of the "ACK" or "NAK" pktline at the head of
// r, or 0 when r does not start with a whole one.
func ackOrNakLen(r *bufio.Reader) int {
	header, err := r.Peek(pktline.LenSize)
	if err != nil {
		return 0
	}
	n, err := pktline.ParseLength(header)
	if err != nil || n < pktline.LenSize+len("NAK") {
		return 0
	}
	line, err := r.Peek(n)
	if err != nil {
		return 0
	}
	payload := line[pktline.LenSize:]
	if !bytes.HasPrefix(payload, []byte("ACK ")) && !bytes.HasPrefix(payload, []byte("NAK")) {
		return 0
	}
	return n
}

// buildSidebandReader wraps a reader with sideband demuxing if the negotiated
// capabilities include sideband support. Delegates to PreferredSideband (issue #4).
func buildSidebandReader(caps *capability.List, reader io.Reader, progress sideband.Progress) io.Reader {
	sb := PreferredSideband(caps)
	if sb == "" {
		return reader
	}
	var t sideband.Type
	if sb == capability.Sideband64k {
		t = sideband.Sideband64k
	} else {
		t = sideband.Sideband
	}
	d := sideband.NewDemuxer(t, reader)
	d.Progress = progress
	return d
}

// --- helpers ---

func collectWants(desired map[plumbing.ReferenceName]DesiredRef) []plumbing.Hash {
	hashes := make([]plumbing.Hash, 0, len(desired))
	for _, ref := range desired {
		hashes = append(hashes, ref.SourceHash)
	}
	return SortedUniqueHashes(hashes)
}

func hasTag(desired map[plumbing.ReferenceName]DesiredRef) bool {
	for _, ref := range desired {
		if ref.IsTag {
			return true
		}
	}
	return false
}

func refValues(m map[plumbing.ReferenceName]plumbing.Hash) []plumbing.Hash {
	out := make([]plumbing.Hash, 0, len(m))
	for _, h := range m {
		if !h.IsZero() {
			out = append(out, h)
		}
	}
	return out
}

// SortedUniqueHashes deduplicates and sorts a hash slice.
func SortedUniqueHashes(input []plumbing.Hash) []plumbing.Hash {
	seen := make(map[plumbing.Hash]struct{}, len(input))
	out := make([]plumbing.Hash, 0, len(input))
	for _, h := range input {
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	plumbing.HashesSort(out)
	return out
}

type wrappedRC struct {
	io.Reader
	io.Closer
}

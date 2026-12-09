package gitproto

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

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

	args := &packp.FetchArgs{
		Wants:      sortedWants,
		Haves:      SortedUniqueHashes(haves),
		Done:       true,
		NoProgress: true,
		OFSDelta:   true,
		Filter:     packp.FilterTreeDepth(0),
	}
	body, err := encodeV2Command("fetch", s.V2Caps, args)
	if err != nil {
		return nil, err
	}
	reader, err := PostRPCStream(ctx, conn, transport.UploadPackService, body, true, "upload-pack fetch")
	if err != nil {
		return nil, err
	}
	defer ioutil.CheckClose(reader, &err)

	pack, err := readV2FetchResponse(reader, false, nil)
	if err != nil {
		return nil, err
	}
	return ExtractCommitParents(pack, s.ObjectFormat())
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

	// No thin pack. The pack is decoded into store, so it must be
	// self-contained.
	args := &packp.FetchArgs{
		Wants:      wants,
		Haves:      haves,
		Done:       true,
		NoProgress: !verbose,
		OFSDelta:   true,
	}
	body, err := encodeV2Command("fetch", caps, args)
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

	args := &packp.FetchArgs{
		Wants: wants,
		Haves: haves,
		Done:  true,
		// A thin pack only where RefService.ThinPack allows one. Otherwise
		// the pack stays self-contained, as a "no-thin" receive-pack requires.
		ThinPack:   thin,
		NoProgress: !verbose,
		// Only request include-tag if the server supports it (issue #6).
		IncludeTag: hasTag(desired) && caps.FetchSupports("include-tag"),
		OFSDelta:   true,
	}
	body, err := encodeV2Command("fetch", caps, args)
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
	pack, err := readV2FetchResponse(r, verbose, progressOut)
	if err != nil {
		return err
	}
	if err := packfile.UpdateObjectStorage(store, pack); err != nil {
		return fmt.Errorf("update object storage: %w", err)
	}
	return nil
}

func openV2PackStream(body io.ReadCloser, verbose bool, progressOut io.Writer) (io.ReadCloser, error) {
	pack, err := readV2FetchResponse(body, verbose, progressOut)
	if err != nil {
		return nil, err
	}
	return &wrappedRC{Reader: pack, Closer: body}, nil
}

// readV2FetchResponse reads a protocol v2 fetch response up to its packfile
// section and returns the demultiplexed pack stream. Every caller has wants,
// so the server owes a pack. A response that ends without one is an error,
// not a fetch that succeeds having stored nothing.
func readV2FetchResponse(r io.Reader, verbose bool, progressOut io.Writer) (io.Reader, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var out packp.FetchOutput
	if err := out.Decode(br); err != nil {
		return nil, fetchResponseError(err)
	}
	if !out.Packfile {
		if out.Acknowledgments != nil {
			return nil, errors.New("protocol v2 fetch response ended without packfile after acknowledgments")
		}
		return nil, io.ErrUnexpectedEOF
	}
	demux := sideband.NewDemuxer(sideband.Sideband64k, br)
	demux.Progress = progressSink(verbose, "source: ", progressOut)
	return demux, nil
}

// fetchResponseError maps an error from FetchOutput.Decode. An ERR line
// becomes a remoteError. FetchOutput.Decode reports a response cut short
// inside a section as a bare io.EOF, which would read as a clean end, so it
// becomes io.ErrUnexpectedEOF.
func fetchResponseError(err error) error {
	var errLine *pktline.ErrorLine
	switch {
	case errors.As(err, &errLine):
		return remoteError(errLine.Text)
	case errors.Is(err, io.EOF):
		return io.ErrUnexpectedEOF
	default:
		return fmt.Errorf("decode protocol v2 fetch response: %w", err)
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
	// Decode stops after the first ACK or NAK. Read the rest, or the
	// sideband demuxer would take them for frames. The request said "done",
	// so the pack follows and DecodeUntilPack does not wait for more input.
	if drainErr := srvResp.DecodeUntilPack(buffered); drainErr != nil {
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
	// See fetchToStoreV1.
	if drainErr := srvResp.DecodeUntilPack(buffered); drainErr != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("drain server response: %w", drainErr)
	}
	return &wrappedRC{
		Reader: buildSidebandReader(caps, buffered, progressSink(verbose, "source: ", conn.ProgressWriter())),
		Closer: reader,
	}, nil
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

package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp/sideband"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage/memory"
)

const refsHeadsMain = "refs/heads/main"

func TestCapabilities(t *testing.T) {
	// v2 protocol
	v2Caps := &V2Capabilities{
		Caps: map[string]string{
			"fetch":   "shallow",
			"ls-refs": "",
			"agent":   "git/test",
		},
	}
	rs := &RefService{Protocol: "v2", V2Caps: v2Caps}
	got := rs.Capabilities()
	if len(got) != 3 {
		t.Fatalf("v2 Capabilities() returned %d items, want 3", len(got))
	}
	// Should be sorted.
	if got[0] != "agent=git/test" {
		t.Errorf("v2 Capabilities()[0] = %q, want %q", got[0], "agent=git/test")
	}

	// v1 protocol
	adv := &packp.AdvRefs{}
	adv.Capabilities.Set(capability.OFSDelta)
	rs = &RefService{Protocol: "v1", V1Adv: adv}
	got = rs.Capabilities()
	if len(got) == 0 {
		t.Fatal("v1 Capabilities() returned empty list")
	}

	// unknown protocol
	rs = &RefService{Protocol: "v99"}
	got = rs.Capabilities()
	if got != nil {
		t.Errorf("unknown protocol Capabilities() = %v, want nil", got)
	}
}

func TestSupportsBootstrapBatch(t *testing.T) {
	if (&RefService{Protocol: "v1"}).SupportsBootstrapBatch() {
		t.Fatal("v1 service should not support bootstrap batching")
	}
	if (&RefService{
		Protocol: "v2",
		V2Caps:   &V2Capabilities{Caps: map[string]string{"fetch": "shallow"}},
	}).SupportsBootstrapBatch() {
		t.Fatal("v2 service without filter should not support bootstrap batching")
	}
	if !(&RefService{
		Protocol: "v2",
		V2Caps:   &V2Capabilities{Caps: map[string]string{"fetch": "filter"}},
	}).SupportsBootstrapBatch() {
		t.Fatal("v2 service with filter should support bootstrap batching")
	}
}

func TestBuildSidebandReader(t *testing.T) {
	data := "hello world"
	reader := bytes.NewBufferString(data)

	// No sideband support -- should return the original reader.
	caps := &capability.List{}
	got := buildSidebandReader(caps, reader, nil)
	if got != reader {
		t.Error("expected original reader when no sideband capability")
	}

	// With Sideband64k -- should return a demuxer (different reader).
	caps = &capability.List{}
	caps.Set(capability.Sideband64k)
	got = buildSidebandReader(caps, reader, nil)
	if got == reader {
		t.Error("expected wrapped reader when Sideband64k is set")
	}

	// With Sideband (not 64k) -- should return a demuxer.
	caps = &capability.List{}
	caps.Set(capability.Sideband)
	got = buildSidebandReader(caps, reader, nil)
	if got == reader {
		t.Error("expected wrapped reader when Sideband is set")
	}
}

func TestBuildSidebandReaderWithProgress(t *testing.T) {
	reader := bytes.NewBufferString("test")
	caps := &capability.List{}
	caps.Set(capability.Sideband64k)
	var progress sideband.Progress = io.Discard
	got := buildSidebandReader(caps, reader, progress)
	if got == reader {
		t.Error("expected wrapped reader when sideband capability is set")
	}
}

func TestWrappedRCClose(t *testing.T) {
	// wrappedRC should close the underlying closer.
	called := false
	rc := &wrappedRC{
		Closer: closerFunc(func() error {
			called = true
			return nil
		}),
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	if !called {
		t.Error("underlying closer was not called")
	}
}

// trailingBody fails Close when bytes are left unread, like ssh or the remote
// helper exiting on EPIPE when the stream is closed before its last write.
type trailingBody struct {
	*strings.Reader
}

func (b trailingBody) Close() error {
	if b.Len() > 0 {
		return errors.New("signal: broken pipe")
	}
	return nil
}

func TestCloseJoinDrainsTrailingBytesOnSuccess(t *testing.T) {
	t.Parallel()

	var err error
	closeJoin(trailingBody{strings.NewReader("00000002")}, &err)
	if err != nil {
		t.Fatalf("closeJoin error = %v, want nil", err)
	}
}

func TestCloseJoinKeepsCloseErrorOnFailure(t *testing.T) {
	t.Parallel()

	fetchErr := errors.New("update object storage: empty packfile")
	err := fetchErr
	closeJoin(trailingBody{strings.NewReader("remaining")}, &err)
	if !errors.Is(err, fetchErr) || !strings.Contains(err.Error(), "broken pipe") {
		t.Fatalf("closeJoin error = %v, want fetch error joined with close error", err)
	}
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

type blockingPacketBody struct {
	ctx         context.Context
	startedRead chan<- struct{}
	first       []byte
	stage       int
	closed      bool
}

func (b *blockingPacketBody) Read(p []byte) (int, error) {
	switch b.stage {
	case 0:
		b.stage = 1
		return copy(p, b.first), nil
	default:
		select {
		case b.startedRead <- struct{}{}:
		default:
		}
		<-b.ctx.Done()
		return 0, b.ctx.Err()
	}
}

func (b *blockingPacketBody) Close() error {
	b.closed = true
	return nil
}

type interruptedBody struct {
	data   []byte
	err    error
	offset int
	closed bool
}

func (b *interruptedBody) Read(p []byte) (int, error) {
	if b.offset < len(b.data) {
		n := copy(p, b.data[b.offset:])
		b.offset += n
		return n, nil
	}
	return 0, b.err
}

func (b *interruptedBody) Close() error {
	b.closed = true
	return nil
}

func TestDecodeV2LSRefs(t *testing.T) {
	// Build a valid ls-refs response:
	// Each line: "<hash> <refname>\n"
	wire := "" +
		FormatPktLine("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa refs/heads/main\n") +
		FormatPktLine("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb refs/heads/dev\n") +
		"0000" // flush

	refs, head, _, _, err := decodeV2LSRefs(bytes.NewReader([]byte(wire)))
	if err != nil {
		t.Fatalf("decodeV2LSRefs: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("expected 2 refs, got %d", len(refs))
	}
	if refs[0].Name().String() != refsHeadsMain {
		t.Errorf("refs[0].Name() = %q, want %q", refs[0].Name(), refsHeadsMain)
	}
	if refs[0].Hash().String() != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Errorf("refs[0].Hash() = %q", refs[0].Hash())
	}
	if refs[1].Name().String() != "refs/heads/dev" {
		t.Errorf("refs[1].Name() = %q, want %q", refs[1].Name(), "refs/heads/dev")
	}
	if head != "" {
		t.Errorf("head target = %q, want empty (no HEAD advertised)", head)
	}
}

func TestDecodeV2LSRefsHeadSymref(t *testing.T) {
	wire := "" +
		FormatPktLine("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa HEAD symref-target:refs/heads/main\n") +
		FormatPktLine("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa refs/heads/main\n") +
		"0000"
	refs, head, _, _, err := decodeV2LSRefs(bytes.NewReader([]byte(wire)))
	if err != nil {
		t.Fatalf("decodeV2LSRefs: %v", err)
	}
	// HEAD is consumed for its symref target and not emitted as a ref.
	if len(refs) != 1 {
		t.Fatalf("expected 1 ref (HEAD filtered), got %d", len(refs))
	}
	if refs[0].Name().String() != refsHeadsMain {
		t.Errorf("refs[0].Name() = %q, want refs/heads/main", refs[0].Name())
	}
	if head.String() != refsHeadsMain {
		t.Errorf("head target = %q, want refs/heads/main", head)
	}
}

func TestDecodeV2LSRefsSkipsUnbornLines(t *testing.T) {
	wire := "" +
		FormatPktLine("unborn HEAD symref-target:refs/heads/main\n") +
		FormatPktLine("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa refs/heads/main\n") +
		"0000"
	refs, head, unborn, _, err := decodeV2LSRefs(bytes.NewReader([]byte(wire)))
	if !unborn {
		t.Error("unborn = false, want true: the response carried an unborn HEAD line")
	}
	if err != nil {
		t.Fatalf("decodeV2LSRefs: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("expected 1 ref, got %d", len(refs))
	}
	if refs[0].Name().String() != refsHeadsMain {
		t.Errorf("refs[0].Name() = %q, want refs/heads/main", refs[0].Name())
	}
	if refs[0].Hash().IsZero() {
		t.Fatal("unborn line was decoded as a zero-hash ref")
	}
	if head != "" {
		t.Errorf("head target = %q, want empty", head)
	}
}

func TestDecodeV2LSRefsMalformed(t *testing.T) {
	// Line with only one field (no refname).
	wire := FormatPktLine("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n") + "0000"
	_, _, _, _, err := decodeV2LSRefs(bytes.NewReader([]byte(wire)))
	if err == nil {
		t.Fatal("expected error for malformed ls-refs line, got nil")
	}
}

// An unborn HEAD is the whole point of requesting the capability: the
// repository asserts it has no commits, which a caller may act on, while the
// symref target stays out of HeadTarget because that ref does not exist.
func TestDecodeV2LSRefsUnbornOnly(t *testing.T) {
	wire := FormatPktLine("unborn HEAD symref-target:refs/heads/main\n") + "0000"
	refs, head, unborn, _, err := decodeV2LSRefs(bytes.NewReader([]byte(wire)))
	if err != nil {
		t.Fatalf("decodeV2LSRefs: %v", err)
	}
	if len(refs) != 0 {
		t.Fatalf("expected 0 refs, got %d", len(refs))
	}
	if !unborn {
		t.Error("unborn = false, want true")
	}
	if head != "" {
		t.Errorf("head target = %q, want empty: an unborn target is not a ref that exists", head)
	}
}

// A response carrying no lines at all must NOT read as "the repository is
// empty" — that is the ambiguity the unborn capability exists to remove.
func TestDecodeV2LSRefsEmptyIsNotUnborn(t *testing.T) {
	refs, _, unborn, _, err := decodeV2LSRefs(bytes.NewReader([]byte("0000")))
	if err != nil {
		t.Fatalf("decodeV2LSRefs: %v", err)
	}
	if len(refs) != 0 {
		t.Fatalf("expected 0 refs, got %d", len(refs))
	}
	if unborn {
		t.Error("unborn = true for a response with no lines; silence must not assert emptiness")
	}
}

// The counterexample that makes unborn insufficient as evidence of emptiness:
// git emits the unborn line for ANY dangling HEAD, so a repository holding a
// branch reports it too. Reproduced against git 2.53 with a repo containing
// refs/heads/other and HEAD pointed at a never-created refs/heads/main.
// Decoding must report both facts and never let one imply the other.
func TestDecodeV2LSRefsUnbornCoexistsWithRefs(t *testing.T) {
	wire := "" +
		FormatPktLine("unborn HEAD symref-target:refs/heads/main\n") +
		FormatPktLine("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa refs/heads/other\n") +
		"0000"
	refs, head, unborn, _, err := decodeV2LSRefs(bytes.NewReader([]byte(wire)))
	if err != nil {
		t.Fatalf("decodeV2LSRefs: %v", err)
	}
	if !unborn {
		t.Error("unborn = false, want true")
	}
	if len(refs) != 1 || refs[0].Name().String() != "refs/heads/other" {
		t.Fatalf("expected refs/heads/other to survive alongside the unborn line, got %v", refs)
	}
	if head != "" {
		t.Errorf("head target = %q, want empty: refs/heads/main does not exist", head)
	}
}

func TestBufReader(t *testing.T) {
	input := bytes.NewBufferString("test data")
	pr := NewPacketReader(input)
	br := pr.BufReader()
	if br == nil {
		t.Fatal("BufReader() returned nil")
	}
}

func TestFetchToStoreUnsupportedProtocol(t *testing.T) {
	rs := &RefService{Protocol: "v99"}
	err := rs.FetchToStore(t.Context(), nil, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for unsupported protocol")
	}
}

func TestFetchToStoreCanceledNoWantsReportsCancel(t *testing.T) {
	for _, proto := range []string{"v1", "v2"} {
		t.Run(proto, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			rs := &RefService{Protocol: proto}
			err := rs.FetchToStore(ctx, memory.NewStorage(), nil, nil, nil)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
			if errors.Is(err, git.NoErrAlreadyUpToDate) {
				t.Fatalf("cancellation must not match NoErrAlreadyUpToDate: %v", err)
			}
		})
	}
}

func TestFetchToStoreNoWantsUpToDate(t *testing.T) {
	for _, proto := range []string{"v1", "v2"} {
		t.Run(proto, func(t *testing.T) {
			rs := &RefService{Protocol: proto}
			err := rs.FetchToStore(t.Context(), memory.NewStorage(), nil, nil, nil)
			if !errors.Is(err, git.NoErrAlreadyUpToDate) {
				t.Fatalf("expected NoErrAlreadyUpToDate, got %v", err)
			}
		})
	}
}

func TestFetchPackUnsupportedProtocol(t *testing.T) {
	rs := &RefService{Protocol: "v99"}
	_, err := rs.FetchPack(t.Context(), nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for unsupported protocol")
	}
}

func TestFetchCommitParentsRequiresV2(t *testing.T) {
	rs := &RefService{Protocol: "v1"}
	parents, err := rs.FetchCommitParents(t.Context(), nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for non-v2 protocol")
	}
	if parents != nil {
		t.Fatalf("expected nil parents on error, got %v", parents)
	}
}

func TestFetchCommitParentsRequiresFilter(t *testing.T) {
	caps := &V2Capabilities{
		Caps: map[string]string{
			"fetch": "shallow",
		},
	}
	rs := &RefService{Protocol: "v2", V2Caps: caps}
	parents, err := rs.FetchCommitParents(t.Context(), nil, nil, nil)
	if err == nil {
		t.Fatal("expected error when filter not supported")
	}
	if parents != nil {
		t.Fatalf("expected nil parents on error, got %v", parents)
	}
}

func TestFetchPackV1ContextCanceled(t *testing.T) {
	started := make(chan struct{}, 1)
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		started <- struct{}{}
		<-req.Context().Done()
		return nil, req.Context().Err()
	}))

	adv := &packp.AdvRefs{}
	adv.Capabilities.Set(capability.Sideband64k)
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := fetchPackV1(ctx, conn, adv, desired, nil, false, false)
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach server before timeout")
	}
	cancel()

	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("fetchPackV1 did not return after cancellation")
	}
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestFetchPackV2ContextCanceled(t *testing.T) {
	started := make(chan struct{}, 1)
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		started <- struct{}{}
		<-req.Context().Done()
		return nil, req.Context().Err()
	}))

	caps := &V2Capabilities{
		Caps: map[string]string{
			"fetch": "",
		},
	}
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := fetchPackV2(ctx, conn, caps, desired, nil, false, false)
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach server before timeout")
	}
	cancel()

	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("fetchPackV2 did not return after cancellation")
	}
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestFetchToStoreV2ContextCanceled(t *testing.T) {
	started := make(chan struct{}, 1)
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		started <- struct{}{}
		<-req.Context().Done()
		return nil, req.Context().Err()
	}))

	caps := &V2Capabilities{
		Caps: map[string]string{
			"fetch": "",
		},
	}
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- fetchToStoreV2(ctx, memory.NewStorage(), conn, caps, desired, nil, false)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach server before timeout")
	}
	cancel()

	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("fetchToStoreV2 did not return after cancellation")
	}
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestFetchToStoreV2ClosesBodyOnDecodeError(t *testing.T) {
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	body := &trackingReadCloser{ReadCloser: io.NopCloser(bytes.NewBufferString(FormatPktLine("bogus\n") + "0000"))}
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    req,
			Body:       body,
		}, nil
	}))

	caps := &V2Capabilities{
		Caps: map[string]string{
			"fetch": "",
		},
	}
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	err = fetchToStoreV2(context.Background(), memory.NewStorage(), conn, caps, desired, nil, false)
	if err == nil {
		t.Fatal("expected decode error")
	}
	if !body.closed {
		t.Fatal("expected response body to be closed on decode error")
	}
}

func TestFetchToStoreV2ContextCanceledMidStream(t *testing.T) {
	startedRead := make(chan struct{}, 1)
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body := &blockingPacketBody{
			ctx:         req.Context(),
			startedRead: startedRead,
			first:       []byte(FormatPktLine("packfile\n")),
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    req,
			Body:       body,
		}, nil
	}))

	caps := &V2Capabilities{
		Caps: map[string]string{
			"fetch": "",
		},
	}
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- fetchToStoreV2(ctx, memory.NewStorage(), conn, caps, desired, nil, false)
	}()

	select {
	case <-startedRead:
	case <-time.After(2 * time.Second):
		t.Fatal("response body was not consumed before timeout")
	}
	cancel()

	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("fetchToStoreV2 did not return after cancellation")
	}
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestFetchPackV1ClosesBodyOnDecodeError(t *testing.T) {
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	body := &trackingReadCloser{ReadCloser: io.NopCloser(bytes.NewBufferString("not-a-valid-server-response"))}
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    req,
			Body:       body,
		}, nil
	}))

	adv := &packp.AdvRefs{}
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	_, err = fetchPackV1(context.Background(), conn, adv, desired, nil, false, false)
	if err == nil {
		t.Fatal("expected decode error")
	}
	if !body.closed {
		t.Fatal("expected response body to be closed on decode error")
	}
}

func TestFetchPackV1ReturnedReaderClosesBodyOnInterruption(t *testing.T) {
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	body := &interruptedBody{
		// DecodeUntilPack peeks 7 bytes past the NAK, so the pack header must
		// reach that far for the interruption to land in the pack.
		data: []byte("0008NAK\nPACK\x00\x00\x00\x02"),
		err:  io.ErrUnexpectedEOF,
	}
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    req,
			Body:       body,
		}, nil
	}))

	adv := &packp.AdvRefs{}
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	rc, err := fetchPackV1(context.Background(), conn, adv, desired, nil, false, false)
	if err != nil {
		t.Fatalf("fetchPackV1: %v", err)
	}
	data, err := io.ReadAll(rc)
	if len(data) == 0 {
		t.Fatal("expected partial pack data before interruption")
	}
	if err == nil {
		t.Fatal("expected interrupted read error")
	}
	if closeErr := rc.Close(); closeErr != nil {
		t.Fatalf("close returned reader: %v", closeErr)
	}
	if !body.closed {
		t.Fatal("expected returned reader close to close underlying body")
	}
}

func TestFetchPackV1ReturnedReaderErrorsOnMalformedMidStreamPacket(t *testing.T) {
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	body := &trackingReadCloser{ReadCloser: io.NopCloser(bytes.NewBufferString("0008NAK\nzzzz"))}
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    req,
			Body:       body,
		}, nil
	}))

	adv := &packp.AdvRefs{}
	adv.Capabilities.Set(capability.Sideband64k)
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	rc, err := fetchPackV1(context.Background(), conn, adv, desired, nil, false, false)
	if err != nil {
		t.Fatalf("fetchPackV1: %v", err)
	}
	_, err = io.ReadAll(rc)
	if err == nil {
		t.Fatal("expected malformed mid-stream sideband error")
	}
	if closeErr := rc.Close(); closeErr != nil {
		t.Fatalf("close returned reader: %v", closeErr)
	}
	if !body.closed {
		t.Fatal("expected returned reader close to close underlying body")
	}
}

func TestFetchPackV1DrainsServerResponsePreamble(t *testing.T) {
	t.Parallel()
	sha1A := strings.Repeat("a", 40)
	sha1B := strings.Repeat("b", 40)
	sha256A := strings.Repeat("a", 64)
	sha256B := strings.Repeat("b", 64)
	// ServerResponse.Decode consumes only the first ACK or NAK. Any later one
	// must be drained before sideband demux, or the demuxer misreads it as a
	// frame on channel 'A' or 'N'. Each payload ends in a sideband-wrapped
	// PACK header (channel 0x01 + "PACK" magic).
	tests := []struct {
		name    string
		payload string
	}{
		{
			// No have was reachable from the wants: one NAK for the haves and
			// one for "done".
			name:    "second NAK",
			payload: "0008NAK\n0008NAK\n",
		},
		{
			// Without multi_ack, upload-pack ACKs every have while only one
			// object is known to be common. A parent sent after its child
			// is already known, so it gets an ACK too.
			name:    "second ACK",
			payload: "0031ACK " + sha1A + "\n0031ACK " + sha1B + "\n",
		},
		{
			name:    "second SHA-256 ACK",
			payload: "0049ACK " + sha256A + "\n0049ACK " + sha256B + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			payload := []byte(tt.payload + "0009\x01PACK")
			ep, err := transport.ParseURL("https://example.com/repo.git")
			if err != nil {
				t.Fatalf("parse endpoint: %v", err)
			}
			body := &trackingReadCloser{ReadCloser: io.NopCloser(bytes.NewReader(payload))}
			conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    req,
					Body:       body,
				}, nil
			}))

			adv := &packp.AdvRefs{}
			adv.Capabilities.Set(capability.Sideband64k)
			desired := map[plumbing.ReferenceName]DesiredRef{
				plumbing.NewBranchReferenceName("main"): {
					SourceRef:  plumbing.NewBranchReferenceName("main"),
					TargetRef:  plumbing.NewBranchReferenceName("main"),
					SourceHash: plumbing.NewHash(sha1A),
				},
			}

			rc, err := fetchPackV1(context.Background(), conn, adv, desired, nil, false, false)
			if err != nil {
				t.Fatalf("fetchPackV1 should tolerate the preamble, got: %v", err)
			}
			got, err := io.ReadAll(rc)
			// The truncated sideband frame ends the read with an error or EOF.
			// A demuxed payload starting with PACK proves the preamble was
			// drained rather than fed into the demuxer.
			if !bytes.HasPrefix(got, []byte("PACK")) {
				t.Fatalf("expected demuxed pack bytes to start with PACK, got %q (err=%v)", got, err)
			}
			if closeErr := rc.Close(); closeErr != nil {
				t.Fatalf("close returned reader: %v", closeErr)
			}
			if !body.closed {
				t.Fatal("expected returned reader close to close underlying body")
			}
		})
	}
}

func TestFetchPackV2ClosesBodyOnDecodeError(t *testing.T) {
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	body := &trackingReadCloser{ReadCloser: io.NopCloser(bytes.NewBufferString("0000"))}
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    req,
			Body:       body,
		}, nil
	}))

	caps := &V2Capabilities{
		Caps: map[string]string{
			"fetch": "",
		},
	}
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	_, err = fetchPackV2(context.Background(), conn, caps, desired, nil, false, false)
	if err == nil {
		t.Fatal("expected decode error")
	}
	if !body.closed {
		t.Fatal("expected response body to be closed on decode error")
	}
}

func TestStoreV2FetchPackReturnsRemoteError(t *testing.T) {
	var wire bytes.Buffer
	if _, err := pktline.WriteString(&wire, "ERR upload-pack: not our ref"); err != nil {
		t.Fatalf("write remote error: %v", err)
	}

	err := storeV2FetchPack(memory.NewStorage(), &wire, false, nil)
	if err == nil {
		t.Fatal("expected remote error")
	}
	if got, want := err.Error(), "remote: upload-pack: not our ref"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
}

func TestOpenV2PackStreamReturnsRemoteError(t *testing.T) {
	var wire bytes.Buffer
	if _, err := pktline.WriteString(&wire, "ERR upload-pack: not our ref"); err != nil {
		t.Fatalf("write remote error: %v", err)
	}

	_, err := openV2PackStream(io.NopCloser(&wire), false, nil)
	if err == nil {
		t.Fatal("expected remote error")
	}
	if got, want := err.Error(), "remote: upload-pack: not our ref"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
}

func TestStoreV2FetchPackRejectsAcknowledgmentsWithoutReady(t *testing.T) {
	var wire bytes.Buffer
	if _, err := pktline.WriteString(&wire, "acknowledgments\n"); err != nil {
		t.Fatalf("write acknowledgments header: %v", err)
	}
	if _, err := pktline.WriteString(&wire, "NAK\n"); err != nil {
		t.Fatalf("write NAK: %v", err)
	}
	if err := pktline.WriteFlush(&wire); err != nil {
		t.Fatalf("write flush: %v", err)
	}

	err := storeV2FetchPack(memory.NewStorage(), &wire, false, nil)
	if err == nil {
		t.Fatal("expected missing packfile error")
	}
	if !strings.Contains(err.Error(), "ended without packfile after acknowledgments") {
		t.Fatalf("error = %v, want missing packfile error", err)
	}
}

// A response that ends with a bare flush — no acknowledgments, no packfile —
// must be a hard error, not silent success that stores nothing. Matches
// openV2PackStream's io.ErrUnexpectedEOF.
func TestStoreV2FetchPackRejectsResponseWithoutPackfile(t *testing.T) {
	var wire bytes.Buffer
	if err := pktline.WriteFlush(&wire); err != nil {
		t.Fatalf("write flush: %v", err)
	}
	err := storeV2FetchPack(memory.NewStorage(), &wire, false, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error = %v, want io.ErrUnexpectedEOF", err)
	}
}

// A truncated response (EOF before any packfile) is likewise a hard error,
// not success.
func TestStoreV2FetchPackRejectsTruncatedResponse(t *testing.T) {
	err := storeV2FetchPack(memory.NewStorage(), bytes.NewReader(nil), false, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestStoreV2FetchPackRejectsResponseCutInsideAcknowledgments(t *testing.T) {
	t.Parallel()
	wire := FormatPktLine("acknowledgments\n") + FormatPktLine("ACK "+strings.Repeat("a", 40)+"\n")
	err := storeV2FetchPack(memory.NewStorage(), strings.NewReader(wire), false, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestOpenV2PackStreamRejectsAcknowledgmentsWithoutReady(t *testing.T) {
	var wire bytes.Buffer
	if _, err := pktline.WriteString(&wire, "acknowledgments\n"); err != nil {
		t.Fatalf("write acknowledgments header: %v", err)
	}
	if _, err := pktline.WriteString(&wire, "NAK\n"); err != nil {
		t.Fatalf("write NAK: %v", err)
	}
	if err := pktline.WriteFlush(&wire); err != nil {
		t.Fatalf("write flush: %v", err)
	}

	_, err := openV2PackStream(io.NopCloser(&wire), false, nil)
	if err == nil {
		t.Fatal("expected missing packfile error")
	}
	if !strings.Contains(err.Error(), "ended without packfile after acknowledgments") {
		t.Fatalf("error = %v, want missing packfile error", err)
	}
}

func TestStoreV2FetchPackRejectsReadyWithoutPackfile(t *testing.T) {
	var wire bytes.Buffer
	if _, err := pktline.WriteString(&wire, "acknowledgments\n"); err != nil {
		t.Fatalf("write acknowledgments header: %v", err)
	}
	if _, err := pktline.WriteString(&wire, "ready\n"); err != nil {
		t.Fatalf("write ready: %v", err)
	}
	if err := pktline.WriteDelim(&wire); err != nil {
		t.Fatalf("write delim: %v", err)
	}
	if err := pktline.WriteFlush(&wire); err != nil {
		t.Fatalf("write flush: %v", err)
	}

	err := storeV2FetchPack(memory.NewStorage(), &wire, false, nil)
	var malformed *packp.MalformedResponseError
	if !errors.As(err, &malformed) || !strings.Contains(err.Error(), "expected packfile section") {
		t.Fatalf("error = %v, want expected packfile error", err)
	}
}

func TestFetchPackV2ManyHavesSendsDoneAndReadsPack(t *testing.T) {
	const negotiationBoundary = 16
	const refCount = negotiationBoundary + 1

	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}

	seenRequest := false
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenRequest = true
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		lines := readV2FetchRequestLines(t, body)
		if got := countLinesWithPrefix(lines, "want "); got != refCount {
			t.Fatalf("want lines = %d, want %d; lines=%q", got, refCount, lines)
		}
		if got := countLinesWithPrefix(lines, "have "); got != refCount {
			t.Fatalf("have lines = %d, want %d; lines=%q", got, refCount, lines)
		}
		if !containsLine(lines, "done") {
			t.Fatalf("fetch request did not send done; lines=%q", lines)
		}

		var wire bytes.Buffer
		if _, err := pktline.WriteString(&wire, "packfile\n"); err != nil {
			t.Fatalf("write packfile header: %v", err)
		}
		if _, err := pktline.Write(&wire, append([]byte{1}, []byte("PACK")...)); err != nil {
			t.Fatalf("write sideband packet: %v", err)
		}
		if err := pktline.WriteFlush(&wire); err != nil {
			t.Fatalf("write flush: %v", err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    req,
			Body:       io.NopCloser(bytes.NewReader(wire.Bytes())),
		}, nil
	}))

	caps := &V2Capabilities{
		Caps: map[string]string{
			"fetch": "",
		},
	}
	desired := make(map[plumbing.ReferenceName]DesiredRef, refCount)
	targetRefs := make(map[plumbing.ReferenceName]plumbing.Hash, refCount)
	for i := range refCount {
		sourceRef := plumbing.ReferenceName(fmt.Sprintf("refs/heads/source-%02d", i))
		targetRef := plumbing.ReferenceName(fmt.Sprintf("refs/heads/target-%02d", i))
		desired[targetRef] = DesiredRef{
			SourceRef:  sourceRef,
			TargetRef:  targetRef,
			SourceHash: plumbing.NewHash(fmt.Sprintf("%040x", i+1)),
		}
		targetRefs[plumbing.ReferenceName(fmt.Sprintf("refs/haves/%02d", i))] = plumbing.NewHash(fmt.Sprintf("%040x", i+1000))
	}

	rc, err := fetchPackV2(context.Background(), conn, caps, desired, targetRefs, false, false)
	if err != nil {
		t.Fatalf("fetchPackV2: %v", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read pack stream: %v", err)
	}
	if string(got) != "PACK" {
		t.Fatalf("pack stream = %q, want PACK", got)
	}
	if closeErr := rc.Close(); closeErr != nil {
		t.Fatalf("close pack stream: %v", closeErr)
	}
	if !seenRequest {
		t.Fatal("expected fetch request")
	}
}

func TestFetchPackV2ReturnedReaderClosesBodyOnInterruption(t *testing.T) {
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	var wire bytes.Buffer
	if _, err := pktline.WriteString(&wire, "packfile\n"); err != nil {
		t.Fatalf("write packfile header: %v", err)
	}
	if _, err := pktline.Write(&wire, append([]byte{1}, []byte("PACK")...)); err != nil {
		t.Fatalf("write sideband packet: %v", err)
	}
	body := &interruptedBody{
		data: wire.Bytes(),
		err:  io.ErrUnexpectedEOF,
	}
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    req,
			Body:       body,
		}, nil
	}))

	caps := &V2Capabilities{
		Caps: map[string]string{
			"fetch": "",
		},
	}
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	rc, err := fetchPackV2(context.Background(), conn, caps, desired, nil, false, false)
	if err != nil {
		t.Fatalf("fetchPackV2: %v", err)
	}
	data, err := io.ReadAll(rc)
	if len(data) == 0 {
		t.Fatal("expected partial pack data before interruption")
	}
	if err == nil {
		t.Fatal("expected interrupted read error")
	}
	if closeErr := rc.Close(); closeErr != nil {
		t.Fatalf("close returned reader: %v", closeErr)
	}
	if !body.closed {
		t.Fatal("expected returned reader close to close underlying body")
	}
}

func TestFetchPackV2ReturnedReaderErrorsOnMalformedMidStreamPacket(t *testing.T) {
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	body := &trackingReadCloser{ReadCloser: io.NopCloser(bytes.NewBufferString(FormatPktLine("packfile\n") + "zzzz"))}
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    req,
			Body:       body,
		}, nil
	}))

	caps := &V2Capabilities{
		Caps: map[string]string{
			"fetch": "",
		},
	}
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	rc, err := fetchPackV2(context.Background(), conn, caps, desired, nil, false, false)
	if err != nil {
		t.Fatalf("fetchPackV2: %v", err)
	}
	_, err = io.ReadAll(rc)
	if err == nil {
		t.Fatal("expected malformed mid-stream sideband error")
	}
	if closeErr := rc.Close(); closeErr != nil {
		t.Fatalf("close returned reader: %v", closeErr)
	}
	if !body.closed {
		t.Fatal("expected returned reader close to close underlying body")
	}
}

func TestFetchToStoreV2ClosesBodyOnMalformedMidStreamPacket(t *testing.T) {
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	body := &trackingReadCloser{ReadCloser: io.NopCloser(bytes.NewBufferString(FormatPktLine("packfile\n") + "zzzz"))}
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Request:    req,
			Body:       body,
		}, nil
	}))

	caps := &V2Capabilities{
		Caps: map[string]string{
			"fetch": "",
		},
	}
	desired := map[plumbing.ReferenceName]DesiredRef{
		plumbing.NewBranchReferenceName("main"): {
			SourceRef:  plumbing.NewBranchReferenceName("main"),
			TargetRef:  plumbing.NewBranchReferenceName("main"),
			SourceHash: plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		},
	}

	err = fetchToStoreV2(context.Background(), memory.NewStorage(), conn, caps, desired, nil, false)
	if err == nil {
		t.Fatal("expected malformed mid-stream sideband error")
	}
	if !body.closed {
		t.Fatal("expected response body to be closed on malformed mid-stream packet")
	}
}

func TestBuildV1UploadPackBodyEmptyWantSet(t *testing.T) {
	adv := &packp.AdvRefs{}
	_, _, err := buildV1UploadPackBody(adv, nil, nil, false, false, false)
	if !errors.Is(err, git.NoErrAlreadyUpToDate) {
		t.Fatalf("expected NoErrAlreadyUpToDate, got %v", err)
	}
}

func readV2FetchRequestLines(t *testing.T, body []byte) []string {
	t.Helper()

	reader := NewPacketReader(bytes.NewReader(body))
	var lines []string
	for {
		kind, payload, err := reader.ReadPacket()
		if err != nil {
			t.Fatalf("read v2 fetch request: %v", err)
		}
		switch kind {
		case PacketFlush:
			return lines
		case PacketData:
			lines = append(lines, strings.TrimSuffix(string(payload), "\n"))
		case PacketDelim, PacketResponseEnd:
			continue
		default:
			t.Fatalf("unexpected packet type %v in v2 fetch request", kind)
		}
	}
}

func countLinesWithPrefix(lines []string, prefix string) int {
	var count int
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			count++
		}
	}
	return count
}

func containsLine(lines []string, want string) bool {
	for _, line := range lines {
		if line == want {
			return true
		}
	}
	return false
}

// fetchRequestCapture answers every upload-pack request with a truncated v2 pack stream and keeps the request bodies.
func fetchRequestCapture(t *testing.T) (Conn, *[][]byte) {
	t.Helper()
	ep, err := transport.ParseURL("https://example.com/repo.git")
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	var bodies [][]byte
	conn := NewHTTPConn(ep, "source", nil, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		bodies = append(bodies, body)
		var wire bytes.Buffer
		if _, err := pktline.WriteString(&wire, "packfile\n"); err != nil {
			return nil, err
		}
		if _, err := pktline.Write(&wire, append([]byte{1}, []byte("PACK")...)); err != nil {
			return nil, err
		}
		if err := pktline.WriteFlush(&wire); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(bytes.NewReader(wire.Bytes()))}, nil
	}))
	return conn, &bodies
}

func thinFetchDesired() (map[plumbing.ReferenceName]DesiredRef, map[plumbing.ReferenceName]plumbing.Hash) {
	main := plumbing.NewBranchReferenceName("main")
	desired := map[plumbing.ReferenceName]DesiredRef{
		main: {SourceRef: main, TargetRef: main, SourceHash: plumbing.NewHash("2222222222222222222222222222222222222222")},
	}
	return desired, map[plumbing.ReferenceName]plumbing.Hash{main: plumbing.NewHash("1111111111111111111111111111111111111111")}
}

// thinFetchRequest runs fetch against a capturing source and returns the body of the request it sent. The capture's
// pack is cut short, so fetch may fail after sending; only the request matters.
func thinFetchRequest(t *testing.T, fetch func(Conn) error) []byte {
	t.Helper()
	conn, bodies := fetchRequestCapture(t)
	if err := fetch(conn); err != nil {
		t.Logf("fetch after the request (expected with the short pack): %v", err)
	}
	if len(*bodies) != 1 {
		t.Fatalf("%d requests, want 1", len(*bodies))
	}
	return (*bodies)[0]
}

func TestFetchPackAsksForAThinPackOnlyWhenAllowed(t *testing.T) {
	desired, haves := thinFetchDesired()
	for _, thin := range []bool{true, false} {
		rs := &RefService{Protocol: "v2", V2Caps: &V2Capabilities{Caps: map[string]string{"fetch": ""}}, ThinPack: thin}
		body := thinFetchRequest(t, func(conn Conn) error {
			rc, err := rs.FetchPack(context.Background(), conn, desired, haves)
			if err == nil {
				err = rc.Close()
			}
			return err
		})
		if lines := readV2FetchRequestLines(t, body); slices.Contains(lines, "thin-pack") != thin {
			t.Errorf("v2, ThinPack %v: request %q", thin, lines)
		}

		// v1 asks only when the source also offers it
		for _, offered := range []bool{true, false} {
			adv := &packp.AdvRefs{}
			if offered {
				adv.Capabilities.Set(capability.ThinPack)
			}
			rs := &RefService{Protocol: "v1", V1Adv: adv, ThinPack: thin}
			body := thinFetchRequest(t, func(conn Conn) error {
				_, err := rs.FetchPack(context.Background(), conn, desired, haves)
				return err
			})
			if got := bytes.Contains(body, []byte("thin-pack")); got != (thin && offered) {
				t.Errorf("v1, ThinPack %v, offered %v: request asks for thin-pack: %v", thin, offered, got)
			}
		}
	}
}

// A pack decoded locally must be self-contained: FetchToStore never asks for a thin pack, even where a relay through
// the same service would.
func TestFetchToStoreNeverAsksForAThinPack(t *testing.T) {
	desired, haves := thinFetchDesired()
	v2 := &RefService{Protocol: "v2", V2Caps: &V2Capabilities{Caps: map[string]string{"fetch": ""}}, ThinPack: true}
	body := thinFetchRequest(t, func(conn Conn) error {
		return v2.FetchToStore(context.Background(), memory.NewStorage(), conn, desired, haves)
	})
	if lines := readV2FetchRequestLines(t, body); slices.Contains(lines, "thin-pack") {
		t.Errorf("v2 store fetch asks for thin-pack: %q", lines)
	}
	adv := &packp.AdvRefs{}
	adv.Capabilities.Set(capability.ThinPack)
	v1 := &RefService{Protocol: "v1", V1Adv: adv, ThinPack: true}
	body = thinFetchRequest(t, func(conn Conn) error {
		return v1.FetchToStore(context.Background(), memory.NewStorage(), conn, desired, haves)
	})
	if bytes.Contains(body, []byte("thin-pack")) {
		t.Errorf("v1 store fetch asks for thin-pack: %q", body)
	}
}

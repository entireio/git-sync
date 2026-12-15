package gitproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage/memory"
)

// uploadPackConn answers each upload-pack request with what respond returns
// for it, and keeps the requests' lines.
type uploadPackConn struct {
	t       *testing.T
	respond func(n int, lines []string) string

	mu       sync.Mutex
	requests [][]string
	closed   []bool
}

func (c *uploadPackConn) RequestInfoRefs(context.Context, string, string) ([]byte, error) {
	return nil, errors.New("unexpected RequestInfoRefs call")
}

func (c *uploadPackConn) PostRPCStreamBody(_ context.Context, _ string, body io.Reader, _ bool, _ string) (io.ReadCloser, error) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	lines := readV2FetchRequestLines(c.t, raw)
	c.mu.Lock()
	n := len(c.requests)
	c.requests = append(c.requests, lines)
	c.closed = append(c.closed, false)
	c.mu.Unlock()
	return &uploadPackBody{Reader: strings.NewReader(c.respond(n, lines)), conn: c, n: n}, nil
}

func (c *uploadPackConn) Endpoint() *url.URL          { return &url.URL{Scheme: "https", Host: "example.com"} }
func (c *uploadPackConn) ProgressWriter() io.Writer   { return nil }
func (c *uploadPackConn) SetProgressWriter(io.Writer) {}
func (c *uploadPackConn) Close() error                { return nil }

type uploadPackBody struct {
	io.Reader

	conn *uploadPackConn
	n    int
}

func (b *uploadPackBody) Close() error {
	b.conn.mu.Lock()
	b.conn.closed[b.n] = true
	b.conn.mu.Unlock()
	return nil
}

func havesOf(lines []string) []plumbing.Hash {
	var out []plumbing.Hash
	for _, line := range lines {
		if hex, ok := strings.CutPrefix(line, "have "); ok {
			out = append(out, plumbing.NewHash(hex))
		}
	}
	return out
}

func testHashes(n, offset int) []plumbing.Hash {
	out := make([]plumbing.Hash, n)
	for i := range out {
		out[i] = plumbing.NewHash(fmt.Sprintf("%040x", offset+i+1))
	}
	return out
}

func nakResponse() string {
	return pkt("acknowledgments\n") + pkt("NAK\n") + "0000"
}

func packResponse(acks ...plumbing.Hash) string {
	var b strings.Builder
	if len(acks) > 0 {
		b.WriteString(pkt("acknowledgments\n"))
		for _, h := range acks {
			b.WriteString(pkt("ACK " + h.String() + "\n"))
		}
		b.WriteString(pkt("ready\n"))
		b.WriteString("0001")
	}
	b.WriteString(pkt("packfile\n"))
	b.WriteString(pkt("\x01PACK"))
	b.WriteString("0000")
	return b.String()
}

func readPack(t *testing.T, rc io.ReadCloser) {
	t.Helper()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read pack: %v", err)
	}
	if string(got) != "PACK" {
		t.Fatalf("pack = %q, want PACK", got)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("close pack: %v", err)
	}
}

var testV2Caps = &V2Capabilities{Caps: map[string]string{"fetch": ""}}

// Every have goes in the one request with done, so a source cannot say it
// is ready before it has seen a tip the new history builds on.
func TestFetchV2OffersEveryHaveInOneRequest(t *testing.T) {
	t.Parallel()
	haves := testHashes(RecommendedMaxHaves+40, 100)
	conn := &uploadPackConn{t: t, respond: func(int, []string) string { return packResponse(haves[3]) }}

	rc, err := fetchV2(t.Context(), conn, testV2Caps, v2FetchRequest{wants: testHashes(1, 0), haves: haves})
	if err != nil {
		t.Fatalf("fetchV2: %v", err)
	}
	readPack(t, rc)

	if len(conn.requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(conn.requests))
	}
	if got := havesOf(conn.requests[0]); !slices.Equal(got, haves) {
		t.Errorf("offered %d haves, want all %d in order", len(got), len(haves))
	}
	if !containsLine(conn.requests[0], "done") {
		t.Error("request lacks done")
	}
	if !conn.closed[0] {
		t.Error("response left open")
	}
}

// A RefService offers every have unless MaxHaves caps them, and then the
// first ones in the caller's order. Sorting them, as the commit-graph fetch
// once did, would offer the lowest hashes instead of the likeliest ones.
func TestRefServiceOffersHavesUpToMaxHaves(t *testing.T) {
	t.Parallel()
	var pack bytes.Buffer
	if _, err := packfile.NewEncoder(&pack, memory.NewStorage(), false).Encode(nil, 10); err != nil {
		t.Fatalf("encode pack: %v", err)
	}
	haves := testHashes(RecommendedMaxHaves+40, 100)
	slices.Reverse(haves)
	desired := map[plumbing.ReferenceName]DesiredRef{"refs/heads/main": {SourceHash: testHashes(1, 0)[0]}}
	caps := &V2Capabilities{Caps: map[string]string{"fetch": "filter"}}

	fetches := map[string]func(*RefService, Conn) error{
		"FetchPack": func(rs *RefService, conn Conn) error {
			rc, err := rs.FetchPack(t.Context(), conn, desired, haves)
			if err != nil {
				return err
			}
			return rc.Close()
		},
		"FetchToStore": func(rs *RefService, conn Conn) error {
			return rs.FetchToStore(t.Context(), memory.NewStorage(), conn, desired, haves)
		},
		"FetchCommitParents": func(rs *RefService, conn Conn) error {
			_, err := rs.FetchCommitParents(t.Context(), conn, testHashes(1, 0), haves)
			return err
		},
	}
	limits := []struct {
		name     string
		maxHaves int
		want     []plumbing.Hash
	}{
		{name: "no cap", want: haves},
		{name: "capped", maxHaves: RecommendedMaxHaves, want: haves[:RecommendedMaxHaves]},
	}
	for fetchName, fetch := range fetches {
		for _, tt := range limits {
			t.Run(fetchName+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				conn := &uploadPackConn{t: t, respond: func(int, []string) string {
					return pkt("packfile\n") + pkt("\x01"+pack.String()) + "0000"
				}}
				rs := &RefService{Protocol: "v2", V2Caps: caps, MaxHaves: tt.maxHaves}
				if err := fetch(rs, conn); err != nil {
					t.Fatalf("fetch: %v", err)
				}
				if len(conn.requests) != 1 {
					t.Fatalf("requests = %d, want 1", len(conn.requests))
				}
				if got := havesOf(conn.requests[0]); !slices.Equal(got, tt.want) {
					t.Errorf("offered %d haves, want the first %d in the caller's order", len(got), len(tt.want))
				}
			})
		}
	}
}

func TestFetchV2SetsRequestedArguments(t *testing.T) {
	t.Parallel()
	conn := &uploadPackConn{t: t, respond: func(int, []string) string { return packResponse() }}

	rc, err := fetchV2(t.Context(), conn, testV2Caps, v2FetchRequest{
		wants:      testHashes(1, 0),
		filter:     packp.FilterTreeDepth(0),
		includeTag: true,
		thin:       true,
	})
	if err != nil {
		t.Fatalf("fetchV2: %v", err)
	}
	readPack(t, rc)

	lines := conn.requests[0]
	for _, want := range []string{"thin-pack", "no-progress", "include-tag", "ofs-delta", "filter tree:0", "done"} {
		if !containsLine(lines, want) {
			t.Errorf("request lacks %q: %q", want, lines)
		}
	}
}

func TestFetchV2ResponseErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		resp  string
		check func(error) bool
	}{
		{
			name:  "remote error",
			resp:  pkt("ERR upload-pack: not our ref"),
			check: func(err error) bool { return err.Error() == "remote: upload-pack: not our ref" },
		},
		{
			name:  "no packfile after done",
			resp:  nakResponse(),
			check: func(err error) bool { return strings.Contains(err.Error(), "without packfile after done") },
		},
		{
			name:  "flush only",
			resp:  "0000",
			check: func(err error) bool { var m *packp.MalformedResponseError; return errors.As(err, &m) },
		},
		{
			name:  "empty",
			resp:  "",
			check: func(err error) bool { return errors.Is(err, io.ErrUnexpectedEOF) },
		},
		{
			name:  "cut inside acknowledgments",
			resp:  pkt("acknowledgments\n") + pkt("ACK "+strings.Repeat("a", 40)+"\n"),
			check: func(err error) bool { return errors.Is(err, io.ErrUnexpectedEOF) },
		},
		{
			name:  "ready without packfile",
			resp:  pkt("acknowledgments\n") + pkt("ready\n") + "0001" + "0000",
			check: func(err error) bool { return errors.Is(err, packp.ErrNoPackfile) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			conn := &uploadPackConn{t: t, respond: func(int, []string) string { return tt.resp }}
			_, err := fetchV2(t.Context(), conn, testV2Caps, v2FetchRequest{wants: testHashes(1, 0)})
			if err == nil || !tt.check(err) {
				t.Fatalf("error = %v", err)
			}
			for i, closed := range conn.closed {
				if !closed {
					t.Errorf("response %d left open", i+1)
				}
			}
		})
	}
}

func TestLimitHaves(t *testing.T) {
	t.Parallel()
	hs := testHashes(3, 0)
	got := LimitHaves([]plumbing.Hash{hs[2], plumbing.ZeroHash, hs[0], hs[2], hs[1]}, 0)
	if want := []plumbing.Hash{hs[2], hs[0], hs[1]}; !slices.Equal(got, want) {
		t.Fatalf("LimitHaves = %v, want %v", got, want)
	}

	many := testHashes(RecommendedMaxHaves+10, 0)
	for _, maxHaves := range []int{0, -1} {
		if got := LimitHaves(many, maxHaves); !slices.Equal(got, many) {
			t.Fatalf("LimitHaves with max %d kept %d, want all %d", maxHaves, len(got), len(many))
		}
	}
	if got := LimitHaves(many, RecommendedMaxHaves); !slices.Equal(got, many[:RecommendedMaxHaves]) {
		t.Fatalf("LimitHaves kept %d, want the first %d", len(got), RecommendedMaxHaves)
	}
}

func TestBuildV1UploadPackBodySendsHavesInOrder(t *testing.T) {
	t.Parallel()
	adv := &packp.AdvRefs{}
	desired := map[plumbing.ReferenceName]DesiredRef{"refs/heads/main": {SourceHash: testHashes(1, 0)[0]}}
	haves := testHashes(RecommendedMaxHaves+10, 100)
	slices.Reverse(haves)

	body, _, err := buildV1UploadPackBody(adv, desired, haves, false, false, false)
	if err != nil {
		t.Fatalf("build body: %v", err)
	}
	var got []plumbing.Hash
	for line := range strings.SplitSeq(string(body), "\n") {
		if i := strings.Index(line, "have "); i >= 0 {
			got = append(got, plumbing.NewHash(line[i+5:]))
		}
	}
	if !slices.Equal(got, haves) {
		t.Fatalf("sent %d haves, want all %d in order", len(got), len(haves))
	}
	if !bytes.Contains(body, []byte("done")) {
		t.Fatal("v1 request lacks done")
	}
}

// trailingConn answers an upload-pack request with response, through a body
// that fails Close if any of it is left unread. The body hands out one byte
// per read, like a pipe whose writer has not written the rest yet.
type trailingConn struct {
	uploadPackConn

	response string
}

func (c *trailingConn) PostRPCStreamBody(context.Context, string, io.Reader, bool, string) (io.ReadCloser, error) {
	return oneByteBody{trailingBody{strings.NewReader(c.response)}}, nil
}

type oneByteBody struct {
	trailingBody
}

func (b oneByteBody) Read(p []byte) (int, error) {
	return b.trailingBody.Read(p[:min(len(p), 1)])
}

// A remote helper writes its response-end packet after the sideband flush
// that ends the pack. Closing its stdout before that write fails the fetch
// on EPIPE, though every object was stored.
func TestFetchToStoreV2DrainsResponseEndAfterPack(t *testing.T) {
	t.Parallel()

	src := memory.NewStorage()
	blob := writeBlob(t, src, "hello")
	var pack bytes.Buffer
	if _, err := packfile.NewEncoder(&pack, src, false).Encode([]plumbing.Hash{blob}, 10); err != nil {
		t.Fatalf("encode pack: %v", err)
	}
	response := pkt("packfile\n") + pkt("\x01"+pack.String()) + "0000" + "0002"

	conn := &trailingConn{uploadPackConn: uploadPackConn{t: t}, response: response}
	dst := memory.NewStorage()
	desired := map[plumbing.ReferenceName]DesiredRef{
		refsHeadsMain: {SourceHash: blob},
	}
	if err := fetchToStoreV2(t.Context(), dst, conn, testV2Caps, desired, nil, false); err != nil {
		t.Fatalf("fetchToStoreV2: %v", err)
	}
	if _, err := dst.EncodedObject(plumbing.BlobObject, blob); err != nil {
		t.Fatalf("stored blob: %v", err)
	}
}

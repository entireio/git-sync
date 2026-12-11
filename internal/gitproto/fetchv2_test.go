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
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
)

// roundConn answers each upload-pack request with what respond returns for
// it, and keeps the requests' lines.
type roundConn struct {
	t       *testing.T
	respond func(round int, lines []string) string

	mu       sync.Mutex
	requests [][]string
	closed   []bool
}

func (c *roundConn) RequestInfoRefs(context.Context, string, string) ([]byte, error) {
	return nil, errors.New("unexpected RequestInfoRefs call")
}

func (c *roundConn) PostRPCStreamBody(_ context.Context, _ string, body io.Reader, _ bool, _ string) (io.ReadCloser, error) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	lines := readV2FetchRequestLines(c.t, raw)
	c.mu.Lock()
	round := len(c.requests)
	c.requests = append(c.requests, lines)
	c.closed = append(c.closed, false)
	c.mu.Unlock()
	return &roundBody{Reader: strings.NewReader(c.respond(round, lines)), conn: c, round: round}, nil
}

func (c *roundConn) Endpoint() *url.URL          { return &url.URL{Scheme: "https", Host: "example.com"} }
func (c *roundConn) ProgressWriter() io.Writer   { return nil }
func (c *roundConn) SetProgressWriter(io.Writer) {}
func (c *roundConn) Close() error                { return nil }

type roundBody struct {
	io.Reader

	conn  *roundConn
	round int
}

func (b *roundBody) Close() error {
	b.conn.mu.Lock()
	b.conn.closed[b.round] = true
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

func TestFetchV2StopsAtReady(t *testing.T) {
	t.Parallel()
	want := testHashes(1, 0)
	haves := testHashes(40, 100)
	conn := &roundConn{t: t, respond: func(round int, _ []string) string {
		if round == 0 {
			return pkt("acknowledgments\n") + pkt("ACK "+haves[3].String()+"\n") + "0000"
		}
		return packResponse(haves[20])
	}}

	rc, err := fetchV2(t.Context(), conn, testV2Caps, v2FetchRequest{wants: want, haves: haves})
	if err != nil {
		t.Fatalf("fetchV2: %v", err)
	}
	readPack(t, rc)

	if len(conn.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(conn.requests))
	}
	if got := havesOf(conn.requests[0]); !slices.Equal(got, haves[:16]) {
		t.Errorf("round 1 haves = %v, want the first 16 in order", got)
	}
	wantRound2 := append([]plumbing.Hash{haves[3]}, haves[16:]...)
	if got := havesOf(conn.requests[1]); !slices.Equal(got, wantRound2) {
		t.Errorf("round 2 haves = %v, want the common have and then the rest", got)
	}
	for i, lines := range conn.requests {
		if containsLine(lines, "done") {
			t.Errorf("round %d sent done before the source was ready", i+1)
		}
	}
	if !conn.closed[0] || !conn.closed[1] {
		t.Errorf("closed = %v, want every response closed", conn.closed)
	}
}

func TestFetchV2SendsDoneWhenHavesRunOut(t *testing.T) {
	t.Parallel()
	haves := testHashes(20, 100)
	conn := &roundConn{t: t, respond: func(_ int, lines []string) string {
		if containsLine(lines, "done") {
			return packResponse()
		}
		return nakResponse()
	}}

	rc, err := fetchV2(t.Context(), conn, testV2Caps, v2FetchRequest{wants: testHashes(1, 0), haves: haves})
	if err != nil {
		t.Fatalf("fetchV2: %v", err)
	}
	readPack(t, rc)

	var got [][]plumbing.Hash
	for _, lines := range conn.requests {
		got = append(got, havesOf(lines))
	}
	want := [][]plumbing.Hash{haves[:16], haves[16:], nil}
	if len(got) != len(want) {
		t.Fatalf("rounds = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Errorf("round %d haves = %v, want %v", i+1, got[i], want[i])
		}
	}
	if !containsLine(conn.requests[2], "done") {
		t.Error("last round did not send done")
	}
}

func TestFetchV2OffersAtMostMaxHaves(t *testing.T) {
	t.Parallel()
	haves := testHashes(10*MaxHaves, 100)
	conn := &roundConn{t: t, respond: func(_ int, lines []string) string {
		if containsLine(lines, "done") {
			return packResponse()
		}
		return nakResponse()
	}}

	rc, err := fetchV2(t.Context(), conn, testV2Caps, v2FetchRequest{wants: testHashes(1, 0), haves: haves})
	if err != nil {
		t.Fatalf("fetchV2: %v", err)
	}
	readPack(t, rc)

	var offered []plumbing.Hash
	for _, lines := range conn.requests {
		offered = append(offered, havesOf(lines)...)
	}
	if !slices.Equal(offered, haves[:MaxHaves]) {
		t.Fatalf("offered %d haves, want the first %d in order", len(offered), MaxHaves)
	}
}

func TestFetchV2WantsAmongHavesSendsDone(t *testing.T) {
	t.Parallel()
	want := testHashes(1, 0)
	conn := &roundConn{t: t, respond: func(int, []string) string { return packResponse() }}

	rc, err := fetchV2(t.Context(), conn, testV2Caps, v2FetchRequest{wants: want, haves: want})
	if err != nil {
		t.Fatalf("fetchV2: %v", err)
	}
	readPack(t, rc)

	if len(conn.requests) != 1 || !containsLine(conn.requests[0], "done") {
		t.Fatalf("requests = %q, want one request with done", conn.requests)
	}
}

func TestFetchV2SetsRequestedArguments(t *testing.T) {
	t.Parallel()
	conn := &roundConn{t: t, respond: func(int, []string) string { return packResponse() }}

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
			check: func(err error) bool { return strings.Contains(err.Error(), "no packfile after done") },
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
			conn := &roundConn{t: t, respond: func(int, []string) string { return tt.resp }}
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
	got := limitHaves([]plumbing.Hash{hs[2], plumbing.ZeroHash, hs[0], hs[2], hs[1]})
	if want := []plumbing.Hash{hs[2], hs[0], hs[1]}; !slices.Equal(got, want) {
		t.Fatalf("limitHaves = %v, want %v", got, want)
	}

	many := testHashes(MaxHaves+10, 0)
	if got := limitHaves(many); !slices.Equal(got, many[:MaxHaves]) {
		t.Fatalf("limitHaves kept %d, want the first %d", len(got), MaxHaves)
	}
}

func TestBuildV1UploadPackBodyCapsHavesInOrder(t *testing.T) {
	t.Parallel()
	adv := &packp.AdvRefs{}
	desired := map[plumbing.ReferenceName]DesiredRef{"refs/heads/main": {SourceHash: testHashes(1, 0)[0]}}
	haves := testHashes(MaxHaves+10, 100)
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
	if !slices.Equal(got, haves[:MaxHaves]) {
		t.Fatalf("sent %d haves, want the first %d in order", len(got), MaxHaves)
	}
	if !bytes.Contains(body, []byte("done")) {
		t.Fatal("v1 request lacks done")
	}
}

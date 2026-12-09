package bootstrap

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage/memory"

	"entire.io/entire/git-sync/internal/gitproto"
	"entire.io/entire/git-sync/internal/planner"
)

// packedBlob encodes one blob of n zero bytes as a pack entry: the
// type-and-size header, then a zlib stream stored without compression, so the
// entry takes about n bytes on the wire and the observer can still parse it.
func packedBlob(tb testing.TB, n int) []byte {
	tb.Helper()
	var buf bytes.Buffer
	size := n
	b := byte(plumbing.BlobObject)<<4 | byte(size&0x0f)
	size >>= 4
	for size > 0 {
		buf.WriteByte(b | 0x80)
		b = byte(size & 0x7f)
		size >>= 7
	}
	buf.WriteByte(b)
	zw, err := zlib.NewWriterLevel(&buf, zlib.NoCompression)
	if err != nil {
		tb.Fatalf("zlib writer: %v", err)
	}
	if _, err := zw.Write(make([]byte, n)); err != nil {
		tb.Fatalf("zlib write: %v", err)
	}
	if err := zw.Close(); err != nil {
		tb.Fatalf("zlib close: %v", err)
	}
	return buf.Bytes()
}

// syntheticPack streams a valid pack built from shared entry encodings, so a
// test can push hundreds of MiB without holding them in memory. The trailer is
// the SHA-1 of everything before it, computed as the bytes go out.
type syntheticPack struct {
	parts   [][]byte
	off     int
	sum     hash.Hash
	trailer []byte
	ended   bool
}

func newSyntheticPack(entries [][]byte) *syntheticPack {
	parts := make([][]byte, 0, len(entries)+1)
	parts = append(parts, makePackHeader(uint32(len(entries))))
	parts = append(parts, entries...)
	return &syntheticPack{parts: parts, sum: sha1.New()}
}

func (r *syntheticPack) Read(p []byte) (int, error) {
	for len(r.parts) > 0 {
		part := r.parts[0][r.off:]
		if len(part) == 0 {
			r.parts, r.off = r.parts[1:], 0
			continue
		}
		n := copy(p, part)
		r.sum.Write(p[:n])
		r.off += n
		return n, nil
	}
	if !r.ended {
		r.trailer, r.ended = r.sum.Sum(nil), true
	}
	if len(r.trailer) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.trailer)
	r.trailer = r.trailer[n:]
	return n, nil
}

func (*syntheticPack) Close() error { return nil }

// sizedHistory is a linear history whose commits have a real size on the
// wire: every commit carries perCommit blobs of the same small size, and one
// commit also carries a heavy blob. A fetch sends the blobs of the commits
// between the newest have on the chain and the wanted checkpoint, with the
// heavy blob last unless heavyFirst is set. From phaseAt on, when phaseBlob is
// set, commits carry phasePer copies of phaseBlob instead.
type sizedHistory struct {
	tb         testing.TB
	chain      []plumbing.Hash
	position   map[plumbing.Hash]int
	parents    map[plumbing.Hash][]plumbing.Hash
	small      []byte
	perCommit  int
	heavy      []byte
	heavyAt    int
	heavyFirst bool
	phaseAt    int
	phaseBlob  []byte
	phasePer   int
}

func newSizedHistory(tb testing.TB, commits, perCommit, blobBytes, heavyAt, heavyBytes int) *sizedHistory {
	tb.Helper()
	store := memory.NewStorage()
	chain := writeLinearCommitChain(tb, store, commits)
	position := make(map[plumbing.Hash]int, len(chain))
	for i, h := range chain {
		position[h] = i
	}
	return &sizedHistory{
		tb: tb, chain: chain, position: position,
		parents:   parentsFromCommitChainStore(tb, store),
		small:     packedBlob(tb, blobBytes),
		perCommit: perCommit,
		heavy:     packedBlob(tb, heavyBytes),
		heavyAt:   heavyAt,
	}
}

func (h *sizedHistory) tip() plumbing.Hash { return h.chain[len(h.chain)-1] }

// span reports the chain positions a fetch for want against haves covers:
// after from, through to.
func (h *sizedHistory) span(want plumbing.Hash, haves map[plumbing.ReferenceName]plumbing.Hash) (from, to int) {
	to, ok := h.position[want]
	if !ok {
		h.tb.Errorf("fetch wants %s, which is not on the chain", want)
	}
	from = -1
	for _, have := range haves {
		if i, ok := h.position[have]; ok && i > from {
			from = i
		}
	}
	return from, to
}

func (h *sizedHistory) fetchPack(_ context.Context, _ gitproto.Conn, desired map[plumbing.ReferenceName]gitproto.DesiredRef, haves map[plumbing.ReferenceName]plumbing.Hash) (io.ReadCloser, error) {
	if len(desired) != 1 {
		h.tb.Errorf("fetch wants %d refs, want 1", len(desired))
	}
	var want plumbing.Hash
	for _, d := range desired {
		want = d.SourceHash
	}
	from, to := h.span(want, haves)
	heavy := from < h.heavyAt && h.heavyAt <= to
	var entries [][]byte
	if heavy && h.heavyFirst {
		entries = append(entries, h.heavy)
	}
	for pos := from + 1; pos <= to; pos++ {
		blob, n := h.small, h.perCommit
		if h.phaseBlob != nil && pos >= h.phaseAt {
			blob, n = h.phaseBlob, h.phasePer
		}
		for range n {
			entries = append(entries, blob)
		}
	}
	if heavy && !h.heavyFirst {
		entries = append(entries, h.heavy)
	}
	return newSyntheticPack(entries), nil
}

func (h *sizedHistory) params(budget, announced int64, push func(context.Context, []gitproto.PushCommand, io.ReadCloser) error) Params {
	mainRef := plumbing.NewBranchReferenceName("main")
	return Params{
		SourceService: fakeBootstrapSource{
			fetchCommitParents: func(context.Context, gitproto.Conn, []plumbing.Hash, []plumbing.Hash) (map[plumbing.Hash][]plumbing.Hash, error) {
				return h.parents, nil
			},
			fetchPack: h.fetchPack,
		},
		TargetPusher: fakeBootstrapPusher{pushPack: push},
		DesiredRefs: map[plumbing.ReferenceName]planner.DesiredRef{
			mainRef: {SourceRef: mainRef, TargetRef: mainRef, SourceHash: h.tip(), Kind: planner.RefKindBranch, Label: "main"},
		},
		TargetRefs:           map[plumbing.ReferenceName]plumbing.Hash{},
		SourceHeadTarget:     mainRef,
		TargetMaxPack:        budget,
		AnnouncedTargetLimit: announced,
		RefOutcome: func(plumbing.ReferenceName) (gitproto.RefOutcome, string) {
			return gitproto.RefOutcomeApplied, ""
		},
	}
}

// landedPush is one push the target took: its size, and where it left the
// temp ref.
type landedPush struct {
	bytes int64
	to    plumbing.Hash
}

// drainingPusher takes every pack in full unless the upload is cut, and
// records the pushes that landed.
func drainingPusher(landed *[]landedPush, attempts *int) func(context.Context, []gitproto.PushCommand, io.ReadCloser) error {
	tempRef := planner.BootstrapTempRef(plumbing.NewBranchReferenceName("main"))
	return func(_ context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error {
		*attempts++
		n, err := io.Copy(io.Discard, pack)
		if err != nil {
			return err
		}
		var to plumbing.Hash
		for _, cmd := range cmds {
			if cmd.Name == tempRef {
				to = cmd.New
			}
		}
		*landed = append(*landed, landedPush{bytes: n, to: to})
		return nil
	}
}

func medianBytes(pushes []landedPush) int64 {
	sizes := make([]int64, len(pushes))
	for i, p := range pushes {
		sizes[i] = p.bytes
	}
	slices.Sort(sizes)
	return sizes[len(sizes)/2]
}

const (
	// Shape of the 2026-12-09 seed (ENT-4675), scaled to a 16 MiB budget: about
	// 766 KB per commit against the planner's 64 KiB guess, and one early pack
	// whose blob alone fills the budget.
	incidentBlobBytes  = 32 << 10
	incidentBlobsPer   = 24 // 24 x 32 KiB = 768 KiB per commit
	incidentCommits    = 120
	incidentBudget     = 16 << 20
	incidentHeavyBytes = 16 << 20
	incidentHeavyAt    = 3
	// The target's own limit, far above the budget as the 10 GiB one was.
	incidentAnnounced = 1 << 30
)

// TestExecuteBatchedPlansFromMeasuredSize reproduces the collapse: a long chain
// whose commits are twelve times the planner's guess, with one heavy pack. The
// heavy pack used to ratchet the per-object estimate up for good and split
// every remaining gap, so the rest of the chain went one commit per push.
// Batches now follow the bytes each push measured, wherever the heavy commit
// sits and wherever its blob comes in the pack.
func TestExecuteBatchedPlansFromMeasuredSize(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		commits, perCommit    int
		heavyAt               int
		heavyFirst            bool
		maxPushes, maxCutOffs int
	}{
		{name: "heavy blob last in the pack", commits: incidentCommits, perCommit: incidentBlobsPer, heavyAt: incidentHeavyAt, maxPushes: 20, maxCutOffs: 6},
		// The abort projects the pack's size from the objects sent so far, so
		// a heavy blob up front makes it overshoot and cut the span far finer
		// than it needs.
		{name: "heavy blob first in the pack", commits: incidentCommits, perCommit: incidentBlobsPer, heavyAt: incidentHeavyAt, heavyFirst: true, maxPushes: 20, maxCutOffs: 6},
		{name: "heavy commit mid-chain", commits: incidentCommits, perCommit: incidentBlobsPer, heavyAt: 60, maxPushes: 20, maxCutOffs: 6},
		// 400 commits at the 64 KiB guess are two spans, so re-plans have to
		// carry across a checkpoint the planner placed.
		{name: "chain planned as several spans", commits: 400, perCommit: 8, heavyAt: 200, maxPushes: 20, maxCutOffs: 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newSizedHistory(t, tc.commits, tc.perCommit, incidentBlobBytes, tc.heavyAt, incidentHeavyBytes)
			h.heavyFirst = tc.heavyFirst
			var landed []landedPush
			attempts := 0

			result, err := Execute(context.Background(), h.params(incidentBudget, incidentAnnounced, drainingPusher(&landed, &attempts)), "empty target")
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if !result.Batching {
				t.Fatalf("expected a batched bootstrap, got %+v", result)
			}
			if len(landed) == 0 || landed[len(landed)-1].to != h.tip() {
				t.Fatalf("the last push must take the temp ref to the tip %s; pushes=%d", h.tip(), len(landed))
			}

			median := medianBytes(landed)
			t.Logf("pushes landed=%d attempted=%d median=%d bytes (budget %d)", len(landed), attempts, median, int64(incidentBudget))
			// The done-when bar is an order of magnitude; spans re-planned to
			// the budget clear half of it.
			if median*2 < incidentBudget {
				t.Fatalf("median push %d bytes is under half the %d budget (%d pushes for %d commits)",
					median, int64(incidentBudget), len(landed), tc.commits)
			}
			if len(landed) > tc.maxPushes {
				t.Fatalf("%d pushes for %d commits, want at most %d", len(landed), tc.commits, tc.maxPushes)
			}
			// Merging spans must not keep rebuilding the one that was too big:
			// each cut-off push re-uploads bytes the target already refused.
			// The heavy commit alone costs a few, as its span is cut down to it.
			if cut := attempts - len(landed); cut > tc.maxCutOffs {
				t.Fatalf("%d pushes cut off, want at most %d", cut, tc.maxCutOffs)
			}
		})
	}
}

// TestExecuteBatchedDoesNotRefetchASpanThePreCheckCut follows a chain from
// light commits into heavy ones. The first push measures light commits, so the
// next span reaches far into the heavy part and the pack header estimate cuts
// it. Once a light piece of it lands, re-planning from that light piece must
// not rebuild the span: every fetch is a full pack the source has to build,
// even when only its header is read.
func TestExecuteBatchedDoesNotRefetchASpanThePreCheckCut(t *testing.T) {
	t.Parallel()
	const budget = 4 << 20
	h := newSizedHistory(t, 400, 1, 4<<10, -1, 0)
	h.phaseAt, h.phaseBlob, h.phasePer = 200, packedBlob(t, 32<<10), 8

	type fetch struct {
		from, to int
		pushed   bool
	}
	var fetches []fetch
	var landed []landedPush
	attempts := 0
	take := drainingPusher(&landed, &attempts)
	p := h.params(budget, 0, func(ctx context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error {
		fetches[len(fetches)-1].pushed = true
		return take(ctx, cmds, pack)
	})
	p.SourceService = fakeBootstrapSource{
		fetchCommitParents: func(context.Context, gitproto.Conn, []plumbing.Hash, []plumbing.Hash) (map[plumbing.Hash][]plumbing.Hash, error) {
			return h.parents, nil
		},
		fetchPack: func(ctx context.Context, conn gitproto.Conn, desired map[plumbing.ReferenceName]gitproto.DesiredRef, haves map[plumbing.ReferenceName]plumbing.Hash) (io.ReadCloser, error) {
			var want plumbing.Hash
			for _, d := range desired {
				want = d.SourceHash
			}
			from, to := h.span(want, haves)
			fetches = append(fetches, fetch{from: from, to: to})
			return h.fetchPack(ctx, conn, desired, haves)
		},
	}
	if _, err := Execute(context.Background(), p, "empty target"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(landed) == 0 || landed[len(landed)-1].to != h.tip() {
		t.Fatalf("the last push must take the temp ref to the tip %s", h.tip())
	}
	t.Logf("fetches=%d pushes landed=%d attempted=%d", len(fetches), len(landed), attempts)

	// A fetch that was never pushed is one the pre-check cut. Up to and
	// including the next such cut, no fetch that starts inside it may be more
	// than half as long.
	cuts := 0
	for i, cut := range fetches {
		if cut.pushed {
			continue
		}
		cuts++
		limit := (cut.to - cut.from + 1) / 2
		for _, later := range fetches[i+1:] {
			if later.from < cut.to && later.to-later.from > limit {
				t.Fatalf("after the pre-check cut (%d, %d], a fetch asked for (%d, %d], longer than half of it; fetches: %v",
					cut.from, cut.to, later.from, later.to, fetches)
			}
			if !later.pushed {
				break
			}
		}
	}
	if cuts == 0 {
		t.Fatalf("the pack header estimate never cut a span; fetches: %v", fetches)
	}
}

// TestExecuteBatchedSizesPiecesToACutoffBelowTheBudget pushes through a proxy
// that refuses any body over 2 MiB with a bare 413, under a 16 MiB budget. An
// early 1.5 MiB blob gets the first span refused, which lowers the budget to
// what the proxy took. Later, a span planned from light commits reaches into
// commits with eight times the objects; the pack header check must cut it to
// the lowered budget, not to the configured one, or it is uploaded until the
// lowered budget cuts it off.
func TestExecuteBatchedSizesPiecesToACutoffBelowTheBudget(t *testing.T) {
	t.Parallel()
	const cutoff = 2 << 20
	h := newSizedHistory(t, 300, 1, 32<<10, 3, 3<<19)
	h.phaseAt, h.phaseBlob, h.phasePer = 150, h.small, 8
	var landed []landedPush
	attempts, calls := 0, 0
	take := drainingPusher(&landed, &attempts)
	push := func(ctx context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error {
		calls++
		body, err := io.ReadAll(io.LimitReader(pack, cutoff+1))
		if err != nil {
			return err
		}
		if len(body) > cutoff {
			return errors.New("http 413: Request Entity Too Large")
		}
		return take(ctx, cmds, io.NopCloser(bytes.NewReader(body)))
	}
	if _, err := Execute(context.Background(), h.params(incidentBudget, 0, push), "empty target"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(landed) == 0 || landed[len(landed)-1].to != h.tip() {
		t.Fatalf("the last push must take the temp ref to the tip %s", h.tip())
	}
	t.Logf("pushes landed=%d attempted=%d median=%d bytes", len(landed), calls, medianBytes(landed))
	// The refusal that shows the cutoff, and at most one more while the
	// span it refused is cut down to it.
	if failed := calls - len(landed); failed > 2 {
		t.Fatalf("%d pushes did not land; once the cutoff is known, spans must be cut to it", failed)
	}
}

// TestExecuteBatchedMergesSpansOfLightCommits covers the common shape of a
// GitHub mirror: commits lighter than the planner's 64 KiB guess. The first
// push measures them, and the rest of the chain goes in as few pushes as the
// budget allows: never more than the guess planned, and none cut off. The
// claim holds up to three quarters of the guess; between that and the guess,
// the planner's spans fill the budget further than a re-plan aims to.
func TestExecuteBatchedMergesSpansOfLightCommits(t *testing.T) {
	t.Parallel()
	const (
		commits = 200
		budget  = 1 << 20
	)
	for _, tc := range []struct {
		name               string
		perCommit, blobLen int
		wantPushes         int
	}{
		// 800 KiB in all: one push to measure, then the rest fits one span.
		{name: "4 KiB per commit", perCommit: 1, blobLen: 4 << 10, wantPushes: 2},
		{name: "16 KiB per commit", perCommit: 1, blobLen: 16 << 10, wantPushes: 5},
		{name: "32 KiB per commit", perCommit: 2, blobLen: 16 << 10, wantPushes: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newSizedHistory(t, commits, tc.perCommit, tc.blobLen, -1, 0)
			var landed []landedPush
			attempts := 0
			p := h.params(budget, 0, drainingPusher(&landed, &attempts))
			planned, err := PlanCheckpoints(context.Background(), p, p.DesiredRefs[plumbing.NewBranchReferenceName("main")])
			if err != nil {
				t.Fatalf("PlanCheckpoints: %v", err)
			}

			if _, err := Execute(context.Background(), p, "empty target"); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if len(landed) == 0 || landed[len(landed)-1].to != h.tip() {
				t.Fatalf("the last push must take the temp ref to the tip %s", h.tip())
			}
			t.Logf("planned=%d pushes landed=%d attempted=%d median=%d bytes (budget %d)", len(planned), len(landed), attempts, medianBytes(landed), int64(budget))
			if attempts != len(landed) {
				t.Fatalf("%d of %d pushes were cut off", attempts-len(landed), attempts)
			}
			if len(landed) > len(planned) || len(landed) != tc.wantPushes {
				t.Fatalf("want %d pushes, no more than the %d planned; got %d", tc.wantPushes, len(planned), len(landed))
			}
		})
	}
}

// TestExecuteBatchedResumesFromAReplannedCheckpoint stops a run partway, then
// resumes from the temp ref it left. Batches are re-planned from measured size,
// so the temp ref sits where no fresh plan would put a checkpoint; the resume
// has to find it on the chain and send only what comes after it.
func TestExecuteBatchedResumesFromAReplannedCheckpoint(t *testing.T) {
	t.Parallel()
	h := newSizedHistory(t, incidentCommits, incidentBlobsPer, incidentBlobBytes, incidentHeavyAt, incidentHeavyBytes)
	var landed []landedPush
	attempts := 0
	take := drainingPusher(&landed, &attempts)
	const landBeforeFailure = 4
	errDropped := errors.New("connection reset by peer")

	var logs bytes.Buffer
	first := h.params(incidentBudget, incidentAnnounced,
		func(ctx context.Context, cmds []gitproto.PushCommand, pack io.ReadCloser) error {
			if len(landed) == landBeforeFailure {
				return errDropped
			}
			return take(ctx, cmds, pack)
		})
	first.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	_, err := Execute(context.Background(), first, "empty target")
	if !errors.Is(err, errDropped) {
		t.Fatalf("first run: want the dropped connection, got %v", err)
	}
	resume := landed[len(landed)-1].to
	// The last push before the drop landed on a checkpoint that a re-plan
	// placed: the re-plan runs after every push that lands, and the first
	// push already ran it.
	if !strings.Contains(logs.String(), "re-planned remaining checkpoints from measured size") {
		t.Fatalf("no re-plan ran before the drop; the test needs a resume point only a re-plan produces")
	}

	// Second run: the target holds the temp ref where the first run left it.
	var resumedFrom []int
	p := h.params(incidentBudget, incidentAnnounced, drainingPusher(&landed, &attempts))
	p.TargetRefs = map[plumbing.ReferenceName]plumbing.Hash{
		planner.BootstrapTempRef(plumbing.NewBranchReferenceName("main")): resume,
	}
	fetch := h.fetchPack
	p.SourceService = fakeBootstrapSource{
		fetchCommitParents: func(context.Context, gitproto.Conn, []plumbing.Hash, []plumbing.Hash) (map[plumbing.Hash][]plumbing.Hash, error) {
			return h.parents, nil
		},
		fetchPack: func(ctx context.Context, conn gitproto.Conn, desired map[plumbing.ReferenceName]gitproto.DesiredRef, haves map[plumbing.ReferenceName]plumbing.Hash) (io.ReadCloser, error) {
			var want plumbing.Hash
			for _, d := range desired {
				want = d.SourceHash
			}
			from, _ := h.span(want, haves)
			resumedFrom = append(resumedFrom, from)
			return fetch(ctx, conn, desired, haves)
		},
	}
	landed = landed[:0]
	if _, err := Execute(context.Background(), p, "resume"); err != nil {
		t.Fatalf("resumed run: %v", err)
	}
	if len(resumedFrom) == 0 || resumedFrom[0] != h.position[resume] {
		t.Fatalf("the resumed run must fetch from the temp ref at chain position %d, got %v", h.position[resume], resumedFrom)
	}
	if len(landed) == 0 || landed[len(landed)-1].to != h.tip() {
		t.Fatalf("the resumed run must finish at the tip %s", h.tip())
	}
}

func numberedChain(n int) []plumbing.Hash {
	chain := make([]plumbing.Hash, n)
	for i := range chain {
		chain[i] = plumbing.NewHash(fmt.Sprintf("%040d", i+1))
	}
	return chain
}

func TestBatchesForFillsThreeQuartersOfTheBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		bytes, budget int64
		want          int
	}{
		{"fits", 100, 1000, 1},
		{"exactly three quarters", 750, 1000, 1},
		{"just over three quarters", 751, 1000, 2},
		{"over budget", 2600, 1000, 4},
		{"no size", 0, 1000, 1},
		{"no budget", 100, 0, 1},
		{"tiny budget", 3, 1, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := batchesFor(tc.bytes, tc.budget); got != tc.want {
				t.Fatalf("batchesFor(%d, %d) = %d, want %d", tc.bytes, tc.budget, got, tc.want)
			}
		})
	}
}

func TestSpreadCheckpointsEndsAtTipWithEvenRuns(t *testing.T) {
	t.Parallel()
	chain := numberedChain(10)
	for _, tc := range []struct {
		n    int
		want []int
	}{
		{1, []int{9}},
		{3, []int{2, 5, 9}}, // runs of 3, 3, 4
		{4, []int{1, 4, 6, 9}},
		{10, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}},
		{50, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}}, // one per commit at most
		{0, []int{9}},
	} {
		want := make([]plumbing.Hash, len(tc.want))
		for i, pos := range tc.want {
			want[i] = chain[pos]
		}
		if got := spreadCheckpoints(chain, tc.n); !slices.Equal(got, want) {
			t.Errorf("spreadCheckpoints(10 commits, %d) = %v, want positions %v", tc.n, got, tc.want)
		}
	}
	if got := spreadCheckpoints(nil, 3); len(got) != 0 {
		t.Errorf("an empty span has no checkpoints, got %v", got)
	}
}

// Only the span that was over budget is cut. The checkpoints after it keep
// their size: cutting them too is what ground the 2026-12-09 seed down to one
// commit per push.
func TestSplitSpanCutsOnlyTheCurrentSpan(t *testing.T) {
	t.Parallel()
	chain := numberedChain(20)
	remaining := []plumbing.Hash{chain[9], chain[19]}

	got := splitSpan(chain, chain[1], remaining, 4)
	want := []plumbing.Hash{chain[3], chain[5], chain[7], chain[9], chain[19]}
	if !slices.Equal(got, want) {
		t.Fatalf("splitSpan from chain[1] into 4 = %v, want %v", got, want)
	}
	if !slices.Equal(remaining, []plumbing.Hash{chain[9], chain[19]}) {
		t.Fatalf("splitSpan must not modify its input, got %v", remaining)
	}

	if got := splitSpan(chain, plumbing.ZeroHash, remaining, 2); !slices.Equal(got, []plumbing.Hash{chain[4], chain[9], chain[19]}) {
		t.Errorf("from the chain root: got %v", got)
	}
	if got := splitSpan(chain, chain[1], remaining, 100); len(got) != 8+1 {
		t.Errorf("pieces are capped at one per commit: got %d checkpoints, want 9", len(got))
	}
	for name, tc := range map[string]struct {
		current plumbing.Hash
		pieces  int
	}{
		"one-commit span":      {chain[8], 4},
		"one piece":            {chain[1], 1},
		"current not on chain": {plumbing.NewHash("ffffffffffffffffffffffffffffffffffffffff"), 4},
	} {
		if got := splitSpan(chain, tc.current, remaining, tc.pieces); !slices.Equal(got, remaining) {
			t.Errorf("%s: want remaining unchanged, got %v", name, got)
		}
	}
}

func TestReplanAfterSizesTheRestFromMeasuredBytes(t *testing.T) {
	t.Parallel()
	chain := numberedChain(101)
	// 100 commits left at 30 bytes each is 3000 bytes; three quarters of a
	// 400-byte budget is 300, so ten spans of ten.
	got := replanAfter(chain, 0, 30, 400, 0)
	if len(got) != 10 || got[0] != chain[10] || got[len(got)-1] != chain[100] {
		t.Fatalf("replanAfter = %d checkpoints starting %v, want 10 from chain[10] to the tip", len(got), got)
	}
	// Commits lighter than the guess merge into one span.
	if got := replanAfter(chain, 0, 1, 1<<20, 0); !slices.Equal(got, []plumbing.Hash{chain[100]}) {
		t.Fatalf("light commits: got %v, want only the tip", got)
	}
	// Under a cap, they merge only up to it.
	want := []plumbing.Hash{chain[25], chain[50], chain[75], chain[100]}
	if got := replanAfter(chain, 0, 1, 1<<20, 25); !slices.Equal(got, want) {
		t.Fatalf("light commits capped at 25: got %v, want %v", got, want)
	}
}

func TestSpanLength(t *testing.T) {
	t.Parallel()
	chain := numberedChain(5)
	if got := spanLength(chain, plumbing.ZeroHash, chain[2]); got != 3 {
		t.Errorf("from the root to chain[2] = %d, want 3", got)
	}
	if got := spanLength(chain, chain[1], chain[4]); got != 3 {
		t.Errorf("chain[1] to chain[4] = %d, want 3", got)
	}
	if got := spanLength(chain, plumbing.NewHash("ffffffffffffffffffffffffffffffffffffffff"), chain[4]); got != 0 {
		t.Errorf("an off-chain start = %d, want 0", got)
	}
}

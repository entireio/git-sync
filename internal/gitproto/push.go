package gitproto

import (
	"bytes"
	"context"
	"crypto"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"entire.io/entire/git-sync/internal/sanitize"
	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/hash"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp/sideband"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/plumbing/transport"
)

// PushCommand represents a single ref update command.
type PushCommand struct {
	Name   plumbing.ReferenceName
	Old    plumbing.Hash
	New    plumbing.Hash
	Delete bool
}

// Pusher wraps target-side receive-pack state behind a smaller execution API.
// When OnRejection is non-nil, per-ref ng statuses invoke it instead of erroring;
// pack-level unpack failure remains fatal.
//
// Returned by NewPusher as a pointer so callers can attach OnRejection after
// construction without worrying about whether downstream strategies have
// already captured a value copy.
type Pusher struct {
	Conn        Conn
	Adv         *packp.AdvRefs
	Verbose     bool
	OnRejection func(refName plumbing.ReferenceName, status string)

	// MaxRefUpdates caps ref-update commands per receive-pack request. Zero
	// uses the env-or-default limit (see MaxRefUpdatesEnv); a positive value
	// overrides it — e.g. from the --target-max-ref-updates flag.
	MaxRefUpdates int

	// lastOutcomes holds what the target said about each ref in the most
	// recent Push* call on this Pusher, reset when that call starts. A caller
	// that infers "the ref landed" from a nil error needs THAT request's
	// answer, not a session-wide accumulation: the same ref name can be
	// pushed more than once in a run.
	lastOutcomes map[plumbing.ReferenceName]refAnswer
}

// refAnswer is one ref's entry in a decoded report-status.
type refAnswer struct {
	refused bool
	reason  string
}

// RefOutcome is what a target did with one ref command in a push.
type RefOutcome int

const (
	// RefOutcomeUnknown means the target said nothing about this ref: it did
	// not negotiate report-status, its report omitted this command, or no push
	// has carried the ref. Distinct from acceptance — silence is not something
	// the target authored — and distinct from refusal.
	RefOutcomeUnknown RefOutcome = iota
	// RefOutcomeApplied means the target reported "ok" for this ref.
	RefOutcomeApplied
	// RefOutcomeRefused means the target reported "ng" for this ref. Under
	// BestEffort that is survivable and the push still returns nil, which is
	// why asking is necessary at all.
	RefOutcomeRefused
)

// LastOutcome reports what the target did with name in the most recent Push*
// call on this Pusher, and the target's "ng" reason when it refused. Answers
// by value rather than handing out the Pusher's map, so a caller cannot mutate
// or race with push state it does not own.
func (p *Pusher) LastOutcome(name plumbing.ReferenceName) (RefOutcome, string) {
	answer, seen := p.lastOutcomes[name]
	switch {
	case seen && answer.refused:
		return RefOutcomeRefused, answer.reason
	case seen:
		return RefOutcomeApplied, ""
	default:
		return RefOutcomeUnknown, ""
	}
}

// pushStatusSink observes the target's per-ref answers for one request. A nil
// Rejected is what makes a per-ref "ng" fatal, so it stays the switch between
// best-effort and strict — recording outcomes must not quietly turn every push
// best-effort.
type pushStatusSink struct {
	Rejected func(plumbing.ReferenceName, string)
	Applied  func(plumbing.ReferenceName)
}

// fatalRejections reports whether a per-ref "ng" must fail the push.
func (s *pushStatusSink) fatalRejections() bool {
	return s == nil || s.Rejected == nil
}

// record files every per-ref status in a decoded report.
func (s *pushStatusSink) record(report *packp.ReportStatus) {
	if s == nil {
		return
	}
	for _, cs := range report.CommandStatuses {
		if cs.Status == "" || cs.Status == "ok" {
			if s.Applied != nil {
				s.Applied(cs.ReferenceName)
			}
			continue
		}
		if s.Rejected != nil {
			s.Rejected(cs.ReferenceName, cs.Status)
		}
	}
}

// beginPush clears the previous push's outcomes and returns the sink for this
// one. Applied is always recorded, so a strict caller — whose nil error really
// does prove every command landed — can be told so without a second round
// trip; Rejected is installed only when the caller opted into best-effort.
func (p *Pusher) beginPush() *pushStatusSink {
	p.lastOutcomes = nil
	sink := &pushStatusSink{
		Applied: func(name plumbing.ReferenceName) {
			p.answer(name, refAnswer{})
		},
	}
	if p.OnRejection != nil {
		sink.Rejected = func(name plumbing.ReferenceName, status string) {
			p.answer(name, refAnswer{refused: true, reason: status})
			p.OnRejection(name, status)
		}
	}
	return sink
}

func (p *Pusher) answer(name plumbing.ReferenceName, answer refAnswer) {
	if p.lastOutcomes == nil {
		p.lastOutcomes = make(map[plumbing.ReferenceName]refAnswer, 1)
	}
	p.lastOutcomes[name] = answer
}

// NewPusher builds a target-side push executor.
func NewPusher(conn Conn, adv *packp.AdvRefs, verbose bool) *Pusher {
	return &Pusher{Conn: conn, Adv: adv, Verbose: verbose}
}

// defaultMaxRefUpdatesPerPush bounds how many ref-update commands ride in a
// single receive-pack request. The default is deliberately conservative:
// GitHub returns 500 Internal Server Error when a single push updates ~10k refs
// at once but accepts 5k, so 5_000 mirrors a many-ref repo there without
// tripping its (undocumented) ceiling. entire-server tolerates far more — its
// hard cap is 25_000 (server/githttp.maxRefUpdateCommands) — so trusted callers
// pushing to entire-server raise this via MaxRefUpdatesEnv to cut round trips.
//
// Splitting is safe because the pack accompanying the first batch carries every
// object for the whole push: receive-pack commits the entire received pack into
// the object store (entire-server via CommitQuarantinedFanout, canonical git via
// tmp_objdir_migrate — neither prunes objects unreachable from the pushed tips),
// so the remaining batches only need to move ref pointers and carry no pack.
const defaultMaxRefUpdatesPerPush = 5_000

// MaxRefUpdatesEnv overrides defaultMaxRefUpdatesPerPush with a positive
// integer. Raise it for targets known to accept large ref-update pushes (e.g.
// entire-server, up to its 25_000 cap) to reduce round trips; lower it for a
// provider that rejects even the default. Invalid or non-positive values fall
// back to the default.
const MaxRefUpdatesEnv = "GITSYNC_MAX_REF_UPDATES_PER_PUSH"

// maxRefUpdatesPerPush is resolved once from the environment so the limit can be
// tuned per target without rebuilding (see MaxRefUpdatesEnv).
var maxRefUpdatesPerPush = resolveMaxRefUpdatesPerPush()

func resolveMaxRefUpdatesPerPush() int {
	if v := os.Getenv(MaxRefUpdatesEnv); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return defaultMaxRefUpdatesPerPush
}

// effectiveMaxRefUpdates resolves a per-push limit: a positive override wins,
// otherwise the env-or-default limit applies.
func effectiveMaxRefUpdates(maxRefUpdates int) int {
	if maxRefUpdates > 0 {
		return maxRefUpdates
	}
	return maxRefUpdatesPerPush
}

// chunkRefUpdates splits commands into batches no larger than limit. Input that
// already fits is returned as a single batch (including the empty slice, so
// callers preserve their one-request behavior).
func chunkRefUpdates(commands []PushCommand, limit int) [][]PushCommand {
	if len(commands) <= limit {
		return [][]PushCommand{commands}
	}
	batches := make([][]PushCommand, 0, (len(commands)+limit-1)/limit)
	for start := 0; start < len(commands); start += limit {
		end := min(start+limit, len(commands))
		batches = append(batches, commands[start:end])
	}
	return batches
}

// splitDeletes separates deletes from creates and updates, keeping the relative
// order within each group.
func splitDeletes(commands []PushCommand) (deletes, updates []PushCommand) {
	for _, c := range commands {
		if c.Delete {
			deletes = append(deletes, c)
		} else {
			updates = append(updates, c)
		}
	}
	return deletes, updates
}

// chunkPhase splits one phase of a split push, its deletes or its creates and
// updates, into batches no larger than limit. Unlike chunkRefUpdates it returns
// no batch for an empty phase, so that phase sends no request.
func chunkPhase(commands []PushCommand, limit int) [][]PushCommand {
	if len(commands) == 0 {
		return nil
	}
	return chunkRefUpdates(commands, limit)
}

// IsRefRejection reports whether err is made up only of refs the target
// refused, with no transport or other failure joined in. Such a push can go on
// with its remaining refs.
func IsRefRejection(err error) bool {
	switch e := err.(type) { //nolint:errorlint // walks every layer of the wrap tree itself, which errors.As cannot.
	case nil:
		return false
	case *RefRejectedError:
		return true
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			if !IsRefRejection(inner) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return IsRefRejection(e.Unwrap())
	default:
		return false
	}
}

// pushDeletes sends the delete batches of a split push, ahead of its creates and
// updates. A target checks a create against the refs it holds minus those
// deleted in the same request. So a create of X sent before the request that
// deletes X/y is refused.
//
// A delete the target refuses, such as its current branch or a protected one,
// must not stall the rest of the mirror. So pushDeletes carries on with the
// remaining batches, since a later delete may be the one that clears the way
// for a create, and returns those refusals joined in rejected. The caller then
// still sends the creates and updates. Any other error, such as a transport
// failure, stops at once and comes back in err, and the caller sends nothing
// more.
func pushDeletes(
	ctx context.Context,
	conn Conn,
	adv *packp.AdvRefs,
	batches [][]PushCommand,
	total int,
	verbose bool,
	statuses *pushStatusSink,
) (rejected, err error) {
	var refusals []error
	for i, batch := range batches {
		if err := pushCommandsBatch(ctx, conn, adv, batch, false, statuses); err != nil {
			if !IsRefRejection(err) {
				return errors.Join(refusals...), err
			}
			refusals = append(refusals, err)
			continue
		}
		logRefUpdateBatch(conn, verbose, i+1, total, len(batch))
	}
	return errors.Join(refusals...), nil
}

// splitFirstBatch peels off the first batch (up to limit) so a push can carry
// the pack with that batch and send the remainder as ref-only follow-ups. rest
// is nil when commands already fit in a single request.
func splitFirstBatch(commands []PushCommand, limit int) (first, rest []PushCommand) {
	if len(commands) <= limit {
		return commands, nil
	}
	return commands[:limit], commands[limit:]
}

// logRefUpdateBatch reports completion of one ref-update batch to the progress
// writer. Ref-only follow-up batches push with progress suppressed (their
// sideband carries nothing but a bare "target:" line per batch), so this is the
// only per-batch signal; it stays quiet unless verbose and the push actually
// spanned multiple batches.
func logRefUpdateBatch(conn Conn, verbose bool, batchNum, totalBatches, refs int) {
	if !verbose || totalBatches <= 1 {
		return
	}
	w := conn.ProgressWriter()
	if w == nil {
		w = os.Stderr
	}
	fmt.Fprintf(w, "target: pushed ref-update batch %d/%d (%d refs)\n", batchNum, totalBatches, refs)
}

// PushPack streams a pack to the target.
func (p *Pusher) PushPack(ctx context.Context, commands []PushCommand, pack io.ReadCloser) error {
	return pushPack(ctx, p.Conn, p.Adv, commands, pack, p.MaxRefUpdates, p.Verbose, p.beginPush())
}

// PushCommands sends ref-only updates. Creates/updates carry an empty pack;
// delete-only pushes carry no pack. See the package-level pushCommands.
func (p *Pusher) PushCommands(ctx context.Context, commands []PushCommand) error {
	return pushCommands(ctx, p.Conn, p.Adv, commands, p.MaxRefUpdates, p.Verbose, p.beginPush())
}

// PushObjects encodes and pushes locally materialized objects.
func (p *Pusher) PushObjects(ctx context.Context, commands []PushCommand, store storer.Storer, hashes []plumbing.Hash) error {
	return pushObjects(ctx, p.Conn, p.Adv, commands, store, hashes, p.MaxRefUpdates, p.Verbose, p.beginPush())
}

// ErrAtomicPushUnsupported is returned by PushObjectsAtomic when the target
// does not advertise the atomic capability.
var ErrAtomicPushUnsupported = errors.New("target does not support atomic pushes")

// PushObjectsAtomic pushes like PushObjects, but in one receive-pack request
// that asks the target to apply every command or none of them. It ignores
// MaxRefUpdates, since splitting the commands would break that promise.
func (p *Pusher) PushObjectsAtomic(ctx context.Context, commands []PushCommand, store storer.Storer, hashes []plumbing.Hash) error {
	if !p.Adv.Capabilities.Supports(capability.Atomic) {
		return ErrAtomicPushUnsupported
	}
	return pushObjectsBatch(ctx, p.Conn, p.Adv, commands, store, hashes, p.Verbose, p.beginPush(), true)
}

// buildUpdateRequest builds the receive-pack update request.
func buildUpdateRequest(
	adv *packp.AdvRefs,
	commands []PushCommand,
	verbose bool,
) (*packp.UpdateRequests, bool, bool, error) {
	req := &packp.UpdateRequests{}
	if sb := PreferredSideband(&adv.Capabilities); sb != "" {
		req.Capabilities.Set(sb)
	}
	if adv.Capabilities.Supports(capability.ReportStatus) {
		req.Capabilities.Set(capability.ReportStatus)
	}
	// Echo the target's object-format: receive-pack treats a client that
	// omits it as sha1 and refuses the push on a sha256 repository.
	format := AdvRefsObjectFormat(adv)
	if format != formatcfg.UnsetObjectFormat {
		req.Capabilities.Set(capability.ObjectFormat, string(format))
	}

	hasDelete := false
	hasUpdates := false
	for _, cmd := range commands {
		c := &packp.Command{Name: cmd.Name, Old: wireHash(cmd.Old, format)}
		if cmd.Delete {
			c.New = wireHash(plumbing.ZeroHash, format)
			hasDelete = true
		} else {
			c.New = cmd.New
			hasUpdates = true
		}
		req.Commands = append(req.Commands, c)
	}

	if hasDelete {
		if !adv.Capabilities.Supports(capability.DeleteRefs) {
			return nil, false, false, errors.New("target does not support delete-refs")
		}
		req.Capabilities.Set(capability.DeleteRefs)
	}

	_ = verbose // progress handling is server-side in HTTP mode
	return req, hasDelete, hasUpdates, nil
}

// leaseFailureMarkers are receive-pack ng reason substrings that indicate the
// captured target tip didn't match what was on the server at push time. Match
// is case-insensitive. CommandStatusErr.Status is a free-form string in go-git,
// so substring matching is the only option absent upstream sentinels.
var leaseFailureMarkers = []string{
	"stale info",
	"fetch first",
	"non-fast-forward",
	"does not match",
}

// IsLeaseFailure reports whether a receive-pack ng reason indicates the
// captured target tip no longer matched at push time. Callers that downgrade
// per-ref rejections to warnings (BestEffort) must still treat these as fatal
// to preserve --force-with-lease semantics.
func IsLeaseFailure(status string) bool {
	lowered := strings.ToLower(status)
	for _, marker := range leaseFailureMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return false
}

// annotateLeaseFailure wraps a lease-failure CommandStatusErr with a retry/
// override hint. Other receive-pack errors pass through unchanged.
func annotateLeaseFailure(err error) error {
	cs, ok := commandStatusErr(err)
	if !ok {
		return err
	}
	if !IsLeaseFailure(cs.Status) {
		return err
	}
	return fmt.Errorf("%w (target ref %s moved or differs from session start; rerun, or use --force-blind to overwrite)", err, cs.ReferenceName)
}

// ErrTargetRefMoved is reported (wrapped) when a push to the target was rejected
// because the target ref changed concurrently between this run's plan and its
// push — a benign, retryable compare-and-swap / lease miss rather than a real
// failure. Test for it with errors.Is(err, ErrTargetRefMoved); the concrete
// error in the chain is a *RefRejectedError. Re-exported publicly as
// gitsync.ErrTargetRefMoved.
//
// A split push that goes on past refused deletes joins every refusal into one
// error, so a match can sit next to permanent refusals in the same error.
var ErrTargetRefMoved = errors.New("target ref moved concurrently")

// RefRejectedError is a single per-ref "ng" status returned by the target's
// receive-pack report-status. Ref is the rejected ref; Reason is the raw,
// server-defined reason text — the git wire protocol carries no structured error
// code, so Reason is free-form and server-specific. Reach it with errors.As.
// Rejections git-sync can prove are concurrent target-ref moves additionally
// satisfy errors.Is(err, ErrTargetRefMoved), letting callers branch on the cause
// without substring-matching Reason themselves. Re-exported publicly as
// gitsync.RefRejectedError.
//
// When a single push rejects multiple refs, report-status surfaces the first
// failing ref (go-git follows canonical git here), so Ref/Reason reflect that
// first ref; any others resurface on the next attempt. The ErrTargetRefMoved
// classification cannot be reproduced by external construction (the deciding
// field is unexported by design) — to exercise errors.Is in a downstream test,
// wrap the sentinel directly: fmt.Errorf("...: %w", gitsync.ErrTargetRefMoved).
type RefRejectedError struct {
	Ref    string // the rejected ref, e.g. "refs/heads/main"
	Reason string // raw receive-pack ng reason, e.g. "remote ref has changed"

	moved bool  // git-sync's mode-independent judgment: an unambiguous concurrent move
	err   error // underlying error; preserves *packp.CommandStatusErr (+ any lease-hint annotation)
}

// Error is safe on a zero-value/externally-constructed RefRejectedError (one
// with no wrapped err), so embedders can build &RefRejectedError{Ref, Reason}
// in tests without a nil panic.
func (e *RefRejectedError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("ref %s rejected: %s", e.Ref, e.Reason)
	}
	// The wrapped error renders the server's raw status, and this is the string
	// the CLI prints — sanitizing only the Reason field would leave the path
	// users actually see unfiltered. Unwrap still exposes the original error,
	// so errors.Is/As behaviour is unchanged.
	return sanitize.Text(e.err.Error())
}

// Unwrap exposes the underlying receive-pack error so existing
// errors.As(*packp.CommandStatusErr) checks — and substring inspection of the
// message — keep working byte-for-byte for callers that have not migrated.
func (e *RefRejectedError) Unwrap() error { return e.err }

// Is matches ErrTargetRefMoved only when this rejection is a concurrent
// target-ref move. Other rejections remain reachable via errors.As but are not
// ErrTargetRefMoved.
func (e *RefRejectedError) Is(target error) bool {
	return target == ErrTargetRefMoved && e.moved
}

// concurrentMoveMarkers are receive-pack ng reasons that UNAMBIGUOUSLY mean the
// target ref changed under us between plan and push — a clean compare-and-swap /
// lease miss that a plain retry resolves. "Changed" covers both an existing ref
// moving to a new tip AND a planned-absent ref appearing: each is a concurrent
// push of the same repo winning the race, and each self-heals on the next run
// (re-plan against the new state usually no-ops). Deliberately NARROWER than
// leaseFailureMarkers: "non-fast-forward" / "fetch first" are excluded because an
// update that is legitimately non-fast-forward and wasn't force-pushed looks
// identical to a race, and treating it as a benign move would mask a real
// "needs --force" failure.
//
// This set is server-specific by design. "remote ref has changed" is
// entire-server's update-side compare-and-swap rejection
// (storage.ErrReferenceHasChanged): the planned old hash no longer matches the
// target tip. "already exists" is the same CAS on the create side — git-sync
// only emits a create command (old = zero hash) for a ref it found ABSENT at
// plan time, so the server reporting it present at push time can only mean a
// concurrent sync created it first. That makes "already exists" exactly as
// unambiguous a race as "remote ref has changed", just for the create rather
// than the update path; both are the rejections git-sync's own targets emit, and
// the cases that matter in practice. (entire-server's bootstrap-mode planner has
// a separate "target ref ... already exists" *planning* error, but that never
// reaches receive-pack report-status, so it can't surface here.)
//
// "stale info" is git's force-with-lease lease-miss phrasing, kept for
// consistency with leaseFailureMarkers and defence-in-depth; note it is
// primarily a client-side status, so it may not arrive as a server ng reason on
// every target. Stock git servers phrase a CAS miss differently again
// ("failed to update ref" / "cannot lock ref ... but expected ..."), which this
// set does NOT match — so against a non-entire target a genuine race may fall
// through to a plain rejection. Extend this set as new server phrasings are
// observed. Match is case-insensitive substring (Reason is free-form; see
// RefRejectedError).
var concurrentMoveMarkers = []string{
	"remote ref has changed",
	"already exists",
	"stale info",
}

// isConcurrentMove reports whether a receive-pack ng reason is an unambiguous
// concurrent target-ref move (see concurrentMoveMarkers).
func isConcurrentMove(reason string) bool {
	lowered := strings.ToLower(reason)
	for _, marker := range concurrentMoveMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return false
}

// commandStatusErr extracts go-git's per-ref CommandStatusErr from err's chain.
// errors.As is EXACT about value-vs-pointer, and the form go-git uses is not
// part of its API contract: today report.Error() returns the error BY VALUE
// (value receiver Error(), constructed by value in report_status.go), but go-git
// is an alpha dependency and could switch to a *CommandStatusErr. A target that
// only matches one form would silently stop classifying every rejection if the
// other showed up — the exact failure a pointer-only target caused before. So we
// try the value form first (the current reality) and fall back to the pointer
// form. TestAsRefRejectedError_RealReportStatusPath drives go-git's real
// report.Error() so a deeper type change still fails loud in CI.
func commandStatusErr(err error) (packp.CommandStatusErr, bool) {
	var byVal packp.CommandStatusErr
	if errors.As(err, &byVal) {
		return byVal, true
	}
	var byPtr *packp.CommandStatusErr
	if errors.As(err, &byPtr) && byPtr != nil {
		return *byPtr, true
	}
	return packp.CommandStatusErr{}, false
}

// asRefRejectedError wraps a target receive-pack report-status "ng" error in
// a typed *RefRejectedError so callers can branch on errors.As /
// errors.Is(err, ErrTargetRefMoved) instead of substring-matching the free-form
// reason themselves. Inputs that are not a per-ref command status (e.g. an
// unpack-status error) pass through unchanged. The input is preserved via Unwrap,
// so the message and the underlying packp.CommandStatusErr stay reachable.
func asRefRejectedError(err error) error {
	cs, ok := commandStatusErr(err)
	if !ok {
		// Not a per-ref status — an unpack failure, say. Still text the server
		// wrote, so filter how it renders while leaving the chain intact for
		// errors.Is/As.
		return &sanitizedError{err: err}
	}
	return &RefRejectedError{
		Ref: cs.ReferenceName.String(),
		// The reason is free-form text authored by the target server, and it
		// travels into terminal output and --json results. Strip control
		// characters so an escape sequence cannot redraw the line a rejection
		// was printed on. Classification still runs on the raw status, so
		// filtering cannot change whether a rejection counts as a concurrent
		// move.
		Reason: sanitize.Text(cs.Status),
		moved:  isConcurrentMove(cs.Status),
		err:    err,
	}
}

// sanitizedError renders a server-authored error with control characters
// stripped while leaving the original reachable through Unwrap, so errors.Is
// and errors.As keep matching exactly what they matched before.
type sanitizedError struct{ err error }

func (e *sanitizedError) Error() string { return sanitize.Text(e.err.Error()) }
func (e *sanitizedError) Unwrap() error { return e.err }

// sendReceivePack encodes and POSTs a receive-pack request, then decodes the report.
func sendReceivePack(
	ctx context.Context,
	conn Conn,
	req *packp.UpdateRequests,
	packData io.Reader,
	verbose bool,
	statuses *pushStatusSink,
) error {
	var header bytes.Buffer
	if err := req.Encode(&header); err != nil {
		return fmt.Errorf("encode update-request: %w", err)
	}
	// The push body is io.MultiReader(header, packData); packData comes
	// from a live upload-pack pipe and isn't rewindable, so a mid-stream
	// 401 can't trigger PostRPCStreamBody's normal helper retry. Probe
	// for auth requirements with a same-shape POST first.
	if hc, ok := conn.(*HTTPConn); ok {
		hc.EnsureAuthForService(ctx, transport.ReceivePackService)
	}
	body := io.Reader(bytes.NewReader(header.Bytes()))
	if packData != nil {
		body = io.MultiReader(body, packData)
	}
	reader, err := PostRPCStreamBody(ctx, conn, transport.ReceivePackService, body, false, "receive-pack push")
	if err != nil {
		return fmt.Errorf("target receive-pack: %w", err)
	}
	defer reader.Close()

	// Unwrap sideband if negotiated; stream server-side progress to stderr
	// when verbose so long-running pushes show "Resolving deltas ..." etc.
	var respReader io.Reader = reader
	switch {
	case req.Capabilities.Supports(capability.Sideband64k):
		dem := sideband.NewDemuxer(sideband.Sideband64k, reader)
		dem.Progress = progressSink(verbose, "target: ", conn.ProgressWriter())
		respReader = dem
	case req.Capabilities.Supports(capability.Sideband):
		dem := sideband.NewDemuxer(sideband.Sideband, reader)
		dem.Progress = progressSink(verbose, "target: ", conn.ProgressWriter())
		respReader = dem
	}

	if req.Capabilities.Supports(capability.ReportStatus) {
		report := &packp.ReportStatus{}
		if err := report.Decode(respReader); err != nil {
			return fmt.Errorf("decode report-status: %w", err)
		}
		if statuses.fatalRejections() {
			if err := report.Error(); err != nil {
				// git-sync never asks for an atomic push, so a target that
				// refused one ref still applied the others it reported "ok".
				// Record those before failing, so a caller can tell what
				// landed. Refusals stay unrecorded: in strict mode they are
				// the error. An unpack failure applied nothing.
				if report.UnpackStatus == "ok" {
					statuses.record(report)
				}
				return fmt.Errorf("report-status: %w", asRefRejectedError(annotateLeaseFailure(err)))
			}
			// Nothing was refused and refusals are fatal, so this nil really
			// does mean the target applied every command it reported.
			statuses.record(report)
			return nil
		}
		if report.UnpackStatus != "" && report.UnpackStatus != "ok" {
			// Server-authored, and formatted directly rather than wrapped, so
			// it needs filtering here — the sibling branch above gets it from
			// sanitizedError.
			return fmt.Errorf("report-status: unpack error: %s", sanitize.Text(report.UnpackStatus))
		}
		// A conforming receive-pack reports one status per command, so a
		// command this report never mentions stays RefOutcomeUnknown. That is
		// deliberately not a refusal: nothing was refused, so nothing should
		// fail, but the silence is also not the target confirming the ref, and
		// a caller that has to know can go and look.
		statuses.record(report)
	}
	return nil
}

// pushObjects pushes locally-materialized objects to the target.
//
// A push within the per-request ref-update limit (see effectiveMaxRefUpdates)
// is a single atomic receive-pack request. A larger push is split: the
// materialized pack — which carries every object for the whole push — rides
// with the first batch of object-bearing commands, and the remaining refs move
// as ref-only updates because the objects are already committed. Deletes go in
// their own requests before any of that, so a create is never refused for a
// ref that a later request would have removed (see pushDeletes). If the
// updates then fail on their own, for example on a timeout or a pack size
// limit, the deleted refs are already gone. The next sync converges.
func pushObjects(
	ctx context.Context,
	conn Conn,
	adv *packp.AdvRefs,
	commands []PushCommand,
	store storer.Storer,
	hashes []plumbing.Hash,
	maxRefUpdates int,
	verbose bool,
	statuses *pushStatusSink,
) error {
	limit := effectiveMaxRefUpdates(maxRefUpdates)
	if len(commands) <= limit {
		return pushObjectsBatch(ctx, conn, adv, commands, store, hashes, verbose, statuses, false)
	}

	deletes, updates := splitDeletes(commands)
	deleteBatches := chunkPhase(deletes, limit)
	first, rest := splitFirstBatch(updates, limit)
	restBatches := chunkPhase(rest, limit)
	total := len(deleteBatches) + len(restBatches)
	if len(first) > 0 {
		total++
	}
	rejected, err := pushDeletes(ctx, conn, adv, deleteBatches, total, verbose, statuses)
	if err != nil {
		return errors.Join(rejected, err)
	}
	if len(first) == 0 {
		return rejected
	}
	if err := pushObjectsBatch(ctx, conn, adv, first, store, hashes, verbose, statuses, false); err != nil {
		return errors.Join(rejected, err)
	}
	done := len(deleteBatches) + 1
	logRefUpdateBatch(conn, verbose, done, total, len(first))
	return errors.Join(rejected, pushCommandBatches(ctx, conn, adv, restBatches, done, total, verbose, statuses))
}

// pushObjectsBatch encodes the selected objects into a pack and sends one
// receive-pack request for commands.
//
// Delta selection runs synchronously up front via
// packfile.DeltaSelector. The selected objects are then handed back to
// a packfile.Encoder behind a passthrough ObjectSelector, so the
// encoder's write phase (Encode → encode(objects)) streams pack bytes
// continuously into an io.Pipe to the HTTP request body. This avoids
// the mid-stream stall that occurs when Encode runs selection itself —
// CDN edges treat the resulting idle gap as a stalled upload and close
// the connection. See go-git PR #2142 for the API hook.
func pushObjectsBatch(
	ctx context.Context,
	conn Conn,
	adv *packp.AdvRefs,
	commands []PushCommand,
	store storer.Storer,
	hashes []plumbing.Hash,
	verbose bool,
	statuses *pushStatusSink,
	atomic bool,
) error {
	req, _, hasUpdates, err := buildUpdateRequest(adv, commands, verbose)
	if err != nil {
		return err
	}
	if atomic {
		req.Capabilities.Set(capability.Atomic)
	}
	if !hasUpdates {
		return sendReceivePack(ctx, conn, req, nil, verbose, statuses)
	}

	progressDest := progressSink(verbose, "target: ", conn.ProgressWriter())

	stopSelect := startSelectionProgress(progressDest)
	objects, err := packfile.NewDeltaSelector(store).ObjectsToPack(hashes, 10)
	stopSelect(len(objects), err)
	if err != nil {
		return fmt.Errorf("select objects to pack: %w", err)
	}

	useRefDeltas := !adv.Capabilities.Supports(capability.OFSDelta)
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		cw := &countingWriter{w: pw}
		stopWrite := startPackWriteProgress(cw, progressDest)
		enc := packfile.NewEncoder(cw, store, useRefDeltas,
			packfile.WithObjectSelector(precomputedSelector{objects: objects}))
		var closeErr error
		if _, err := enc.Encode(hashes, 10); err != nil {
			closeErr = pw.CloseWithError(fmt.Errorf("encode packfile: %w", err))
		} else {
			closeErr = pw.Close()
		}
		// Finish the progress line before signalling done. The caller may
		// write to the same progress writer as soon as it receives.
		stopWrite()
		done <- closeErr
	}()

	err = sendReceivePack(ctx, conn, req, pr, verbose, statuses)
	_ = pr.Close()
	encodeErr := <-done
	if err != nil {
		return err
	}
	return encodeErr
}

// precomputedSelector is a packfile.ObjectSelector that returns a
// fixed []*packfile.ObjectToPack, ignoring its arguments. It is the
// passthrough used by PushObjects to feed pre-selected objects back
// into packfile.Encoder via WithObjectSelector. Used exactly once per
// pushObjects call and not exposed outside this package.
type precomputedSelector struct {
	objects []*packfile.ObjectToPack
}

func (p precomputedSelector) ObjectsToPack(_ []plumbing.Hash, _ uint) ([]*packfile.ObjectToPack, error) {
	return p.objects, nil
}

// countingWriter wraps an io.Writer and tracks total bytes written.
// The count is read by the progress ticker concurrently with the
// encoder's writes, so the counter is atomic.
type countingWriter struct {
	w io.Writer
	n atomic.Int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n.Add(int64(n))
	if err != nil {
		return n, fmt.Errorf("counting writer: %w", err)
	}
	return n, nil
}

func (cw *countingWriter) Count() int64 { return cw.n.Load() }

// startSelectionProgress emits in-place "selecting deltas, elapsed X"
// updates every 500ms during the synchronous delta-selection phase of
// pushObjects. The returned stop function takes the number of selected
// objects and the selection error (nil on success); on success it
// finalizes the line with a permanent "selected N objects in Y"
// summary, on error it just stops the ticker without claiming success.
// When dest is nil (non-verbose mode) returns a no-op stop, so
// callers don't need to special-case verbosity.
//
// Selection has no observable byte progress — go-git's DeltaSelector
// is opaque to the caller — so elapsed time is the only signal we can
// surface to keep long selections from looking like a hang.
func startSelectionProgress(dest io.Writer) func(objectCount int, err error) {
	if dest == nil {
		return func(int, error) {}
	}
	start := time.Now()
	ticker := time.NewTicker(500 * time.Millisecond)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				fmt.Fprintf(dest, "selecting deltas, elapsed %s\r",
					time.Since(start).Round(time.Second))
			}
		}
	}()
	return func(objectCount int, err error) {
		ticker.Stop()
		close(stop)
		<-done
		if err != nil {
			return
		}
		fmt.Fprintf(dest, "selected %d objects in %s\n",
			objectCount, time.Since(start).Round(time.Second))
	}
}

// startPackWriteProgress emits in-place "encoding pack: N MB, elapsed
// X" updates every 500ms while the encoder writes pack bytes through
// cw. The returned stop function finalizes the line with a permanent
// "encoded pack" summary. Single-use, typically via defer. When dest
// is nil returns a no-op stop.
//
// This is the second of two phases visible to a materialized push:
// startSelectionProgress runs synchronously first, then
// startPackWriteProgress takes over once selection has completed and
// the encoder begins streaming bytes to the request body.
func startPackWriteProgress(cw *countingWriter, dest io.Writer) func() {
	if dest == nil {
		return func() {}
	}
	start := time.Now()
	ticker := time.NewTicker(500 * time.Millisecond)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				fmt.Fprintf(dest, "encoding pack: %s, elapsed %s\r",
					HumanBytes(cw.Count()), time.Since(start).Round(time.Second))
			}
		}
	}()
	return func() {
		ticker.Stop()
		close(stop)
		<-done
		fmt.Fprintf(dest, "encoded pack: %s in %s\n",
			HumanBytes(cw.Count()), time.Since(start).Round(time.Second))
	}
}

// HumanBytes renders a byte count in IEC-ish binary units (e.g. "47.3 MB"),
// scaling decimal precision down as the value grows. Shared by the progress
// and batching output across syncer, strategy, and gitproto.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	value := float64(n) / float64(div)
	suffix := []string{"KB", "MB", "GB", "TB", "PB"}[exp]
	if value >= 100 {
		return fmt.Sprintf("%.0f %s", value, suffix)
	}
	if value >= 10 {
		return fmt.Sprintf("%.1f %s", value, suffix)
	}
	return fmt.Sprintf("%.2f %s", value, suffix)
}

// pushPack pushes a pack stream (relay) to the target.
func pushPack(
	ctx context.Context,
	conn Conn,
	adv *packp.AdvRefs,
	commands []PushCommand,
	pack io.ReadCloser,
	maxRefUpdates int,
	verbose bool,
	statuses *pushStatusSink,
) error {
	for _, cmd := range commands {
		if cmd.Delete {
			_ = pack.Close()
			return errors.New("pack push only supports create and update actions")
		}
	}

	// The pack carries every object for all commands, so it rides with the
	// first batch; once committed the remaining refs update without re-sending
	// objects. This keeps each request under the target's per-push ref-update
	// limit (see effectiveMaxRefUpdates).
	first, rest := splitFirstBatch(commands, effectiveMaxRefUpdates(maxRefUpdates))

	req, _, _, err := buildUpdateRequest(adv, first, verbose)
	if err != nil {
		_ = pack.Close()
		return err
	}

	err = sendReceivePack(ctx, conn, req, pack, verbose, statuses)
	closeErr := pack.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return fmt.Errorf("close pack: %w", closeErr)
	}

	if len(rest) > 0 {
		return pushCommands(ctx, conn, adv, rest, maxRefUpdates, verbose, statuses)
	}
	return nil
}

// pushCommands sends ref update commands that move no new objects to the
// target — the referenced objects already exist there.
//
// A create/update command still carries a valid empty pack (12-byte header,
// zero objects, trailing checksum). Pack-less creates are legal git, but some
// receive-pack implementations read a pack header for every non-delete command
// and fail with a truncated-pack error when the request body ends after the
// commands; an explicit empty pack satisfies them and stays valid for servers
// that tolerate the pack-less form. Delete-only pushes carry no pack, as git
// requires.
//
// Commands within the per-request limit go in one request. A larger push sends
// every delete before the creates and updates (see pushDeletes).
func pushCommands(
	ctx context.Context,
	conn Conn,
	adv *packp.AdvRefs,
	commands []PushCommand,
	maxRefUpdates int,
	verbose bool,
	statuses *pushStatusSink,
) error {
	limit := effectiveMaxRefUpdates(maxRefUpdates)
	if len(commands) <= limit {
		return pushCommandBatches(ctx, conn, adv, [][]PushCommand{commands}, 0, 1, verbose, statuses)
	}
	deletes, updates := splitDeletes(commands)
	deleteBatches := chunkPhase(deletes, limit)
	updateBatches := chunkPhase(updates, limit)
	total := len(deleteBatches) + len(updateBatches)
	rejected, err := pushDeletes(ctx, conn, adv, deleteBatches, total, verbose, statuses)
	if err != nil {
		return errors.Join(rejected, err)
	}
	return errors.Join(rejected, pushCommandBatches(ctx, conn, adv, updateBatches, len(deleteBatches), total, verbose, statuses))
}

// pushCommandBatches sends each batch as its own ref-only request, stopping at
// the first error. done is the number of batches of the same push already sent
// and total the number in the whole push, both used for progress.
func pushCommandBatches(
	ctx context.Context,
	conn Conn,
	adv *packp.AdvRefs,
	batches [][]PushCommand,
	done, total int,
	verbose bool,
	statuses *pushStatusSink,
) error {
	for i, batch := range batches {
		// Ref-only batches carry no useful target progress. So suppress the
		// empty sideband (verbose=false) and report completion here, which
		// keeps a large push from printing a bare "target:" line per batch.
		if err := pushCommandsBatch(ctx, conn, adv, batch, false, statuses); err != nil {
			return err
		}
		logRefUpdateBatch(conn, verbose, done+i+1, total, len(batch))
	}
	return nil
}

// pushCommandsBatch sends one receive-pack request for a single batch of
// ref-only commands; the referenced objects must already exist on the target.
func pushCommandsBatch(
	ctx context.Context,
	conn Conn,
	adv *packp.AdvRefs,
	commands []PushCommand,
	verbose bool,
	statuses *pushStatusSink,
) error {
	req, _, hasUpdates, err := buildUpdateRequest(adv, commands, verbose)
	if err != nil {
		return err
	}
	var packData io.Reader
	if hasUpdates {
		packData = bytes.NewReader(emptyPack(adv))
	}
	return sendReceivePack(ctx, conn, req, packData, verbose, statuses)
}

// emptyPackHeader is the fixed 12-byte prefix of any packfile with zero
// objects: the "PACK" signature, version 2, and an object count of 0.
var emptyPackHeader = []byte{'P', 'A', 'C', 'K', 0, 0, 0, 2, 0, 0, 0, 0}

// A valid empty pack is emptyPackHeader followed by the trailing checksum over
// it. The bytes depend only on the hash algorithm, so the two possibilities are
// computed once at package load rather than on every PushCommands call.
var (
	emptyPackSHA1   = buildEmptyPack(crypto.SHA1)
	emptyPackSHA256 = buildEmptyPack(crypto.SHA256)
)

func buildEmptyPack(algo crypto.Hash) []byte {
	h := hash.New(algo)
	_, _ = h.Write(emptyPackHeader)
	return append(slices.Clone(emptyPackHeader), h.Sum(nil)...)
}

// emptyPack returns a valid packfile containing zero objects whose trailing
// checksum matches the target's advertised object format: SHA-256 repositories
// get a 32-byte trailer; everything else uses the 20-byte SHA-1 trailer.
func emptyPack(adv *packp.AdvRefs) []byte {
	if AdvRefsObjectFormat(adv) == formatcfg.SHA256 {
		return emptyPackSHA256
	}
	return emptyPackSHA1
}

// zeroHashSHA256 is the null object id of a sha256 repository. plumbing.ZeroHash
// is format-unset and encodes as 40 hex zeros, which a sha256 receive-pack
// rejects as a malformed id.
var zeroHashSHA256, _ = plumbing.FromHex(strings.Repeat("0", 64))

// wireHash returns h as it must appear in a receive-pack command for a
// repository of the given object format. Only the null id needs rewriting:
// a real id already carries its own length.
//
// In go-git v6 an id carries its format, so a sha256 null id is not == to
// plumbing.ZeroHash, which is format-unset. Test for a null id with IsZero,
// never == plumbing.ZeroHash: the comparison is silently false for any id
// read from a sha256 remote.
func wireHash(h plumbing.Hash, format formatcfg.ObjectFormat) plumbing.Hash {
	if format == formatcfg.SHA256 && h.IsZero() {
		return zeroHashSHA256
	}
	return h
}

// progressSink returns a line-prefixing io.Writer suitable for
// sideband.Demuxer.Progress. When verbose is false it returns nil so the
// demuxer discards progress frames without allocating. Passing a non-nil
// dest routes the prefixed lines through that writer instead of os.Stderr,
// which lets a live progress reporter coordinate output.
func progressSink(verbose bool, prefix string, dest io.Writer) io.Writer {
	if !verbose {
		return nil
	}
	if dest == nil {
		dest = os.Stderr
	}
	// Sideband progress is written by the remote. Filter it before it reaches a
	// terminal: the line prefix limits how much a hostile server can spoof, but
	// an escape sequence could still redraw earlier output.
	return &prefixedLineWriter{w: sanitize.Writer(dest), prefix: prefix, atLineStart: true}
}

// prefixedLineWriter prepends a fixed prefix to each line of input written
// to the wrapped writer. Git sideband progress arrives as chunks that may
// contain '\n' between full lines or '\r' for in-place updates ("Resolving
// deltas:  12%\r"); both are treated as line terminators so the next chunk
// gets a fresh prefix.
type prefixedLineWriter struct {
	w           io.Writer
	prefix      string
	atLineStart bool
}

func (p *prefixedLineWriter) Write(b []byte) (int, error) {
	consumed := 0
	for len(b) > 0 {
		if p.atLineStart {
			if _, err := io.WriteString(p.w, p.prefix); err != nil {
				return consumed, fmt.Errorf("write prefix: %w", err)
			}
			p.atLineStart = false
		}
		i := bytes.IndexAny(b, "\r\n")
		var chunk []byte
		if i < 0 {
			chunk = b
		} else {
			chunk = b[:i+1]
			p.atLineStart = true
		}
		n, err := p.w.Write(chunk)
		consumed += n
		if err != nil {
			return consumed, fmt.Errorf("write chunk: %w", err)
		}
		b = b[len(chunk):]
	}
	return consumed, nil
}

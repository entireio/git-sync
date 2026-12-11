package gitsync

import (
	"context"
	"errors"
)

// ProtocolMode controls source-side protocol negotiation.
type ProtocolMode string

// ProtocolAuto negotiates v2 and falls back to v1; ProtocolV1 and ProtocolV2
// pin the choice.
//
// ProtocolV1 is incompatible with SyncPolicy.AllowEmptySource: the unborn-HEAD
// cross-check that policy requires exists only in v2's ls-refs, so pinning v1
// is rejected at the request edge rather than failing every run with an error
// that looks like the source is withholding refs.
const (
	ProtocolAuto ProtocolMode = "auto"
	ProtocolV1   ProtocolMode = "v1"
	ProtocolV2   ProtocolMode = "v2"
)

// OperationMode controls high-level sync semantics.
type OperationMode string

const (
	ModeSync      OperationMode = "sync"
	ModeReplicate OperationMode = "replicate"
)

// Endpoint identifies a remote Git endpoint.
type Endpoint struct {
	URL string `json:"url"`

	// FollowInfoRefsRedirect, when true, rewrites this endpoint's
	// effective host to the final URL returned by /info/refs after
	// HTTP redirects. Subsequent git RPCs (git-upload-pack,
	// git-receive-pack) then target the redirected host directly.
	// Matches vanilla git's smart-HTTP behaviour for discovery-aware
	// servers that 307 /info/refs to a hosting replica.
	FollowInfoRefsRedirect bool `json:"followInfoRefsRedirect,omitempty"`
}

// ProgressKind names what a ProgressEvent reports landing on the target.
type ProgressKind string

const (
	// ProgressTempRefAdvanced reports a checkpoint push that moved a
	// batched bootstrap's refs/gitsync/bootstrap/... resume marker forward.
	ProgressTempRefAdvanced ProgressKind = "temp-ref-advanced"
	// ProgressRefCreated reports a branch, tag or other ref created on the
	// target.
	ProgressRefCreated ProgressKind = "ref-created"
)

// ProgressEvent is one update a bootstrap landed on the target. See
// Options.OnProgress.
type ProgressEvent struct {
	Kind ProgressKind
	// Ref is the target ref the event is about: the temp ref for
	// ProgressTempRefAdvanced, the created ref otherwise.
	Ref string
	// Hash is the hash Ref now points at.
	Hash string
}

// EndpointAuth carries explicit per-request auth and TLS settings.
// It is resolved through an AuthProvider rather than embedded in Endpoint so
// endpoint identity does not also become the public auth-precedence boundary.
type EndpointAuth struct {
	Username      string `json:"username"`
	Token         string `json:"token"`
	BearerToken   string `json:"bearerToken"`
	SkipTLSVerify bool   `json:"skipTlsVerify"`
}

// EndpointRole identifies whether auth is being resolved for the source or target.
type EndpointRole string

const (
	SourceRole EndpointRole = "source"
	TargetRole EndpointRole = "target"
)

// AuthProvider resolves auth for a request endpoint.
type AuthProvider interface {
	AuthFor(ctx context.Context, endpoint Endpoint, role EndpointRole) (EndpointAuth, error)
}

// StaticAuthProvider returns fixed source and target auth values.
type StaticAuthProvider struct {
	Source EndpointAuth `json:"source"`
	Target EndpointAuth `json:"target"`
}

// AuthFor implements AuthProvider.
func (p StaticAuthProvider) AuthFor(_ context.Context, _ Endpoint, role EndpointRole) (EndpointAuth, error) { //nolint:unparam // implements AuthProvider interface
	if role == TargetRole {
		return p.Target, nil
	}
	return p.Source, nil
}

// RefMapping is an explicit source-to-target ref mapping.
type RefMapping struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// RefScope constrains which refs a request manages. AllRefs broadens scope
// to every refs/* on the source (branches, tags, notes, pulls, custom
// namespaces) and implies SyncPolicy.IncludeTags. ExcludeRefPrefixes
// subtracts namespaces from auto-discovery (useful for trimming
// refs/pull/* when mirroring open-source GitHub repos under AllRefs);
// explicit Mappings are not subject to it.
type RefScope struct {
	Branches           []string     `json:"branches"`
	Mappings           []RefMapping `json:"mappings"`
	AllRefs            bool         `json:"allRefs,omitempty"`
	ExcludeRefPrefixes []string     `json:"excludeRefPrefixes,omitempty"`
	// IncludeRefPrefixes narrows auto-discovery to the named namespaces: with
	// any set, a ref outside all of them is neither pushed nor pruned.
	// Exclusions still apply within them, and explicit Mappings are exempt
	// from both. Every entry must start with refs/.
	//
	// It narrows the request's scope, not the source ref listing: ls-refs still
	// asks for refs/ under AllRefs, so an empty in-scope set stays
	// distinguishable from a source that advertised nothing (AllowEmptyScope).
	IncludeRefPrefixes []string `json:"includeRefPrefixes,omitempty"`
	// ExcludeRefs subtracts exact ref names from auto-discovery: matched
	// whole (not by prefix), so a caller can reserve a directory-anchor name
	// like refs/heads/entire without also excluding its children
	// (refs/heads/entire/foo). Not applied to explicit Mappings.
	ExcludeRefs []string `json:"excludeRefs,omitempty"`
	// IndependentHistoryRefPrefixes names namespaces whose refs each carry
	// their own history, sharing no commits and next to no objects with any
	// other ref: one orphan history per ref, like per-session checkpoint refs.
	// It does not change which refs are synced or pruned. It only shrinks the
	// haves the relay fetch offers the source: a target ref under one of these
	// prefixes is offered only when the run updates it, as its own old value,
	// because an unchanged one cannot shorten a pack the other refs need.
	// Replicate relays and sync's incremental relay honor it; sync's closure
	// fetch for fast-forward checks and bootstrap keep every target tip.
	//
	// Each entry is matched as a literal string prefix, after trimming
	// surrounding whitespace, against target ref names, which are the names
	// after Mappings apply. No globs, and no implied path boundary: end a
	// namespace with a slash, as in refs/entire/checkpoints/, or it also
	// matches refs/entire/checkpoints-old. Every entry must start with refs/.
	//
	// Naming a namespace whose refs do share history keeps the copy correct
	// and complete, but the source then resends objects the target already
	// holds. The larger pack can exceed a pack size limit (unstable's
	// MaxPackBytes) or a server's request or pack limits, so a transfer that
	// succeeded without the option can fail with it.
	IndependentHistoryRefPrefixes []string `json:"independentHistoryRefPrefixes,omitempty"`
}

// SyncPolicy controls high-level sync behavior. BestEffort downgrades per-ref
// receive-pack rejections to warnings; pack-level failures remain fatal.
//
// ForceWithLease and ForceBlind both allow non-fast-forward branch updates and
// tag retargets; they differ in how the push command's expected-old value is
// set. ForceWithLease sends the target tip captured at session start, so
// receive-pack rejects updates where the target moved during the run (the
// "lease"). ForceBlind sends a zero expected-old, telling receive-pack to
// overwrite regardless of the current target value — matching `git push
// --force` semantics. The two are mutually exclusive.
type SyncPolicy struct {
	Mode           OperationMode `json:"mode"`
	IncludeTags    bool          `json:"includeTags"`
	ForceWithLease bool          `json:"forceWithLease,omitempty"`
	ForceBlind     bool          `json:"forceBlind,omitempty"`
	Prune          bool          `json:"prune"`
	BestEffort     bool          `json:"bestEffort,omitempty"`
	// Atomic applies to a sync that translates a SHA256 source into a SHA1
	// target. It pushes every ref update, and the notes recording their
	// origin, in one atomic receive-pack request: the target takes all of
	// them or none. The request is never split, so it ignores the
	// per-request ref-update limit (TargetMaxRefUpdates). A target that
	// does not advertise atomic is refused, and so is a run that does not
	// translate.
	Atomic bool `json:"atomic,omitempty"`
	// RetranslateTags applies to a sync that translates a SHA256 source into
	// a SHA1 target. It translates the tags the target already has, which
	// are otherwise skipped, and records the origin notes their commits
	// lack, as when a push landed a tag but the target refused its notes.
	// The tags themselves are never changed. A tag whose translation differs
	// from the target's gets no notes. It translates the history of every
	// tag on each run, so turn it on to repair notes, not on every run.
	RetranslateTags bool `json:"retranslateTags,omitempty"`
	// TrustOriginNotes applies to a sync that translates a SHA256 source
	// into a SHA1 target. A commit the source's refs/notes/sha1-origin
	// records must convert back to the SHA1 commit its note names before
	// new commits are built on it or a ref is taken as up to date, or the
	// sync fails. Commits converted by convert-sha256 before v0.11.0, or
	// with --rewrite-messages, do not convert back. TrustOriginNotes builds on their notes unchecked, so
	// anyone who can write that notes ref picks the SHA1 parents of the
	// commits synced.
	TrustOriginNotes bool `json:"trustOriginNotes,omitempty"`
	// CopyCommitHeaders and TranslateCommitHeaders apply to a sync that
	// translates a SHA256 source into a SHA1 target. They name commit
	// headers git does not convert, which the translation otherwise
	// refuses because one might embed an object ID. A copied header is kept
	// byte for byte. A translated header holds one object ID, mapped as a
	// parent is. change-id is always copied. Give the lists convert-sha256
	// was given, or the commits do not convert back to their SHA1 originals.
	CopyCommitHeaders      []string     `json:"copyCommitHeaders,omitempty"`
	TranslateCommitHeaders []string     `json:"translateCommitHeaders,omitempty"`
	Protocol               ProtocolMode `json:"protocol"`
	// MaxHaves caps the haves each fetch offers the source. Zero, the
	// default, offers the tip of every ref the target holds, so the source
	// leaves out everything the target already has.
	//
	// On a target with thousands of refs that many haves cost the source
	// seconds before it sends the first pack byte. A cap bounds that cost:
	// RecommendedMaxHaves is the limit git fetch uses. The haves offered are
	// then the old values of the refs the run changes, the default branch,
	// main and master, and after those the other branches, tags and refs in
	// name order, as many as fit. A replicate run that changes more refs
	// than half the cap relays them in groups, each its own fetch and push,
	// so a failure can leave the earlier groups on the target.
	//
	// The copy is correct and complete either way. With a cap the source
	// resends objects that only a tip past the cap would have covered, such
	// as the history of a new ref that builds on a branch outside the
	// offered ones. The larger pack can exceed a pack size limit or a
	// server's request limit, so a transfer that succeeds without a cap can
	// fail with one.
	MaxHaves int `json:"maxHaves,omitempty"`
	// SourceAssertedEmpty and TargetAssertedEmpty are your authoritative
	// statements that the source and target repositories hold no refs at all
	// — from a repository-state query on each side, not from a ref listing.
	//
	// git-sync cannot determine either and will not guess. Ref hiding is
	// invisible to the client by design, on both legs and independently:
	// uploadpack.hideRefs can reduce a populated source's ls-refs response to
	// an unborn-HEAD line alone, and receive.hideRefs can reduce a populated
	// target's receive-pack advertisement to the bare capabilities^{}
	// sentinel. Neither is distinguishable from a genuinely empty repository.
	// The target case is the sharper one: receive.hideRefs and
	// uploadpack.hideRefs are separate settings, so a ref hidden from the push
	// side is still served to fetchers — a target wrongly judged empty is one
	// whose readers see refs the source does not have.
	//
	// Supply these only from a source of truth that sees past hiding. Without
	// them Replicate reports ErrSourceEmptyUnverified or
	// ErrTargetEmptyUnverified and never claims convergence.
	//
	// They are necessary inputs, never sufficient ones: Replicate
	// independently requires an empty advertisement on each side, an unborn
	// HEAD on the source, no ref names dropped as invalid on either, and no
	// visible target ref, before it will report convergence. Those checks can
	// only refuse — they never turn an absent assertion into a success.
	SourceAssertedEmpty bool `json:"sourceAssertedEmpty,omitempty"`
	TargetAssertedEmpty bool `json:"targetAssertedEmpty,omitempty"`

	// AllowEmptySource opts into treating a verified-empty source as an
	// outcome instead of an error. When source and target are both verified
	// empty (see the asserted-empty fields above) Replicate succeeds with zero
	// plans and ExecutionSummary.Converged set; when the target holds refs the
	// two have diverged and it fails with ErrSourceEmptyTargetPopulated rather
	// than deleting them; when either side's emptiness cannot be established it
	// fails with the matching unverified error.
	//
	// Two requirements, both rejected at the request edge rather than silently
	// ignored:
	//
	//   - Mode must be ModeReplicate. Sync, Bootstrap and Fetch have no
	//     convergence outcome to report.
	//   - RefScope.AllRefs must be set. Under a narrower scope the source ref
	//     listing is itself narrowed, so an empty result says nothing about the
	//     repository as a whole, and the target's refs — which are never
	//     scope-filtered — cannot be judged against a partial view of the
	//     source.
	//
	// Convergence additionally requires protocol v2 on the source leg, because
	// the unborn-HEAD cross-check has no v1 equivalent. See ProtocolV1.
	//
	// Off by default: leave it unset and an empty source errors exactly as it
	// always has.
	AllowEmptySource bool `json:"allowEmptySource,omitempty"`

	// AllowEmptyScope opts into treating an empty IN-SCOPE desired set as
	// ordinary work rather than an error, so the target's in-scope refs prune.
	// It says nothing about the repository as a whole: the source must still
	// advertise at least one ref, which separates "this namespace is empty"
	// from "this source showed us nothing", the case AllowEmptySource covers.
	//
	// Replicate only, requires RefScope.IncludeRefPrefixes, and mutually
	// exclusive with AllowEmptySource, whose claim needs the unscoped listing.
	AllowEmptyScope bool `json:"allowEmptyScope,omitempty"`
}

// Validate enforces SyncPolicy invariants at the request edge.
func (p SyncPolicy) Validate() error {
	if p.ForceWithLease && p.ForceBlind {
		return errors.New("ForceWithLease and ForceBlind are mutually exclusive")
	}
	if p.Mode == ModeReplicate && (p.ForceWithLease || p.ForceBlind) {
		return errors.New("replicate does not support force flags; use sync instead")
	}
	// Sync, Bootstrap and Fetch have no convergence outcome, so they would
	// accept the policy, carry it all the way into the syncer, and then fail
	// with the historical "no source refs matched" — leaving the caller no way
	// to learn their safety policy was a no-op. The AllRefs half of the same
	// requirement needs the scope and is enforced where both are in view.
	if p.AllowEmptySource && p.Mode != ModeReplicate {
		return errors.New("AllowEmptySource applies to replicate only; set Mode to ModeReplicate or use Replicate")
	}
	// v1 has no unborn-HEAD signal, so the cross-check this policy requires can
	// never be satisfied over it: every run would fail, and the failure would
	// read as the source withholding refs rather than as the caller's own
	// protocol choice. ProtocolAuto is fine — it negotiates v2 wherever the
	// server supports it.
	if p.AllowEmptySource && p.Protocol == ProtocolV1 {
		return errors.New("AllowEmptySource requires protocol v2 on the source; v1 cannot report an unborn HEAD, so emptiness can never be corroborated")
	}
	// Only replicate's empty-set branch consults the policy; elsewhere the run
	// returns the historical error and keeps the refs the caller meant to prune.
	if p.AllowEmptyScope && p.Mode != ModeReplicate {
		return errors.New("AllowEmptyScope applies to replicate only; set Mode to ModeReplicate or use Replicate")
	}
	// Without prune there is no effect to deliver: the run turns the historical
	// error into a green zero-plan pass and leaves the refs it was set to reap.
	if p.AllowEmptyScope && !p.Prune {
		return errors.New("AllowEmptyScope requires Prune; without it an empty in-scope set has nothing to do")
	}
	return nil
}

// ProbeRequest inspects source refs and optional target capabilities.
type ProbeRequest struct {
	Source             Endpoint     `json:"source"`
	Target             *Endpoint    `json:"target"`
	IncludeTags        bool         `json:"includeTags"`
	AllRefs            bool         `json:"allRefs,omitempty"`
	ExcludeRefPrefixes []string     `json:"excludeRefPrefixes,omitempty"`
	Protocol           ProtocolMode `json:"protocol"`
	CollectStats       bool         `json:"collectStats"`
}

// PlanRequest computes ref actions without pushing.
type PlanRequest struct {
	Source       Endpoint   `json:"source"`
	Target       Endpoint   `json:"target"`
	Scope        RefScope   `json:"scope"`
	Policy       SyncPolicy `json:"policy"`
	CollectStats bool       `json:"collectStats"`
}

// SyncRequest executes a sync between two remotes.
type SyncRequest struct {
	Source       Endpoint   `json:"source"`
	Target       Endpoint   `json:"target"`
	Scope        RefScope   `json:"scope"`
	Policy       SyncPolicy `json:"policy"`
	CollectStats bool       `json:"collectStats"`
}

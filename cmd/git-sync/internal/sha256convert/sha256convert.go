// Package sha256convert implements a one-off SHA1 → SHA256 conversion for a
// single repository. It fetches a pack from a remote SHA1 repository, over
// HTTP(S) or a git remote helper such as git-remote-entire, into a temporary
// on-disk SHA1 bare repo, then walks every reachable object and re-emits it
// under SHA256 into a new bare repo at the user-supplied path.
//
// Objects are converted by package translate, as git converts them for
// extensions.compatObjectFormat, so signatures are kept and each converted
// object converts back to its SHA1 original. Submodules are not supported
// yet, so any submodule gitlink fails the run before the target is written.
//
// The SHA1 → SHA256 mapping is preserved, so the original hashes stay
// recoverable: by default as a refs/notes/sha1-origin notes ref in the
// converted repo (disable with --no-origin-notes), and optionally as a
// sidecar TSV via --write-mapping.
package sha256convert

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage/filesystem"

	gitsync "entire.io/entire/git-sync"
	"entire.io/entire/git-sync/internal/auth"
	"entire.io/entire/git-sync/internal/convert"
	"entire.io/entire/git-sync/internal/gitproto"
	"entire.io/entire/git-sync/internal/planner"
	"entire.io/entire/git-sync/internal/redact"
	"entire.io/entire/git-sync/internal/translate"
	"entire.io/entire/git-sync/internal/validation"
)

// Request describes a single SHA1 → SHA256 conversion.
//
// Scope is intentionally fixed: every branch and every annotated/lightweight
// tag on the source is always converted. Partial scope risks stranding
// cross-branch references in commit messages, which defeats the point of a
// one-off cutover. AllRefs additionally pulls in refs/notes and other custom
// namespaces; ExcludeRefPrefixes subtracts from that. Server-internal
// pull/merge-request namespaces are excluded from AllRefs by default (see
// IncludePullRefs) because they carry unmerged foreign code.
type Request struct {
	SourceURL                    string
	SourceAuth                   gitsync.EndpointAuth
	SourceFollowInfoRefsRedirect bool

	// TargetDir is where the SHA256 bare repository is written. It may be
	// empty when TargetURL is set, and the conversion then goes to a
	// temporary directory removed after a successful push.
	TargetDir string

	// TargetURL, when set, is an existing SHA256 repository the converted
	// refs and objects are pushed to once the conversion, and --check when
	// requested, succeed. Only refs the target lacks are created. A ref the
	// target holds at another object fails the run before anything is
	// pushed.
	TargetURL  string
	TargetAuth gitsync.EndpointAuth

	AllRefs            bool
	ExcludeRefPrefixes []string

	// IncludePullRefs opts back into converting the server-internal
	// pull/merge-request namespaces (refs/pull/*, refs/pull-requests/*,
	// refs/merge-requests/*) that AllRefs would otherwise pull in. They
	// are excluded by default: those refs hold code proposed from forks
	// and other branches — foreign to the repository until merged — and
	// the converted repo is typically mirrored onward with
	// `git push --mirror`, where a destination forge may surface them as
	// ordinary refs and republish unreviewed code as repo content. No
	// effect without AllRefs (the namespaces are out of scope anyway).
	IncludePullRefs bool

	ProtocolMode gitsync.ProtocolMode
	Verbose      bool
	Progress     bool
	Check        bool

	// VerifyTips converts every converted ref tip back to SHA1 and checks
	// that it matches the source tip, after the Check steps. A tip matches
	// only when its whole history converts back byte for byte. It turns on
	// Check and cannot be combined with RewriteMessages, whose rewritten
	// objects no longer convert back.
	VerifyTips bool

	// SignMode selects the post-conversion attestation strategy. ""
	// and SignModeNone sign nothing; SignModeTips runs
	// `git tag -s converted/<branch> <tip>` for every converted branch,
	// attesting the entire reachable history of each branch via its
	// tip's parent chain. (A future "all" mode could sign every commit
	// and tag.) SignKey is passed to git as `-u <SignKey>`; leave empty
	// to use the repo's default signing identity.
	SignMode string
	SignKey  string

	KeepSourceObjects bool

	// MappingFile, when non-empty, is a path to which a TSV of every
	// translated object's SHA1 → SHA256 mapping is written. Useful for
	// rewriting external systems that reference old commit hashes.
	MappingFile string

	// RewriteMessages rewrites SHA1 hashes found in commit and tag messages
	// to the SHA256 hashes of the objects they name. Off by default: git's
	// own conversion never touches messages, and a rewritten object no
	// longer converts back to its original SHA1 object, so its signatures
	// stop verifying.
	RewriteMessages bool

	// CommitHeaders names commit headers git does not convert that the
	// conversion copies or translates instead of refusing the commit. An
	// object a translated header names must be reachable from a converted
	// ref, or the run fails.
	CommitHeaders translate.Headers

	// SkipOriginNotes disables the refs/notes/sha1-origin output that
	// records each translated commit's original SHA1. Off by default
	// (notes are written).
	SkipOriginNotes bool

	// Out receives human-readable status lines. Nil means os.Stderr.
	Out io.Writer

	// Quiet drops the status lines. The Result, and so the summary the
	// caller prints from it, is unaffected.
	Quiet bool
}

// Counts tallies converted objects by kind. Tags counts annotated tag
// objects only. A lightweight tag is a ref naming a commit and has no
// object of its own, see RefCounts.
type Counts struct {
	Blobs   int `json:"blobs"`
	Trees   int `json:"trees"`
	Commits int `json:"commits"`
	Tags    int `json:"tags"`
}

// String lists the object counts by kind.
func (c Counts) String() string {
	return fmt.Sprintf("%s, %s, %s, %s",
		plural(c.Blobs, "blob", "blobs"), plural(c.Trees, "tree", "trees"),
		plural(c.Commits, "commit", "commits"), plural(c.Tags, "annotated tag", "annotated tags"))
}

// RefCounts tallies converted refs by kind. AnnotatedTags is how many of
// the Tags refs name a tag object rather than a commit. Other counts refs
// outside refs/heads/ and refs/tags/, such as refs/notes/*.
type RefCounts struct {
	Branches      int `json:"branches"`
	Tags          int `json:"tags"`
	AnnotatedTags int `json:"annotatedTags"`
	Other         int `json:"other"`
}

// countRefs sorts the converted refs by kind, reading each tip's object
// type from reachable.
func countRefs(desired map[plumbing.ReferenceName]planner.DesiredRef, reachable map[plumbing.Hash]plumbing.ObjectType) RefCounts {
	var c RefCounts
	for _, d := range desired {
		switch {
		case d.TargetRef.IsBranch():
			c.Branches++
		case d.TargetRef.IsTag():
			c.Tags++
			if reachable[d.SourceHash] == plumbing.TagObject {
				c.AnnotatedTags++
			}
		default:
			c.Other++
		}
	}
	return c
}

// String lists the non-zero kinds, splitting tags into lightweight and
// annotated.
func (c RefCounts) String() string {
	var parts []string
	if c.Branches > 0 {
		parts = append(parts, plural(c.Branches, "branch", "branches"))
	}
	if c.Tags > 0 {
		var kinds []string
		if light := c.Tags - c.AnnotatedTags; light > 0 {
			kinds = append(kinds, formatCount(light)+" lightweight")
		}
		if c.AnnotatedTags > 0 {
			kinds = append(kinds, formatCount(c.AnnotatedTags)+" annotated")
		}
		parts = append(parts, plural(c.Tags, "tag", "tags")+" ("+strings.Join(kinds, ", ")+")")
	}
	if c.Other > 0 {
		parts = append(parts, plural(c.Other, "other ref", "other refs"))
	}
	return strings.Join(parts, ", ")
}

// Result is the conversion summary, suitable for JSON output.
type Result struct {
	SourceURL     string `json:"sourceUrl"`
	TargetDir     string `json:"targetDir,omitempty"`
	TargetURL     string `json:"targetUrl,omitempty"`
	RefsPushed    int    `json:"refsPushed,omitempty"`
	ObjectsPushed int    `json:"objectsPushed,omitempty"`
	// pushRan says the push started, so RefsPushed is a count rather than
	// a push that never happened.
	pushRan              bool
	Protocol             string    `json:"protocol"`
	RefsConverted        int       `json:"refsConverted"`
	Refs                 RefCounts `json:"refs"`
	Head                 *Head     `json:"head,omitempty"`
	Counts               Counts    `json:"counts"`
	MessageRewrites      int       `json:"messageRewrites"`
	AmbiguousMessageRefs []string  `json:"ambiguousMessageRefs,omitempty"`
	SkippedPullRefs      int       `json:"skippedPullRefs,omitempty"`
	OriginNotesRef       string    `json:"originNotesRef,omitempty"`
	MappingFile          string    `json:"mappingFile,omitempty"`
	SignedTags           []string  `json:"signedTags,omitempty"`
	// KeptTags lists the attestation tags the target already held for the
	// same commits, from an earlier run. They stay, so the tags of the same
	// name in SignedTags never reach the target.
	KeptTags []string `json:"keptTags,omitempty"`
	Checks   []Check  `json:"checks,omitempty"`
	TempDir  string   `json:"tempDir,omitempty"`
}

// Head is the branch the converted repository's HEAD points at, with the
// commit it names before and after the conversion.
type Head struct {
	Ref    string `json:"ref"`
	SHA1   string `json:"sha1"`
	SHA256 string `json:"sha256"`
}

// Check is one named verification step from --check, with the result
// and a short detail string suitable for logging/JSON output.
//
// Skipped distinguishes "this check passed" from "this check did not
// run" — e.g. fsck when git is not on PATH, or HEAD on a tags-only
// conversion. Skipped implies OK so callers that only branch on OK
// still treat it as non-fatal; callers that need a stricter signal
// (CI gating, audit logs) should branch on Skipped first.
type Check struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Skipped bool   `json:"skipped,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// Names of the post-conversion checks runChecks reports.
const (
	checkConfig = "config"
	checkHEAD   = "HEAD"
	checkRefs   = "refs"
	checkFsck   = "git fsck --full"
)

// previewMax caps how many items from a potentially-long list (ambiguous
// prefixes, signed tags) are inlined into a Lines() summary before
// switching to a "(N more)" suffix.
const previewMax = 5

// previewJoin renders items as a comma-separated list, inlining at most
// previewMax of them and appending ", ... (N more<suffix>)" when the list
// is longer. suffix points at where the full list lives (e.g.
// "; full list in --json"); pass "" for none.
func previewJoin(items []string, suffix string) string {
	if len(items) <= previewMax {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s, ... (%d more%s)",
		strings.Join(items[:previewMax], ", "), len(items)-previewMax, suffix)
}

// Lines satisfies the human-readable output contract used by other
// git-sync subcommands. It is a block of labelled rows, printed after the
// per-phase status lines, that records what the run produced. A run that
// failed part way shows only the rows it reached.
func (r Result) Lines() []string {
	var rows [][2]string
	add := func(label, value string) { rows = append(rows, [2]string{label, value}) }

	source := r.SourceURL
	if r.Protocol != "" {
		source += " (protocol " + r.Protocol + ")"
	}
	add("source", source)
	if r.TargetURL != "" {
		add("target", r.TargetURL)
	}
	if r.TargetDir != "" {
		add("repo", r.TargetDir+" (sha256, bare)")
	}
	// A run that failed before the conversion finished has nothing to count.
	if r.Counts != (Counts{}) || r.RefsConverted > 0 {
		add("objects", r.Counts.String())
		refs := formatCount(r.RefsConverted) + " converted"
		if kinds := r.Refs.String(); kinds != "" {
			refs += ": " + kinds
		}
		add("refs", refs)
		if r.pushRan {
			add("", formatCount(r.RefsPushed)+" pushed")
		}
	}
	if r.Head != nil {
		add("HEAD", r.Head.Ref)
		add("", "sha1    "+r.Head.SHA1)
		add("", "sha256  "+r.Head.SHA256)
	}
	if r.OriginNotesRef != "" {
		add("notes", fmt.Sprintf("%s maps each commit to its SHA1: git notes --ref=%s show <sha256>",
			r.OriginNotesRef, strings.TrimPrefix(r.OriginNotesRef, "refs/notes/")))
	}
	if r.MappingFile != "" {
		add("mapping", r.MappingFile)
	}
	if n := len(r.SignedTags); n > 0 {
		add("signed", fmt.Sprintf("%s: %s", plural(n, "attestation tag", "attestation tags"),
			previewJoin(r.SignedTags, "; full list in --json")))
		if k := len(r.KeptTags); k > 0 {
			add("", fmt.Sprintf("%s already on the target from an earlier run, kept instead: %s",
				plural(k, "tag was", "tags were"), previewJoin(r.KeptTags, "; full list in --json")))
		}
	}
	if r.MessageRewrites > 0 {
		add("messages", fmt.Sprintf("rewrote %s in commit and tag messages",
			plural(r.MessageRewrites, "SHA1 reference", "SHA1 references")))
	}
	if n := len(r.AmbiguousMessageRefs); n > 0 {
		add("warning", fmt.Sprintf("%s in messages left unrewritten, look them up in the mapping file: %s",
			plural(n, "ambiguous SHA1 prefix", "ambiguous SHA1 prefixes"), previewJoin(r.AmbiguousMessageRefs, "")))
	}
	if r.SkippedPullRefs > 0 {
		add("skipped", plural(r.SkippedPullRefs, "pull/merge-request ref", "pull/merge-request refs")+
			" (refs/pull/*, refs/pull-requests/*, refs/merge-requests/*). Pass --include-pull-refs to convert them.")
	}
	if r.TempDir != "" {
		add("kept", "source objects in "+r.TempDir)
	}

	width := 0
	for _, row := range rows {
		width = max(width, len(row[0]))
	}
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		lines = append(lines, fmt.Sprintf("%-*s  %s", width, row[0], row[1]))
	}
	return lines
}

// Run performs the conversion described by req.
func Run(ctx context.Context, req Request) (Result, error) {
	out := req.Out
	switch {
	case req.Quiet:
		out = io.Discard
	case out == nil:
		out = os.Stderr
	}
	st := newStatus(out, req.Progress)
	// Verbose runs write protocol and sideband detail to stderr while a
	// phase runs, which an in-place line would garble.
	if req.Verbose {
		st.live = false
	}
	res, err := run(ctx, req, st)
	st.abort(err)
	// Set the summary the caller prints next apart from the status lines.
	if st.live {
		fmt.Fprintln(out)
	}
	return res, err
}

//nolint:maintidx // run is a linear orchestrator over distinct phases (fetch, discover, init, translate, refs, notes, mapping, sign, check, push). Each phase is short and isolated, and splitting them into helpers would obscure the pipeline.
func run(ctx context.Context, req Request, st *status) (Result, error) {
	if req.SourceURL == "" {
		return Result{}, errors.New("convert-sha256 requires --source-url")
	}
	if req.TargetDir == "" && req.TargetURL == "" {
		return Result{}, errors.New("convert-sha256 requires a target directory or a target URL")
	}
	if err := req.CommitHeaders.Validate(); err != nil {
		return Result{}, err //nolint:wrapcheck // the message names the header.
	}
	if req.TargetURL != "" {
		if err := validation.ValidateEndpoints(req.SourceURL, req.TargetURL); err != nil {
			return Result{}, fmt.Errorf("validate endpoints: %w", err)
		}
	}
	// Enforce the documented invariant: every branch and every tag is
	// always converted. Otherwise the partial set could strand
	// cross-branch hash references in commit and tag messages, which
	// the message-rewrite pass is built to keep intact.
	if bad := protectedExcludePrefixes(req.ExcludeRefPrefixes); len(bad) > 0 {
		return Result{}, fmt.Errorf("convert-sha256 refuses --exclude-ref-prefix values that would drop branches or tags: %s (only namespaces outside refs/heads/ and refs/tags/ may be excluded)", strings.Join(bad, ", "))
	}
	switch req.SignMode {
	case "", SignModeNone, SignModeTips:
	default:
		return Result{}, fmt.Errorf("convert-sha256: unknown --sign-mode %q (valid: %s, %s)", req.SignMode, SignModeNone, SignModeTips)
	}
	if req.VerifyTips && req.RewriteMessages {
		return Result{}, errors.New("convert-sha256: --verify-tips cannot be combined with --rewrite-messages, whose rewritten commits and tags no longer convert back to their SHA1 originals")
	}

	// Probe the push target before any conversion work, so a wrong URL,
	// missing credentials or a SHA1 target fail in seconds rather than
	// after a long conversion. pushConverted reads the target again.
	if req.TargetURL != "" {
		p := st.begin("Checking "+redact.URL(req.TargetURL), nil)
		conn, _, err := openTarget(ctx, req)
		if err != nil {
			return Result{}, err
		}
		_ = conn.Close()
		p.done(redact.URL(req.TargetURL) + " is a reachable SHA256 repository")
	}

	targetDir := req.TargetDir
	if targetDir == "" {
		dir, err := os.MkdirTemp("", "git-sync-sha256-target-")
		if err != nil {
			return Result{}, fmt.Errorf("create temp dir: %w", err)
		}
		targetDir = dir
	}
	// removeTempTarget removes a temporary target directory when the run
	// fails before the conversion completes. A completed conversion stays on
	// disk if a later step fails, as one in a TargetDir would, and is
	// removed once it has been pushed.
	tempTarget := req.TargetDir == "" && !req.KeepSourceObjects
	removeTempTarget := tempTarget
	defer func() {
		if removeTempTarget {
			_ = os.RemoveAll(targetDir)
		}
	}()

	targetCreated, err := ensureEmptyTarget(targetDir)
	if err != nil {
		return Result{}, err
	}
	// cleanupTarget restores the target directory to its state before the
	// run when the conversion fails. A directory this run created is
	// removed. One the user created, empty, keeps only what it held.
	// --keep-source-objects keeps partial state for inspection.
	cleanupTarget := true
	defer func() {
		if cleanupTarget && !req.KeepSourceObjects {
			cleanupConvertedTarget(targetDir, targetCreated)
		}
	}()

	tempDir, err := os.MkdirTemp("", "git-sync-sha256-src-")
	if err != nil {
		return Result{}, fmt.Errorf("create temp dir: %w", err)
	}
	cleanupTemp := true
	defer func() {
		if cleanupTemp {
			_ = os.RemoveAll(tempDir)
		}
	}()

	// Credentials embedded in the URL (https://user:token@host/...) must
	// never reach status output, the JSON result, or — worst of all — the
	// signed attestation tag message, which is permanent and gets pushed.
	// The fetch path keeps the original req.SourceURL; only these
	// human-facing / persisted copies are redacted.
	redactedSourceURL := redact.URL(req.SourceURL)

	// Build the result struct early so error paths can surface
	// what little ran successfully. In particular, --keep-source-objects
	// exists to debug failures, so cleanupTemp must flip and TempDir
	// must be in the result *before* any later error return; otherwise
	// the temp store gets wiped on exactly the runs that need it.
	// A failed conversion removes the target unless --keep-source-objects
	// is set, so the target is otherwise reported once the conversion
	// completes.
	res := Result{SourceURL: redactedSourceURL}
	if req.KeepSourceObjects {
		res.TargetDir = targetDir
	}
	if req.TargetURL != "" {
		res.TargetURL = redact.URL(req.TargetURL)
	}
	if req.KeepSourceObjects {
		cleanupTemp = false
		res.TempDir = tempDir
	}

	srcRepo, err := git.PlainInit(tempDir, true)
	if err != nil {
		return res, fmt.Errorf("init temporary SHA1 store: %w", err)
	}

	// Source connection + ref discovery -----------------------------------
	// Scope is fixed: always include every branch and every tag. AllRefs
	// extends to refs/notes/* and other namespaces; ExcludeRefPrefixes
	// can subtract from that under AllRefs. Pull/merge-request namespaces
	// are excluded by default (foreign code) unless --include-pull-refs.
	planCfg := planner.PlanConfig{
		IncludeTags:        true,
		AllRefs:            req.AllRefs,
		ExcludeRefPrefixes: effectiveExcludePrefixes(req.ExcludeRefPrefixes, req.AllRefs, req.IncludePullRefs),
	}
	listing := st.begin("Listing refs on "+redactedSourceURL, nil)
	conn, refService, sourceRefList, err := openSource(ctx, req, planCfg)
	if err != nil {
		return res, err
	}
	defer conn.Close()
	refService.Verbose = req.Verbose

	sourceRefs := gitproto.RefHashMap(sourceRefList)
	desired, _, err := planner.BuildDesiredRefs(sourceRefs, planCfg)
	if err != nil {
		return res, fmt.Errorf("build desired refs: %w", err)
	}
	if len(desired) == 0 {
		return res, errors.New("no source refs matched the requested scope")
	}

	// Surface how many pull/merge-request refs the default exclusion
	// dropped, so an --all-refs run doesn't silently omit them. Only
	// meaningful when we actually excluded them.
	res.Protocol = refService.Protocol
	listed := fmt.Sprintf("Found %s to convert on %s", plural(len(desired), "ref", "refs"), redactedSourceURL)
	if req.AllRefs && !req.IncludePullRefs {
		if skipped := countForeignPullRefs(sourceRefs); skipped > 0 {
			res.SkippedPullRefs = skipped
			listed += ", skipping " + plural(skipped, "pull/merge-request ref", "pull/merge-request refs")
		}
	}
	listing.done(listed)

	// Refuse before any further I/O if the source carries refs that
	// would collide with our side outputs. writeRefs runs before
	// writeOriginNotes / signBranchTips, so without this check the
	// later side-output write would silently clobber the source ref.
	if err := checkSideOutputCollision(desired, req.SkipOriginNotes, req.SignMode == SignModeTips); err != nil {
		return res, err
	}

	// Fetch into temp SHA1 store ------------------------------------------
	fetching := st.begin("Fetching "+plural(len(desired), "ref", "refs"), nil)
	gpDesired := convert.DesiredRefs(desired)
	if err := refService.FetchToStore(ctx, srcRepo.Storer, conn, gpDesired, nil); err != nil &&
		!errors.Is(err, git.NoErrAlreadyUpToDate) {
		return res, fmt.Errorf("fetch source pack: %w", err)
	}
	fetching.done(fmt.Sprintf("Fetched %s over protocol %s", plural(len(desired), "ref", "refs"), refService.Protocol))

	// Discover the reachable set before initializing the target, so a
	// submodule fails the run before anything is converted.
	rootSHA1s := make([]plumbing.Hash, 0, len(desired))
	for _, d := range desired {
		rootSHA1s = append(rootSHA1s, d.SourceHash)
	}
	discCounter := new(atomic.Int64)
	discovering := st.begin("Walking history", func() string {
		return formatCount(int(discCounter.Load())) + " objects"
	})
	reachable, err := discoverReachable(ctx, srcRepo.Storer, rootSHA1s, discCounter)
	if err != nil {
		return res, fmt.Errorf("discover reachable objects: %w", err)
	}
	discovering.done(fmt.Sprintf("Found %s reachable from them", plural(len(reachable), "object", "objects")))

	// Discovery succeeded — safe to materialize the SHA256 target.
	dstRepo, err := git.PlainInit(targetDir, true, git.WithObjectFormat(formatcfg.SHA256))
	if err != nil {
		return res, fmt.Errorf("init SHA256 target at %s: %w", targetDir, err)
	}
	tr, err := newTranslator(ctx, srcRepo.Storer, dstRepo.Storer, req.RewriteMessages, reachable)
	if err != nil {
		return res, err
	}
	tr.headers = req.CommitHeaders
	translating := st.begin("Converting objects to SHA256", func() string {
		done := tr.blobs.Load() + tr.trees.Load() + tr.commitsCount.Load() + tr.tags.Load()
		return fmt.Sprintf("%s / %s", formatCount(int(done)), formatCount(len(reachable)))
	})
	for _, d := range desired {
		if _, err := tr.translate(d.SourceHash); err != nil {
			return res, fmt.Errorf("translate %s: %w", d.SourceRef, err)
		}
	}
	counts := tr.snapshotCounts()
	translating.done(fmt.Sprintf("Converted %s to SHA256: %s",
		plural(counts.Blobs+counts.Trees+counts.Commits+counts.Tags, "object", "objects"), counts))

	// Write refs ---------------------------------------------------------
	writing := st.begin("Writing refs", nil)
	refsWritten, err := writeRefs(dstRepo.Storer, desired, tr.mapping)
	if err != nil {
		return res, fmt.Errorf("write target refs: %w", err)
	}

	// Point HEAD at a ref that actually exists in the target. PlainInit
	// defaults HEAD to refs/heads/master, which often doesn't exist
	// (e.g. repos using "main"), and would then fail the --check HEAD
	// step. See pickHEAD for the selection order.
	headRef := pickHEAD(refService.HeadTarget, desired)
	if headRef != "" {
		if err := dstRepo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, headRef)); err != nil {
			return res, fmt.Errorf("set HEAD: %w", err)
		}
		for _, d := range desired {
			if d.TargetRef == headRef {
				res.Head = &Head{Ref: headRef.String(), SHA1: d.SourceHash.String(), SHA256: tr.mapping[d.SourceHash].String()}
			}
		}
	}
	res.Refs = countRefs(desired, reachable)
	wrote := fmt.Sprintf("Wrote %s: %s", plural(refsWritten, "ref", "refs"), res.Refs)
	if headRef != "" {
		wrote += ". HEAD → " + headRef.String()
	}
	writing.done(wrote)

	// The converted repo is now complete: every reachable object is
	// written, all refs point at translated tips, and HEAD resolves.
	// Everything past here — origin notes, the mapping file, signing, and
	// --check — is optional enrichment or post-hoc verification. A failure
	// in any of those must surface the error but must NOT delete a
	// successful conversion: a multi-hour kernel-scale run, a --write-mapping
	// path typo, or a signing-key misconfig should never silently discard
	// the repo the user just built. Disarm the target cleanup here so those
	// steps leave the converted repo on disk for inspection or re-run.
	cleanupTarget = false
	removeTempTarget = false
	res.TargetDir = targetDir

	res.RefsConverted = refsWritten
	res.Counts = counts
	res.MessageRewrites = tr.messageRewrites
	if len(tr.ambiguousMessageRefs) > 0 {
		amb := make([]string, 0, len(tr.ambiguousMessageRefs))
		for s := range tr.ambiguousMessageRefs {
			amb = append(amb, s)
		}
		sort.Strings(amb)
		res.AmbiguousMessageRefs = amb
	}

	if !req.SkipOriginNotes && len(tr.commits) > 0 {
		noting := st.begin("Recording original SHA1s", nil)
		notesRef, err := tr.writeOriginNotes(originNotesRef)
		if err != nil {
			return res, fmt.Errorf("write origin notes: %w", err)
		}
		if err := dstRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName(notesRef), tr.lastNotesCommit)); err != nil {
			return res, fmt.Errorf("set %s: %w", notesRef, err)
		}
		res.OriginNotesRef = notesRef
		noting.done(fmt.Sprintf("Recorded the original SHA1 of %s in %s", plural(len(tr.commits), "commit", "commits"), notesRef))
	}

	if req.MappingFile != "" {
		mapping := st.begin("Writing the SHA1 → SHA256 mapping", nil)
		if err := tr.writeMappingFile(req.MappingFile); err != nil {
			return res, fmt.Errorf("write mapping file: %w", err)
		}
		res.MappingFile = req.MappingFile
		mapping.done("Wrote the SHA1 → SHA256 mapping to " + req.MappingFile)
	}

	if req.SignMode == SignModeTips {
		signing := st.beginQuiet("Signing branch tips")
		signed, err := signBranchTips(ctx, targetDir, req.SignKey, redactedSourceURL, desired, tr.lastNotesCommit, func(tag string) {
			st.note("signing " + tag)
		})
		// signBranchTips returns the tags it had already created
		// when it failed mid-iteration. Surface that partial list
		// even on error so the caller can clean up — without it,
		// signed converted/* tags would be left on disk with no
		// indication in either Result or the error.
		res.SignedTags = signed
		if err != nil {
			return res, fmt.Errorf("sign: %w", err)
		}
		signing.done(fmt.Sprintf("Signed %s under refs/tags/converted/", plural(len(signed), "branch tip", "branch tips")))
	}

	if req.Check || req.VerifyTips {
		var tips []tip
		total := len(tr.mapping)
		if req.VerifyTips {
			tips = make([]tip, 0, len(desired))
			for _, d := range desired {
				tips = append(tips, tip{Ref: d.TargetRef, SHA1: d.SourceHash, SHA256: tr.mapping[d.SourceHash]})
			}
			// verifyTips builds its own map of every object, as large as
			// the mapping. Nothing after this point reads the mapping or
			// the reachable set, so release both to keep peak memory near
			// that of the conversion.
			tr.mapping, tr.reachable, reachable = nil, nil, nil
		}
		verifyCounter := new(atomic.Int64)
		verifying := st.begin("Verifying the converted repository", func() string {
			if n := verifyCounter.Load(); n > 0 {
				return fmt.Sprintf("%s / %s objects converted back", formatCount(int(n)), formatCount(total))
			}
			return ""
		})
		// Collect the side outputs this run actually wrote so the
		// refs check knows which target refs to ignore. Anything not
		// in here is assumed to be a translated source ref.
		sideOutputs := make(map[plumbing.ReferenceName]struct{}, 1+len(res.SignedTags))
		if res.OriginNotesRef != "" {
			sideOutputs[plumbing.ReferenceName(res.OriginNotesRef)] = struct{}{}
		}
		for _, tag := range res.SignedTags {
			sideOutputs[plumbing.ReferenceName(tag)] = struct{}{}
		}
		hasBranches := false
		for _, d := range desired {
			if d.TargetRef.IsBranch() {
				hasBranches = true
				break
			}
		}
		res.Checks = runChecks(ctx, targetDir, dstRepo, refsWritten, sideOutputs, hasBranches, res.Head)
		if req.VerifyTips {
			res.Checks = append(res.Checks, verifyTips(ctx, dstRepo.Storer, req.CommitHeaders, tips, verifyCounter))
		}
		failed := 0
		for _, c := range res.Checks {
			if !c.OK {
				failed++
			}
		}
		if failed == 0 {
			verifying.done("Verified the converted repository")
		} else {
			verifying.fail(fmt.Sprintf("Verification failed: %d of %d checks did not pass", failed, len(res.Checks)))
		}
		st.checks(res.Checks)
		for _, c := range res.Checks {
			if !c.OK {
				// The conversion finished; a failed check is a
				// post-hoc verification miss, so the target stays
				// on disk (cleanup was already disarmed once the
				// conversion completed) for the user to inspect
				// exactly what failed.
				return res, fmt.Errorf("check %q failed: %s", c.Name, c.Detail)
			}
		}
	}

	if req.TargetURL != "" {
		pushing := st.begin("Pushing to "+res.TargetURL, nil)
		pushed, err := pushConverted(ctx, req, dstRepo.Storer, headRef, len(res.SignedTags) > 0)
		res.pushRan = true
		res.RefsPushed = pushed.Refs
		res.ObjectsPushed = pushed.Objects
		res.KeptTags = pushed.Kept
		if err != nil {
			return res, fmt.Errorf("push to target: %w", err)
		}
		msg := res.TargetURL + " already has every converted ref, nothing to push"
		if pushed.Refs > 0 {
			msg = fmt.Sprintf("Pushed %s and %s to %s",
				plural(pushed.Refs, "ref", "refs"), plural(pushed.Objects, "object", "objects"), res.TargetURL)
		}
		if n := len(pushed.Kept); n > 0 {
			msg += fmt.Sprintf(", kept %s from an earlier run", plural(n, "attestation tag", "attestation tags"))
		}
		pushing.done(msg)
		if tempTarget {
			_ = os.RemoveAll(targetDir)
			res.TargetDir = ""
		}
	}

	// Run completed successfully; the target dir is kept (cleanup was
	// disarmed once the conversion completed above) unless it was a
	// temporary one for a push.
	return res, nil
}

// signBranchTips runs `git tag -s converted/<branch> <branch>` for every
// branch in the desired set. The converter's signing identity (whatever
// `user.signingkey` / `gpg.format` is set to in the target repo, or the
// caller-supplied signKey) attests each branch's full reachable history
// via the parent chain encoded in the tip commit's bytes.
//
// stdin/stderr are inherited so gpg/ssh-agent prompts work
// interactively. A failure short-circuits the run; tags signed before
// the failure stay in the target repo.
//
// notesCommit is the refs/notes/sha1-origin commit this run wrote, or zero
// when it wrote none.
//
// announce is called with each tag's ref name before it is signed, so a
// passphrase prompt can be told apart from the next.
func signBranchTips(ctx context.Context, targetDir, signKey, sourceURL string, desired map[plumbing.ReferenceName]planner.DesiredRef, notesCommit plumbing.Hash, announce func(tag string)) ([]string, error) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("git binary required to sign: %w", err)
	}
	// Iterate in a deterministic order so re-runs over the same source
	// produce the same sequence of tags (modulo the signature payload,
	// which carries the signer's timestamp).
	branchNames := make([]string, 0, len(desired))
	for name := range desired {
		if name.IsBranch() {
			branchNames = append(branchNames, string(name))
		}
	}
	sort.Strings(branchNames)

	var signed []string
	for _, refName := range branchNames {
		shortName := plumbing.ReferenceName(refName).Short()
		tagName := strings.TrimPrefix(attestationTagPrefix, "refs/tags/") + shortName

		msg := attestationMessage(refName, sourceURL, desired[plumbing.ReferenceName(refName)].SourceHash, notesCommit)
		args := []string{"-C", targetDir, "tag", "-s", "-m", msg}
		if signKey != "" {
			args = append(args, "-u", signKey)
		}
		args = append(args, tagName, refName)

		announce("refs/tags/" + tagName)
		cmd := exec.CommandContext(ctx, gitBin, args...)
		// Deliberate departure from the req.Out plumbing the rest of
		// Run uses: gpg/ssh-agent and pinentry need a real TTY for
		// passphrase prompts, so we inherit the parent's stdio
		// directly. The consequence is that callers passing
		// req.Out = io.Discard (e.g. tests) still see subprocess
		// output on real stderr — that's the cost of working
		// authentication.
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stderr // git tag -s is usually quiet on success
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return signed, fmt.Errorf("git tag -s %s: %w", tagName, err)
		}
		signed = append(signed, "refs/tags/"+tagName)
	}
	return signed, nil
}

// attestationMessage is the message of the attestation tag for refName.
// The tag signs the SHA256 tip it points at. The message adds the SHA1
// commit that tip was converted from, and the notes commit that maps the
// whole history back to SHA1, so the signature covers both.
func attestationMessage(refName, sourceURL string, sourceTip, notesCommit plumbing.Hash) string {
	var b strings.Builder
	fmt.Fprintf(&b, "SHA1 → SHA256 conversion attestation for %s.\n\n", refName)
	fmt.Fprintf(&b, "Source: %s\n", sourceURL)
	fmt.Fprintf(&b, "Source commit: %s\n", sourceTip)
	if !notesCommit.IsZero() {
		fmt.Fprintf(&b, "Origin notes: %s\n", notesCommit)
	}
	b.WriteString("Produced by git-sync convert-sha256.\n")
	return b.String()
}

// runChecks performs lightweight verification of the converted repo.
// Returns one Check per step. Callers print and/or fail-on-error based
// on these. No early return so users see the full picture even when an
// earlier check fails.
//
// sideOutputs holds the exact refs the run created on top of the
// source set (the origin-notes ref, any --sign-mode tips attestation tags), so
// the refs check can omit them from the resolved/expected fraction
// without false-positive-skipping a same-named source ref.
//
// hasBranches says whether any refs/heads/* landed in the target. If
// false, this is a tags-only conversion and HEAD is left at the
// PlainInit default (refs/heads/master, which won't exist); the HEAD
// check is then a no-op rather than a guaranteed failure.
//
// head, when not nil, is the branch the conversion pointed HEAD at. The
// HEAD check shows its SHA1 and SHA256 commits when HEAD resolves to it.
func runChecks(ctx context.Context, targetDir string, repo *git.Repository, refsExpected int, sideOutputs map[plumbing.ReferenceName]struct{}, hasBranches bool, head *Head) []Check {
	checks := []Check{}

	// 1. Config: extensions.objectformat = sha256. Parse the file
	// section-aware so we don't false-positive on a commented line or
	// a similarly-named key in another section.
	cfgFile, err := os.Open(filepath.Join(targetDir, "config"))
	switch {
	case err != nil:
		checks = append(checks, Check{Name: checkConfig, OK: false, Detail: err.Error()})
	default:
		cfg := formatcfg.New()
		decodeErr := formatcfg.NewDecoder(cfgFile).Decode(cfg)
		_ = cfgFile.Close()
		switch {
		case decodeErr != nil:
			checks = append(checks, Check{Name: checkConfig, OK: false, Detail: fmt.Sprintf("parse config: %v", decodeErr)})
		case !strings.EqualFold(cfg.Section("extensions").Option("objectformat"), "sha256"):
			checks = append(checks, Check{Name: checkConfig, OK: false, Detail: "extensions.objectformat = sha256 not set"})
		default:
			checks = append(checks, Check{Name: checkConfig, OK: true, Detail: "extensions.objectformat = sha256"})
		}
	}

	// 2. HEAD resolves to an existing object. Skipped on tags-only
	// conversions, where the target legitimately has no branch for
	// HEAD to symlink to.
	switch {
	case !hasBranches:
		checks = append(checks, Check{Name: checkHEAD, OK: true, Skipped: true, Detail: "tags-only conversion; no branch to point at"})
	default:
		resolved, err := repo.Reference(plumbing.HEAD, true)
		switch {
		case err != nil:
			checks = append(checks, Check{Name: checkHEAD, OK: false, Detail: err.Error()})
		case resolved.Hash().IsZero():
			checks = append(checks, Check{Name: checkHEAD, OK: false, Detail: "resolves to zero hash"})
		default:
			hash := resolved.Hash().String()
			if _, err := repo.Storer.EncodedObject(plumbing.AnyObject, resolved.Hash()); err != nil {
				checks = append(checks, Check{Name: checkHEAD, OK: false, Detail: fmt.Sprintf("%s: %v", hash, err)})
			} else {
				detail := hash
				if head != nil && head.SHA256 == hash {
					detail = fmt.Sprintf("%s\nsha1    %s\nsha256  %s", head.Ref, head.SHA1, head.SHA256)
				}
				checks = append(checks, Check{Name: checkHEAD, OK: true, Detail: detail})
			}
		}
	}

	// 3. Every written ref resolves to an existing object. Skip the
	// specific refs this run created as side outputs — they're
	// accounted for in their own Result fields and would otherwise
	// make the displayed fraction misleading. Skipping by exact name
	// (not by prefix) avoids hiding a legitimate source ref that
	// happened to share a namespace.
	resolved := 0
	missing := ""
	refs, err := repo.References()
	if err != nil {
		checks = append(checks, Check{Name: checkRefs, OK: false, Detail: err.Error()})
	} else {
		walkErr := refs.ForEach(func(r *plumbing.Reference) error {
			if r.Type() != plumbing.HashReference {
				return nil
			}
			if _, skip := sideOutputs[r.Name()]; skip {
				return nil
			}
			if _, err := repo.Storer.EncodedObject(plumbing.AnyObject, r.Hash()); err != nil {
				if missing == "" {
					missing = fmt.Sprintf("%s → %s: %v", r.Name(), r.Hash(), err)
				}
				return nil
			}
			resolved++
			return nil
		})
		switch {
		case walkErr != nil:
			checks = append(checks, Check{Name: checkRefs, OK: false, Detail: walkErr.Error()})
		case missing != "":
			checks = append(checks, Check{Name: checkRefs, OK: false, Detail: missing})
		case resolved < refsExpected:
			checks = append(checks, Check{Name: checkRefs, OK: false, Detail: fmt.Sprintf("only %d / %d refs resolved", resolved, refsExpected)})
		default:
			checks = append(checks, Check{Name: checkRefs, OK: true, Detail: fmt.Sprintf("%d / %d resolve to objects", resolved, refsExpected)})
		}
	}

	// 4. git fsck --full (if git is on PATH).
	gitBin, err := exec.LookPath("git")
	if err != nil {
		checks = append(checks, Check{Name: checkFsck, OK: true, Skipped: true, Detail: "git not in PATH"})
		return checks
	}
	cmd := exec.CommandContext(ctx, gitBin, "-C", targetDir, "fsck", "--full")
	fsckOut, err := cmd.CombinedOutput()
	switch {
	case err != nil:
		checks = append(checks, Check{Name: checkFsck, OK: false, Detail: fmt.Sprintf("%v\n%s", err, fsckOut)})
	case fsckHasError(fsckOut):
		// Belt-and-braces against a hypothetical git version that prints
		// "error:" / "fatal:" lines but exits zero. Match line prefixes
		// rather than a substring so a branch or path containing "error"
		// in a benign dangling/warning line doesn't trip the check.
		checks = append(checks, Check{Name: checkFsck, OK: false, Detail: strings.TrimSpace(string(fsckOut))})
	default:
		checks = append(checks, Check{Name: checkFsck, OK: true, Detail: "clean"})
	}
	return checks
}

// fsckHasError reports whether git-fsck output contains a line that
// signals a real problem. We match (case-insensitively) any line whose
// first token starts with "error" or "fatal" — covering "error:",
// "fatal:", and the rare "errorInX:" variants — plus the
// "missing <type> <sha>" / "broken link" / "bad <thing>" object reports
// emitted by older git. Dangling and warning lines are intentionally
// ignored.
//
// Splits on raw newlines rather than using bufio.Scanner so a single
// very long line (some fsck reports include long paths) is not
// silently truncated at the scanner's 64 KiB default.
func fsckHasError(out []byte) bool {
	for _, raw := range bytes.Split(out, []byte("\n")) {
		line := strings.TrimSpace(string(raw))
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "error") || strings.HasPrefix(lower, "fatal") {
			return true
		}
		if strings.HasPrefix(lower, "missing ") || strings.HasPrefix(lower, "broken link") || strings.HasPrefix(lower, "bad ") {
			return true
		}
	}
	return false
}

const (
	originNotesRef       = "refs/notes/sha1-origin"
	attestationTagPrefix = "refs/tags/converted/"
)

// --sign-mode values. SignModeNone (and the empty string) sign nothing;
// SignModeTips mints one signed attestation tag per branch tip. The set
// is deliberately small and forward-compatible: an "all" mode that signs
// every commit/tag could be added without changing the flag's shape.
const (
	SignModeNone = "none"
	SignModeTips = "tips"
)

// foreignPullRefPrefixes are the server-internal pull/merge-request
// namespaces that hold code proposed from forks and other branches —
// content foreign to the repository's own history until merged. They are
// excluded from --all-refs by default: the converted repo is usually
// mirrored onward with `git push --mirror`, and a destination forge may
// surface these refs as ordinary refs, republishing unreviewed code as if
// it were part of the repo. --include-pull-refs opts back in.
var foreignPullRefPrefixes = []string{
	"refs/pull/",           // GitHub, Gitea, Forgejo
	"refs/pull-requests/",  // Bitbucket Server / Data Center
	"refs/merge-requests/", // GitLab
}

// effectiveExcludePrefixes combines the user's --exclude-ref-prefix values
// with the default pull/merge-request exclusions. The latter only apply
// under --all-refs (the namespaces are out of scope otherwise) and only
// when the user did not pass --include-pull-refs.
func effectiveExcludePrefixes(userPrefixes []string, allRefs, includePullRefs bool) []string {
	out := append([]string(nil), userPrefixes...)
	if allRefs && !includePullRefs {
		out = append(out, foreignPullRefPrefixes...)
	}
	return out
}

// countForeignPullRefs reports how many source refs fall under a
// pull/merge-request namespace, so the run can tell the user exactly how
// many refs the default exclusion dropped rather than silently omitting
// them from an --all-refs conversion.
func countForeignPullRefs(refs map[plumbing.ReferenceName]plumbing.Hash) int {
	n := 0
	for name := range refs {
		for _, p := range foreignPullRefPrefixes {
			if strings.HasPrefix(string(name), p) {
				n++
				break
			}
		}
	}
	return n
}

// protectedExcludePrefixes returns the subset of prefixes that, under
// planner.IsRefExcluded's string-prefix semantics, would knock out at
// least one branch or tag. A prefix matches a branch if either side
// is a string-prefix of the other against "refs/heads/" (and likewise
// for "refs/tags/"). That covers:
//
//   - bare "" (excludes every ref)
//   - "refs/" or "refs/h", "refs/heads/" (whole branch namespace)
//   - "refs/heads/feature/" (some branches)
//   - "refs/tags/" and any narrower suffix
//
// Returned in input order, with duplicates removed, so the error
// message shows the user exactly which flag values to drop.
func protectedExcludePrefixes(prefixes []string) []string {
	protected := []string{"refs/heads/", "refs/tags/"}
	var bad []string
	seen := map[string]struct{}{}
	for _, raw := range prefixes {
		p := strings.TrimSpace(raw)
		if _, dup := seen[p]; dup {
			continue
		}
		for _, prot := range protected {
			if strings.HasPrefix(p, prot) || strings.HasPrefix(prot, p) {
				bad = append(bad, raw)
				seen[p] = struct{}{}
				break
			}
		}
	}
	return bad
}

// checkSideOutputCollision refuses the conversion when the source set
// already contains a ref name this run would later write as a side
// output. Without this guard, writeRefs would publish the source's
// value first and writeOriginNotes / signBranchTips would silently
// overwrite it — losing the source ref and hiding the conflict.
func checkSideOutputCollision(desired map[plumbing.ReferenceName]planner.DesiredRef, skipOriginNotes, signTips bool) error {
	if !skipOriginNotes {
		if _, conflict := desired[plumbing.ReferenceName(originNotesRef)]; conflict {
			return fmt.Errorf("source already advertises %s; pass --no-origin-notes to keep that source ref, or --exclude-ref-prefix %s to drop it from the conversion", originNotesRef, originNotesRef)
		}
	}
	if signTips {
		var clashes []string
		for name := range desired {
			if strings.HasPrefix(string(name), attestationTagPrefix) {
				clashes = append(clashes, string(name))
			}
		}
		if len(clashes) > 0 {
			sort.Strings(clashes)
			return fmt.Errorf("source has %s under %s, which collides with the attestation tags --sign-mode tips would create; use --sign-mode none or rename the source tag(s)", strings.Join(clashes, ", "), attestationTagPrefix)
		}
	}
	return nil
}

// ensureEmptyTarget refuses to init into a non-empty directory so the user
// doesn't quietly accumulate objects into an existing repo. It reports
// created=true when it had to make the directory, so the caller's failure
// cleanup can tell "remove the whole tree we created" apart from "remove
// only the contents we added to a directory the user pre-created".
func ensureEmptyTarget(path string) (created bool, err error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		if os.IsNotExist(err) {
			if mkErr := os.MkdirAll(path, 0o755); mkErr != nil {
				return false, fmt.Errorf("create target dir: %w", mkErr)
			}
			return true, nil
		}
		return false, fmt.Errorf("read target dir: %w", err)
	}
	if len(entries) > 0 {
		return false, fmt.Errorf("target directory %s is not empty", path)
	}
	return false, nil
}

// cleanupConvertedTarget restores the target directory to the state it had
// before the run, for use on a failure path. When the run created the
// directory (created=true) it is removed outright. When the user
// pre-created it — ensureEmptyTarget accepts an existing empty directory —
// only the entries the run added are removed, leaving the directory and
// any ownership, permissions, ACLs, or mount the user set up intact.
//
// Best-effort, like the temp-dir cleanup defer: a removal error is not
// surfaced because the run is already failing for another reason.
func cleanupConvertedTarget(path string, created bool) {
	if created {
		_ = os.RemoveAll(path)
		return
	}
	removeDirContents(path)
}

// removeDirContents removes every entry inside dir but leaves dir itself
// in place. Best-effort (see cleanupConvertedTarget).
func removeDirContents(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

func openSource(ctx context.Context, req Request, planCfg planner.PlanConfig) (gitproto.Conn, *gitproto.RefService, []*plumbing.Reference, error) {
	conn, err := newSourceConn(req)
	if err != nil {
		return nil, nil, nil, err
	}

	mode := string(req.ProtocolMode)
	if mode == "" {
		mode = string(gitsync.ProtocolAuto)
	}

	refs, svc, err := gitproto.ListSourceRefs(ctx, conn, mode, planner.RefPrefixes(planCfg))
	if err != nil {
		_ = conn.Close()
		return nil, nil, nil, fmt.Errorf("list source refs: %w", err)
	}
	// The fetch reads the pack into a SHA1 store, which fails on a SHA256
	// pack with a checksum error that does not name the cause.
	format := svc.ObjectFormat()
	if format == formatcfg.UnsetObjectFormat {
		format = formatcfg.SHA1
	}
	if format != formatcfg.SHA1 {
		_ = conn.Close()
		return nil, nil, nil, fmt.Errorf("source repository uses %s objects; convert-sha256 converts sha1 repositories", format)
	}
	return conn, svc, refs, nil
}

// newSourceConn returns the connection to the source. See newConn.
func newSourceConn(req Request) (gitproto.Conn, error) {
	return newConn(req.SourceURL, req.SourceAuth, req.SourceFollowInfoRefsRedirect, "source")
}

// newTargetConn returns the connection to the repository the converted refs
// are pushed to. See newConn.
func newTargetConn(req Request) (gitproto.Conn, error) {
	return newConn(req.TargetURL, req.TargetAuth, false, "target")
}

// newConn returns the connection to rawURL, labelled side ("source" or
// "target"). The URL is parsed the way git and sync parse it, so an
// SCP-style address such as git@host:repo.git is SSH and a bare path is a
// local repository. HTTP and HTTPS use the native transport. SSH and local
// repositories are not supported, and as in sync neither is handed to a
// helper. Any other scheme, such as entire://, goes through the git remote
// helper git-remote-<scheme>, as it does for sync. The helper is handed the
// URL as given and owns authentication, so the auth flags and
// --source-follow-info-refs-redirect do not apply to it.
func newConn(rawURL string, endpointAuth gitsync.EndpointAuth, followRedirect bool, side string) (gitproto.Conn, error) {
	ep, err := transport.ParseURL(rawURL)
	if err != nil {
		// The parse error can quote the raw URL, which would leak embedded
		// credentials (https://user:token@host) into status output, logs,
		// and CI. Surface only a reason that cannot carry the URL.
		return nil, fmt.Errorf("parse %s URL: %w", side, redact.ParseError(err))
	}
	switch ep.Scheme {
	case "http", "https":
		// native HTTP transport, built below
	case "ssh", "git+ssh":
		err := fmt.Errorf("SSH %ss are not supported; use an HTTP(S) URL or a scheme with a git remote helper, such as entire://", side)
		if side == "target" && !strings.Contains(rawURL, "://") && !strings.Contains(rawURL, "@") {
			// git reads host:path as SSH, so a directory named out:2024
			// lands here. Without a user part it is safe to repeat.
			err = fmt.Errorf("%w. To write to a local directory with a colon in its name, start it with ./, as in ./%s", err, rawURL)
		}
		return nil, err
	case "file", "":
		return nil, fmt.Errorf("local %ss are not supported; use an HTTP(S) URL or a scheme with a git remote helper, such as entire://", side)
	default:
		helperPath, ok := gitproto.LookupRemoteHelper(ep.Scheme)
		if !ok {
			return nil, fmt.Errorf("no git-remote-%s found on PATH for a %s:// %s; it must be HTTP(S) or have a git remote helper", ep.Scheme, ep.Scheme, side)
		}
		return gitproto.NewHelperConn(helperPath, ep, rawURL, side), nil
	}
	authMethod := auth.Resolve(auth.Endpoint{
		Username:      endpointAuth.Username,
		Token:         endpointAuth.Token,
		BearerToken:   endpointAuth.BearerToken,
		SkipTLSVerify: endpointAuth.SkipTLSVerify,
	}, ep)
	httpClient := &http.Client{Transport: gitproto.NewHTTPTransport(endpointAuth.SkipTLSVerify)}
	conn := gitproto.NewHTTPConnWithClient(ep, side, authMethod, httpClient)
	conn.FollowInfoRefsRedirect = followRedirect
	return conn, nil
}

// translator walks the SHA1 source store, rewrites object content with
// SHA256-mapped hashes, and writes the result into the target bare repo
// via SetEncodedObject. The target storer is configured for SHA256 (see
// the PlainInit in Run), so go-git hashes and names every loose object
// under SHA256.
type translator struct {
	// ctx is checked at the top of every translate() call so a Ctrl-C
	// during a million-object conversion is responsive. It is the same
	// context passed to Run() and is not stored to outlive its caller.
	ctx context.Context //nolint:containedctx // a single field used for cancellation only is less noisy than threading ctx through every signature.
	src *filesystem.Storage
	// dst is the SHA256-configured target store. Each translated object
	// is built with dst.NewEncodedObject (which binds it to the target's
	// SHA256 hasher) and persisted with dst.SetEncodedObject, so both the
	// returned hash and the on-disk loose path are computed under SHA256.
	dst storer.EncodedObjectStorer
	// reachable holds every in-scope SHA1 with its object type, built up
	// front by discoverReachable, which walks tree/commit/tag dependencies
	// from the desired ref tips. It is the authoritative "what's in
	// scope" set: abbreviated SHA1 prefixes in commit/tag messages are
	// resolved against this set so a unique match is fixed before any
	// encoding starts, and so message-reference edges can be added to
	// the translation DFS in topological order.
	reachable map[plumbing.Hash]plumbing.ObjectType
	mapping   map[plumbing.Hash]plumbing.Hash
	// inProgress holds the objects on translate's stack whose
	// references are still being converted. Meeting one again is a
	// cycle. Parent, tree and tag-target edges cannot form one, but an
	// abbreviated message reference can. The guard turns that into a
	// clear error instead of an endless walk.
	inProgress map[plumbing.Hash]struct{}
	// commits records every translated commit's old SHA1, in DFS order,
	// for use by writeOriginNotes. We track separately rather than walking
	// the full mapping because notes only attach meaningfully to commits.
	commits []plumbing.Hash
	// ambiguousMessageRefs collects every hex prefix in a commit/tag
	// message that matched more than one in-scope SHA1 and was
	// therefore left unrewritten. Surfaced to the user as a warning
	// so they know which references to investigate via the mapping
	// file.
	ambiguousMessageRefs map[string]struct{}
	// resolveCache memoizes resolveMessageRef results. reachable is
	// frozen before translation starts, so the (prefix → matchResult)
	// mapping is stable for the lifetime of the translator. The
	// abbreviated-hash path costs O(len(reachable)) per distinct prefix;
	// caching collapses repeats — the same hash cited across many
	// messages, or more than once in one — to a single scan.
	resolveCache map[string]resolveCacheEntry
	// Live counts updated atomically so the --progress ticker goroutine
	// can sample them without racing against translation. Snapshot into
	// a Counts struct at the end of the run.
	blobs           atomic.Int64
	trees           atomic.Int64
	commitsCount    atomic.Int64
	tags            atomic.Int64
	messageRewrites int
	rewriteMessages bool
	headers         translate.Headers
	lastNotesCommit plumbing.Hash
}

func (t *translator) snapshotCounts() Counts {
	return Counts{
		Blobs:   int(t.blobs.Load()),
		Trees:   int(t.trees.Load()),
		Commits: int(t.commitsCount.Load()),
		Tags:    int(t.tags.Load()),
	}
}

func newTranslator(ctx context.Context, src storer.Storer, dst storer.EncodedObjectStorer, rewriteMessages bool, reachable map[plumbing.Hash]plumbing.ObjectType) (*translator, error) {
	srcFS, ok := src.(*filesystem.Storage)
	if !ok {
		return nil, fmt.Errorf("source storage is not filesystem-backed (%T)", src)
	}
	if reachable == nil {
		reachable = make(map[plumbing.Hash]plumbing.ObjectType)
	}
	return &translator{
		ctx:                  ctx,
		src:                  srcFS,
		dst:                  dst,
		reachable:            reachable,
		mapping:              make(map[plumbing.Hash]plumbing.Hash),
		inProgress:           make(map[plumbing.Hash]struct{}),
		ambiguousMessageRefs: make(map[string]struct{}),
		resolveCache:         make(map[string]resolveCacheEntry),
		rewriteMessages:      rewriteMessages,
	}, nil
}

// SubmoduleError reports a submodule gitlink in the history being
// converted. convert-sha256 does not support submodules yet.
type SubmoduleError struct {
	Tree   plumbing.Hash
	Name   string
	Commit plumbing.Hash
}

func (e *SubmoduleError) Error() string {
	return fmt.Sprintf("submodule %q (commit %s, in tree %s): convert-sha256 does not support submodules yet",
		e.Name, e.Commit, e.Tree)
}

// discoverReachable walks every object reachable from roots (via tree
// entries, commit tree+parent links, and tag targets) and returns a
// (SHA1 → object type) map covering the full in-scope set.
//
// A submodule gitlink (mode 160000) fails the run, since submodules are not
// supported yet. A gitlink names a commit in the repository .gitmodules
// points at. That repository still serves SHA1 objects, so a gitlink
// rewritten to SHA256 would name a commit no clone can fetch.
//
// Message-reference edges are not part of this pass; those are added
// during translation, where the partial mapping is updated as we go.
//
// If progress is non-nil, it is incremented once per object visited.
// The --progress ticker samples this counter from another goroutine.
func discoverReachable(ctx context.Context, src storer.Storer, roots []plumbing.Hash, progress *atomic.Int64) (map[plumbing.Hash]plumbing.ObjectType, error) {
	srcFS, ok := src.(*filesystem.Storage)
	if !ok {
		return nil, fmt.Errorf("source storage is not filesystem-backed (%T)", src)
	}
	reachable := make(map[plumbing.Hash]plumbing.ObjectType)

	// Iterative DFS with an explicit stack. The previous recursive
	// implementation walked deep linear histories (50k–100k commits
	// is not unheard of) one Go stack frame deep per parent edge,
	// growing the goroutine stack by tens of MiB on kernel-scale
	// runs. The explicit stack keeps memory usage proportional to
	// the in-flight frontier, not the longest chain.
	stack := make([]plumbing.Hash, 0, len(roots))
	stack = append(stack, roots...)
	for len(stack) > 0 {
		// Per-object cancellation check. Discovery on a kernel-scale
		// repo runs for several minutes before translate() takes
		// over, so without this Ctrl-C would not interrupt the run
		// until the discovery phase finished on its own.
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("discover: %w", err)
		}
		sha1 := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, seen := reachable[sha1]; seen {
			continue
		}
		obj, err := srcFS.EncodedObject(plumbing.AnyObject, sha1)
		if err != nil {
			return nil, fmt.Errorf("discover %s: %w", sha1, err)
		}
		reachable[sha1] = obj.Type()
		if progress != nil {
			progress.Add(1)
		}
		switch obj.Type() { //nolint:exhaustive // OFSDelta/REFDelta/AnyObject/InvalidObject cannot reach a resolved storage.
		case plumbing.BlobObject:
			// No outgoing edges.
		case plumbing.TreeObject:
			tree := &object.Tree{}
			if err := tree.Decode(obj); err != nil {
				return nil, fmt.Errorf("discover decode tree %s: %w", sha1, err)
			}
			for _, e := range tree.Entries {
				if e.Mode == filemode.Submodule {
					return nil, &SubmoduleError{Tree: sha1, Name: e.Name, Commit: e.Hash}
				}
				stack = append(stack, e.Hash)
			}
		case plumbing.CommitObject:
			c := &object.Commit{}
			if err := c.Decode(obj); err != nil {
				return nil, fmt.Errorf("discover decode commit %s: %w", sha1, err)
			}
			stack = append(stack, c.TreeHash)
			stack = append(stack, c.ParentHashes...)
		case plumbing.TagObject:
			raw, err := readObject(obj)
			if err != nil {
				return nil, fmt.Errorf("discover read tag %s: %w", sha1, err)
			}
			target, err := translate.TagObject(raw, formatcfg.SHA1)
			if err != nil {
				return nil, fmt.Errorf("discover tag %s: %w", sha1, err)
			}
			stack = append(stack, target)
		default:
			return nil, fmt.Errorf("unexpected object type %v for %s during discovery", obj.Type(), sha1)
		}
	}
	return reachable, nil
}

// translate converts sha1 and every object it references, message
// references included, and returns the SHA256 hash of sha1's conversion.
//
// It walks the references in post order with an explicit stack and not by
// recursion. An object is converted only once every object it references
// has a mapping, so a rewritten message names objects that are already
// converted. Recursion takes stack frames for each parent, so a linear
// history of a few hundred thousand commits could exhaust the Go stack.
func (t *translator) translate(sha1 plumbing.Hash) (plumbing.Hash, error) {
	stack := []plumbing.Hash{sha1}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		// Cheap per-object cancellation check so Ctrl-C during a long
		// conversion (kernel-scale: ~10M objects) returns promptly rather
		// than running the whole walk to completion.
		if err := t.ctx.Err(); err != nil {
			clear(t.inProgress)
			return plumbing.ZeroHash, fmt.Errorf("translate %s: %w", cur, err)
		}
		if _, ok := t.mapping[cur]; ok {
			stack = stack[:len(stack)-1]
			delete(t.inProgress, cur)
			continue
		}
		missing, err := t.translateObject(cur)
		if err != nil {
			clear(t.inProgress)
			return plumbing.ZeroHash, err
		}
		if len(missing) == 0 {
			stack = stack[:len(stack)-1]
			delete(t.inProgress, cur)
			continue
		}
		t.inProgress[cur] = struct{}{}
		for i := len(missing) - 1; i >= 0; i-- {
			if _, busy := t.inProgress[missing[i]]; busy {
				// Parent, tree and tag-target edges form a DAG, and a
				// full-hash message reference cannot close a cycle. An
				// abbreviated one can, so surface it instead of looping.
				clear(t.inProgress)
				return plumbing.ZeroHash, fmt.Errorf("translation cycle detected at %s", missing[i])
			}
			stack = append(stack, missing[i])
		}
	}
	return t.mapping[sha1], nil
}

// translateObject converts sha1 when every object it references has a
// mapping. Otherwise it stores nothing and returns the references still to
// convert, in the order the object names them.
func (t *translator) translateObject(sha1 plumbing.Hash) ([]plumbing.Hash, error) {
	obj, err := t.src.EncodedObject(plumbing.AnyObject, sha1)
	if err != nil {
		return nil, fmt.Errorf("lookup %s: %w", sha1, err)
	}
	switch obj.Type() { //nolint:exhaustive // OFSDelta/REFDelta/AnyObject/InvalidObject cannot reach a resolved storage.
	case plumbing.BlobObject:
		return nil, t.translateBlob(sha1, obj)
	case plumbing.TreeObject:
		return t.translateTree(sha1, obj)
	case plumbing.CommitObject:
		return t.translateCommit(sha1, obj)
	case plumbing.TagObject:
		return t.translateTag(sha1, obj)
	default:
		return nil, fmt.Errorf("unexpected object type %v for %s", obj.Type(), sha1)
	}
}

func (t *translator) translateBlob(sha1 plumbing.Hash, src plumbing.EncodedObject) error {
	body, err := readObject(src)
	if err != nil {
		return fmt.Errorf("blob %s: %w", sha1, err)
	}
	newHash, err := t.storeBlob(body)
	if err != nil {
		return fmt.Errorf("blob store: %w", err)
	}
	t.mapping[sha1] = newHash
	t.blobs.Add(1)
	return nil
}

// mapOID returns the MapFunc for one object being translated. It maps an
// embedded object ID that already has a mapping, and adds one that does not
// to missing. Gitlinks never reach it: discoverReachable refuses them
// before anything is written.
//
// Every tree entry, parent and tag target is in t.reachable, since
// discoverReachable followed them. A translated commit header is not
// followed, by git or by discoverReachable, so an object it names may lie
// outside the converted history. Nothing would keep such an object alive
// on the target, and garbage collection could delete it, so it is refused.
func (t *translator) mapOID(missing *[]plumbing.Hash) translate.MapFunc {
	return func(oid plumbing.Hash, gitlink bool) (plumbing.Hash, error) {
		if gitlink {
			return plumbing.ZeroHash, fmt.Errorf("submodule commit %s: convert-sha256 does not support submodules yet", oid)
		}
		if _, ok := t.reachable[oid]; !ok {
			return plumbing.ZeroHash, fmt.Errorf("%s is not reachable from a converted ref, so nothing would keep it on the target", oid)
		}
		if newHash, ok := t.mapping[oid]; ok {
			return newHash, nil
		}
		// A missing object fails here, so the error names the object
		// that references it.
		if err := t.src.HasEncodedObject(oid); err != nil {
			return plumbing.ZeroHash, fmt.Errorf("lookup %s: %w", oid, err)
		}
		*missing = append(*missing, oid)
		return plumbing.ZeroHash, nil
	}
}

// translateTree, translateCommit and translateTag convert an object as
// git's object-file-convert.c does (see package translate), so signatures
// are kept and the result converts back to the original SHA1 object. Each
// returns the references still to convert instead when there are any.
func (t *translator) translateTree(sha1 plumbing.Hash, src plumbing.EncodedObject) ([]plumbing.Hash, error) {
	raw, err := readObject(src)
	if err != nil {
		return nil, fmt.Errorf("tree %s: %w", sha1, err)
	}
	var missing []plumbing.Hash
	content, err := translate.ConvertTree(raw, formatcfg.SHA1, formatcfg.SHA256, t.mapOID(&missing))
	if err != nil {
		return nil, translate.NewObjectError(plumbing.TreeObject, sha1, err) //nolint:wrapcheck // ObjectError names the object that failed.
	}
	if len(missing) > 0 {
		return missing, nil
	}
	newHash, err := t.storeRaw(plumbing.TreeObject, content)
	if err != nil {
		return nil, fmt.Errorf("store tree %s: %w", sha1, err)
	}
	t.mapping[sha1] = newHash
	t.trees.Add(1)
	return nil, nil
}

func (t *translator) translateCommit(sha1 plumbing.Hash, src plumbing.EncodedObject) ([]plumbing.Hash, error) {
	raw, err := readObject(src)
	if err != nil {
		return nil, fmt.Errorf("commit %s: %w", sha1, err)
	}
	var missing []plumbing.Hash
	content, err := translate.ConvertCommit(raw, formatcfg.SHA1, formatcfg.SHA256, t.headers, t.mapOID(&missing))
	if err != nil {
		return nil, translate.NewObjectError(plumbing.CommitObject, sha1, err) //nolint:wrapcheck // ObjectError names the object that failed.
	}
	if missing = append(missing, t.unmappedMessageRefs(content, "commit")...); len(missing) > 0 {
		return missing, nil
	}
	content = t.rewriteMessage(content, "commit")
	newHash, err := t.storeRaw(plumbing.CommitObject, content)
	if err != nil {
		return nil, fmt.Errorf("store commit %s: %w", sha1, err)
	}
	t.mapping[sha1] = newHash
	t.commits = append(t.commits, sha1)
	t.commitsCount.Add(1)
	return nil, nil
}

func (t *translator) translateTag(sha1 plumbing.Hash, src plumbing.EncodedObject) ([]plumbing.Hash, error) {
	raw, err := readObject(src)
	if err != nil {
		return nil, fmt.Errorf("tag %s: %w", sha1, err)
	}
	var missing []plumbing.Hash
	content, err := translate.ConvertTag(raw, formatcfg.SHA1, formatcfg.SHA256, t.mapOID(&missing))
	if err != nil {
		return nil, translate.NewObjectError(plumbing.TagObject, sha1, err) //nolint:wrapcheck // ObjectError names the object that failed.
	}
	if missing = append(missing, t.unmappedMessageRefs(content, "tag")...); len(missing) > 0 {
		return missing, nil
	}
	content = t.rewriteMessage(content, "tag")
	newHash, err := t.storeRaw(plumbing.TagObject, content)
	if err != nil {
		return nil, fmt.Errorf("store tag %s: %w", sha1, err)
	}
	t.mapping[sha1] = newHash
	t.tags.Add(1)
	return nil, nil
}

// messageSpan returns the bounds of the message the opt-in rewrite reads
// in a converted commit or tag. A tag's body signature is left out. ok is
// false when the object has no message.
func messageSpan(content []byte, kind string) (lo, hi int, ok bool) {
	eoh := bytes.Index(content, []byte("\n\n"))
	if eoh < 0 {
		return 0, 0, false
	}
	lo, hi = eoh+2, len(content)
	if kind == "tag" {
		hi = lo + translate.SignatureStart(content[lo:])
	}
	return lo, hi, true
}

// unmappedMessageRefs returns the commits and tags that the message of a
// converted commit or tag names uniquely and that have no mapping yet. The
// rewrite substitutes their SHA256 hashes, so they must be converted
// first. That ordering lets a cross-branch reference (a cherry-pick, or a
// revert of a sibling branch) resolve regardless of which branch ref
// iteration processed first.
func (t *translator) unmappedMessageRefs(content []byte, kind string) []plumbing.Hash {
	if !t.rewriteMessages {
		return nil
	}
	lo, hi, ok := messageSpan(content, kind)
	if !ok {
		return nil
	}
	var refs []plumbing.Hash
	for _, tok := range hashPattern.FindAllString(string(content[lo:hi]), -1) {
		if !couldBeHash(tok) {
			continue
		}
		h, result := t.resolveMessageRef(tok)
		if result != matchUnique {
			continue
		}
		if _, mapped := t.mapping[h]; mapped || slices.Contains(refs, h) {
			continue
		}
		refs = append(refs, h)
	}
	return refs
}

// rewriteMessage applies the opt-in message rewrite to a converted commit
// or tag. A tag's body signature is left out of the rewrite.
func (t *translator) rewriteMessage(content []byte, kind string) []byte {
	if !t.rewriteMessages {
		return content
	}
	lo, hi, ok := messageSpan(content, kind)
	if !ok {
		return content
	}
	rewritten, n := t.rewriteMessageRefs(string(content[lo:hi]))
	if n == 0 {
		return content
	}
	t.messageRewrites += n
	out := make([]byte, 0, len(content)+len(rewritten)-(hi-lo))
	out = append(out, content[:lo]...)
	out = append(out, rewritten...)
	return append(out, content[hi:]...)
}

func readObject(obj plumbing.EncodedObject) ([]byte, error) {
	r, err := obj.Reader()
	if err != nil {
		return nil, fmt.Errorf("open reader: %w", err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	return b, nil
}

// store encodes an object into a fresh EncodedObject bound to the target
// store's SHA256 hasher and persists it as a loose object, returning the
// new SHA256 hash. Building the object via dst.NewEncodedObject is what
// guarantees the returned hash and the on-disk filename are both computed
// under SHA256: NewEncodedObject binds the object to the store's object
// format, and SetEncodedObject writes (and returns) it under that format.
//
// This path could not be used on go-git v6 alpha.3 — its objfile.Writer
// hardcoded SHA1, so SetEncodedObject placed every translated object at a
// SHA1-derived path even on a SHA256 store. alpha.4 derives the hash
// format from the store config (go-git commit 5cab3a7), so the manual
// loose-object writer this code used to carry is no longer needed.
//
// go-git's loose writer is atomic (tempfile + rename) and idempotent on
// duplicate hashes (it lstats the destination and drops the temp file if
// it already exists); duplicate source objects never reach here anyway,
// since translate() memoizes through t.mapping before encoding.
func (t *translator) store(encode func(plumbing.EncodedObject) error) (plumbing.Hash, error) {
	obj := t.dst.NewEncodedObject()
	if err := encode(obj); err != nil {
		return plumbing.ZeroHash, err
	}
	h, err := t.dst.SetEncodedObject(obj)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("set encoded object: %w", err)
	}
	return h, nil
}

// storeBlob persists raw bytes as a blob. Blob content is never rewritten
// during conversion (blobs carry no hash references), so the bytes are
// copied verbatim.
func (t *translator) storeBlob(content []byte) (plumbing.Hash, error) {
	return t.storeRaw(plumbing.BlobObject, content)
}

// storeRaw persists already encoded object content of type typ.
func (t *translator) storeRaw(typ plumbing.ObjectType, content []byte) (plumbing.Hash, error) {
	return t.store(func(o plumbing.EncodedObject) error {
		o.SetType(typ)
		o.SetSize(int64(len(content)))
		w, err := o.Writer()
		if err != nil {
			return fmt.Errorf("%s writer: %w", typ, err)
		}
		if _, err := w.Write(content); err != nil {
			_ = w.Close()
			return fmt.Errorf("write %s content: %w", typ, err)
		}
		if err := w.Close(); err != nil {
			return fmt.Errorf("close %s writer: %w", typ, err)
		}
		return nil
	})
}

// hashPattern matches hex runs that could be a git object hash. Git's
// default abbreviation is 7 chars; 40 is a full SHA1. Case-insensitive
// so messages that paste an uppercase or mixed-case hash (e.g. from
// some commit graph viewers) still resolve — the lookup canonicalizes
// to lowercase before checking the reachable set. We only rewrite a
// match if couldBeHash accepts it and the prefix uniquely identifies a
// commit or tag in the reachable set.
var hashPattern = regexp.MustCompile(`(?i)\b[0-9a-f]{7,40}\b`)

// couldBeHash reports whether a hashPattern match is worth resolving. A
// run of decimal digits shorter than a full SHA1 is far more often an
// issue number, a date or a build number than an abbreviated hash. With
// a million commits, a 7-digit number is the prefix of a commit about
// once in 270 numbers, and every such hit would be rewritten. An
// abbreviated hash with no letter a to f is left as written.
func couldBeHash(tok string) bool {
	return len(tok) == 40 || strings.ContainsAny(tok, "abcdefABCDEF")
}

// matchResult is the 3-state outcome of resolving a hex prefix in a
// commit/tag message against the reachable set. We distinguish
// "ambiguous" from "no match" so the caller can warn the user about
// prefixes that *could* be rewritten if they were a couple of chars
// longer.
type matchResult int

const (
	matchNone matchResult = iota
	matchUnique
	matchAmbiguous
)

// rewriteMessageRefs rewrites the unique in-scope SHA1 hash references in
// a commit or tag message to their full SHA256 hex, in a single regex pass
// over msg. translate converts every object a message names uniquely
// before the object holding the message, so t.mapping holds them here.
//
// Returns the rewritten message and the number of substitutions made.
// Ambiguous prefixes are left in place and recorded in
// t.ambiguousMessageRefs so the caller can surface a warning at the end of
// the run.
//
// Uniqueness is decided against t.reachable rather than t.mapping so that
// abbreviated prefixes get the same verdict during translation as they
// would after every object has been translated — the answer cannot flip
// depending on what has been processed so far.
//
// Performance: the abbreviated-hash path scans the reachable set linearly
// for each distinct prefix (memoized by resolveCache). Fine for repos up
// to ~100k commits; slower past that. If this ever matters, build a
// sorted-prefix index over reachable SHA1 hex strings once and binary
// search.
func (t *translator) rewriteMessageRefs(msg string) (string, int) {
	spans := hashPattern.FindAllStringIndex(msg, -1)
	if len(spans) == 0 {
		return msg, 0
	}
	var b strings.Builder
	b.Grow(len(msg))
	prev, count := 0, 0
	for _, s := range spans {
		b.WriteString(msg[prev:s[0]])
		tok := msg[s[0]:s[1]]
		prev = s[1]
		if !couldBeHash(tok) {
			b.WriteString(tok)
			continue
		}
		hash, result := t.resolveMessageRef(tok)
		switch result {
		case matchUnique:
			if newHash, ok := t.mapping[hash]; ok {
				b.WriteString(newHash.String())
				count++
			} else {
				// translate maps every unique ref before the message that
				// names it. Leave the original hex if one is somehow
				// missing.
				b.WriteString(tok)
			}
		case matchAmbiguous:
			t.ambiguousMessageRefs[tok] = struct{}{}
			b.WriteString(tok)
		case matchNone:
			b.WriteString(tok)
		}
	}
	b.WriteString(msg[prev:])
	return b.String(), count
}

// resolveCacheEntry holds a memoized (Hash, matchResult) pair from
// resolveMessageRef. Stored in t.resolveCache keyed by lowercased prefix.
type resolveCacheEntry struct {
	hash   plumbing.Hash
	result matchResult
}

// resolveMessageRef classifies a hex prefix against the reachable set.
// Returns matchUnique with the resolved SHA1 when exactly one commit
// or tag in scope matches; matchAmbiguous when more than one does;
// matchNone otherwise (no match, or the match is a blob/tree — those
// are filtered so incidental hex collisions on content hashes aren't
// rewritten).
func (t *translator) resolveMessageRef(prefix string) (plumbing.Hash, matchResult) {
	// Canonicalize to lowercase: hashPattern is case-insensitive so
	// the caller can match `ABCD1234` in a message, but reachable
	// keys and plumbing.Hash.String() are always lowercase hex.
	prefix = strings.ToLower(prefix)
	if cached, ok := t.resolveCache[prefix]; ok {
		return cached.hash, cached.result
	}
	hash, result := t.resolveMessageRefUncached(prefix)
	t.resolveCache[prefix] = resolveCacheEntry{hash: hash, result: result}
	return hash, result
}

func (t *translator) resolveMessageRefUncached(prefix string) (plumbing.Hash, matchResult) {
	if len(prefix) == 40 {
		sha1, ok := plumbing.FromHex(prefix)
		if !ok {
			return plumbing.ZeroHash, matchNone
		}
		typ, in := t.reachable[sha1]
		if !in {
			return plumbing.ZeroHash, matchNone
		}
		if typ != plumbing.CommitObject && typ != plumbing.TagObject {
			return plumbing.ZeroHash, matchNone
		}
		return sha1, matchUnique
	}
	var match plumbing.Hash
	matches := 0
	for sha1, typ := range t.reachable {
		if typ != plumbing.CommitObject && typ != plumbing.TagObject {
			continue
		}
		if strings.HasPrefix(sha1.String(), prefix) {
			matches++
			if matches > 1 {
				return plumbing.ZeroHash, matchAmbiguous
			}
			match = sha1
		}
	}
	if matches == 1 {
		return match, matchUnique
	}
	return plumbing.ZeroHash, matchNone
}

// notesCommitTime returns the committer/author timestamp for the
// synthetic notes wrapper commit. Reads SOURCE_DATE_EPOCH (the
// reproducible-builds convention) when set, falling back to the Unix
// epoch so two runs over identical source state always produce the
// same notes-ref hash.
func notesCommitTime() time.Time {
	if raw := os.Getenv("SOURCE_DATE_EPOCH"); raw != "" {
		if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return time.Unix(secs, 0).UTC()
		}
	}
	return time.Unix(0, 0).UTC()
}

// writeOriginNotes writes a `git notes` ref to dst that records each
// translated commit's original SHA1, keyed by its new SHA256. Standard
// git tooling (`git log --notes=<ref>`, `git notes --ref=<ref> show
// <commit>`) can then surface the old hash to anyone with the repo.
//
// The notes tree is flat (no fanout). Git supports either layout, and a
// flat layout keeps this code small; on repos with millions of commits
// lookups slow down to a linear tree scan, but the data is preserved.
func (t *translator) writeOriginNotes(refName string) (string, error) {
	if len(t.commits) == 0 {
		return "", nil
	}
	// Note for each commit: a blob containing the original SHA1 hex + newline.
	// We collect (sha256-of-new-commit → blob hash) pairs so the tree entry
	// path is the commit's new hash.
	type entry struct {
		key  plumbing.Hash
		blob plumbing.Hash
	}
	entries := make([]entry, 0, len(t.commits))
	for _, oldSHA1 := range t.commits {
		newCommit, ok := t.mapping[oldSHA1]
		if !ok {
			continue
		}
		blobHash, err := t.storeBlob([]byte(oldSHA1.String() + "\n"))
		if err != nil {
			return "", fmt.Errorf("note blob for %s: %w", oldSHA1, err)
		}
		entries = append(entries, entry{key: newCommit, blob: blobHash})
	}
	if len(entries) == 0 {
		return "", nil
	}

	treeEntries := make([]object.TreeEntry, 0, len(entries))
	for _, e := range entries {
		treeEntries = append(treeEntries, object.TreeEntry{
			Name: e.key.String(),
			Mode: filemode.Regular,
			Hash: e.blob,
		})
	}
	sort.Slice(treeEntries, func(i, j int) bool {
		return treeEntries[i].Name < treeEntries[j].Name
	})
	tree := &object.Tree{Entries: treeEntries}
	treeHash, err := t.store(tree.Encode)
	if err != nil {
		return "", fmt.Errorf("store notes tree: %w", err)
	}

	// Honor SOURCE_DATE_EPOCH for reproducible builds; otherwise pin to
	// the Unix epoch so the notes-ref hash is identical across runs over
	// the same source state. The notes commit is bookkeeping — its
	// timestamp carries no meaningful information about when the
	// underlying SHA1 history was created.
	sig := object.Signature{Name: "git-sync", Email: "noreply@entire.io", When: notesCommitTime()}
	commit := &object.Commit{
		Author:    sig,
		Committer: sig,
		Message:   "git-sync convert-sha256: SHA1 origin notes\n" + t.headers.Trailers(),
		TreeHash:  treeHash,
	}
	commitHash, err := t.store(commit.Encode)
	if err != nil {
		return "", fmt.Errorf("store notes commit: %w", err)
	}
	t.lastNotesCommit = commitHash
	return refName, nil
}

// isTTY reports whether w is a writable terminal. The --progress
// ticker is suppressed on non-TTY destinations because the '\r'-style
// in-place updates would otherwise show up as literal control
// characters in log files and pipes.
func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

// writeMappingFile dumps the SHA1 → SHA256 mapping as a TSV. Lines are
// sorted by SHA1 so diffs across runs are stable. Includes every
// translated object (blob/tree/commit/tag), so external tooling can use
// it for content-addressed lookups regardless of object kind.
func (t *translator) writeMappingFile(path string) error {
	type pair struct{ sha1, sha256 string }
	pairs := make([]pair, 0, len(t.mapping))
	for old, newH := range t.mapping {
		pairs = append(pairs, pair{sha1: old.String(), sha256: newH.String()})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].sha1 < pairs[j].sha1 })

	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	// Close is best-effort on the failure path (the underlying issue
	// will already have surfaced via Flush). On the success path the
	// explicit Close below propagates its error — networked / quota'd
	// filesystems can defer write failures until close.
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()
	w := bufio.NewWriter(f)
	if _, err := fmt.Fprintln(w, "# sha1\tsha256"); err != nil {
		return fmt.Errorf("write mapping header: %w", err)
	}
	for _, p := range pairs {
		if _, err := fmt.Fprintf(w, "%s\t%s\n", p.sha1, p.sha256); err != nil {
			return fmt.Errorf("write mapping line: %w", err)
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush mapping file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close mapping file: %w", err)
	}
	closed = true
	return nil
}

// pickHEAD chooses which target-side ref the bare repo's HEAD should
// symlink to. It returns "" when no suitable branch exists (e.g. a
// tags-only conversion), in which case the caller leaves HEAD at the
// PlainInit default.
//
// Selection order:
//  1. The source's advertised HEAD, if it landed in the converted set.
//     Resolved via the desired entry's TargetRef so a user-supplied ref
//     mapping is honored.
//  2. refs/heads/main, then refs/heads/master, if either is present in
//     the converted target refs. Some HTTP v1 servers do not advertise
//     HEAD, so we pattern-match on conventional defaults.
//  3. The lexicographically first refs/heads/* in the target set, for
//     a deterministic fallback when neither convention is present.
func pickHEAD(advertised plumbing.ReferenceName, desired map[plumbing.ReferenceName]planner.DesiredRef) plumbing.ReferenceName {
	if advertised != "" {
		if d, ok := desired[advertised]; ok {
			return d.TargetRef
		}
	}
	branches := make(map[plumbing.ReferenceName]struct{}, len(desired))
	for _, d := range desired {
		if d.TargetRef.IsBranch() {
			branches[d.TargetRef] = struct{}{}
		}
	}
	for _, candidate := range []plumbing.ReferenceName{"refs/heads/main", "refs/heads/master"} {
		if _, ok := branches[candidate]; ok {
			return candidate
		}
	}
	if len(branches) == 0 {
		return ""
	}
	names := make([]string, 0, len(branches))
	for name := range branches {
		names = append(names, string(name))
	}
	sort.Strings(names)
	return plumbing.ReferenceName(names[0])
}

func writeRefs(
	dst storer.Storer,
	desired map[plumbing.ReferenceName]planner.DesiredRef,
	mapping map[plumbing.Hash]plumbing.Hash,
) (int, error) {
	written := 0
	for _, d := range desired {
		newHash, ok := mapping[d.SourceHash]
		if !ok {
			return written, fmt.Errorf("ref %s tip %s missing from translation map", d.TargetRef, d.SourceHash)
		}
		if err := dst.SetReference(plumbing.NewHashReference(d.TargetRef, newHash)); err != nil {
			return written, fmt.Errorf("set ref %s: %w", d.TargetRef, err)
		}
		written++
	}
	return written, nil
}

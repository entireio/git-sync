package main

import (
	"errors"
	"fmt"
	"strings"

	gitsync "entire.io/entire/git-sync"
	"entire.io/entire/git-sync/cmd/git-sync/internal/sha256convert"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/spf13/cobra"
)

func newConvertSHA256Cmd() *cobra.Command {
	var (
		req         = sha256convert.Request{}
		jsonOutput  bool
		protocolVal = newProtocolFlag()
	)

	cmd := &cobra.Command{
		Use:   "convert-sha256 [flags] <source-url> <target-dir|target-url>",
		Short: "One-off SHA1 → SHA256 conversion of a remote repo into a local bare repo or a remote one",
		Long: `convert-sha256 fetches a pack from a SHA1 source and writes a new
SHA256 bare repository on disk at <target-dir>. Every reachable object is
re-hashed under SHA256 and tree/commit/tag references are rewritten, as
git converts objects for extensions.compatObjectFormat: commit gpgsig and
gpgsig-sha256 headers are kept, mergetag headers are converted, and every
converted object converts back to its SHA1 original byte for byte.

When the target is a URL (it contains "://") or --target-url is set, the
result is pushed to that existing SHA256 repository after the conversion,
and after --check when it is passed. Only refs the target lacks are created.
A ref the target holds at another object fails the run before anything is
pushed. The conversion goes to a temporary directory unless --target-dir
is also set.

The source is an HTTP(S) URL or a URL whose scheme has a git remote helper
named git-remote-<scheme> on PATH, such as entire:// with git-remote-entire.
The helper handles authentication, so the --source-* auth flags do not apply
to it, and --protocol v1 is refused for it. SSH sources are not supported.

All branches and tags on the source are always converted, so the opt-in
--rewrite-messages never strands a cross-branch reference. Pass
--all-refs to also include refs/notes/* and other custom namespaces;
pass --exclude-ref-prefix to subtract specific namespaces from --all-refs.
Exclude prefixes that would drop any branch or tag (e.g. refs/heads/feature/,
refs/tags/, refs/) are rejected at run time to preserve the always-convert
invariant.

Server-internal pull/merge-request refs (refs/pull/*, refs/pull-requests/*,
refs/merge-requests/*) are NOT converted even under --all-refs: they hold
unmerged code foreign to the repository, and mirroring the result onward
would republish it. Pass --include-pull-refs to convert them anyway.

Any submodule gitlink fails the run — its .gitmodules upstream still
advertises SHA1 hashes, so a rewritten SHA256 gitlink would point at a
hash the upstream cannot resolve and break ` + "`git submodule update`" + ` in
every clone. Exclude refs that reference submodules, or convert the
submodule repository first and re-point .gitmodules.`,
		Args:          cobra.MaximumNArgs(2),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			req.ProtocolMode = gitsync.ProtocolMode(protocolVal)
			if err := resolveConvertSHA256Args(&req, args); err != nil {
				return err
			}

			result, err := sha256convert.Run(cmd.Context(), req)
			// Print whatever state Run produced even on error: signed
			// tags landed before signBranchTips failed, --check
			// findings, and the --keep-source-objects temp dir are
			// all things the user needs to see to clean up or debug.
			// Run zero-values fields it never touched, so this is
			// safe to call on a half-populated result.
			if result.SourceURL != "" || result.TargetDir != "" {
				printOutput(jsonOutput, result)
			}
			if err != nil {
				return fmt.Errorf("convert-sha256: %w", err)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&req.SourceURL, "source-url", "", "source repository URL")
	cmd.Flags().BoolVar(&req.SourceFollowInfoRefsRedirect, "source-follow-info-refs-redirect",
		envBool("GITSYNC_SOURCE_FOLLOW_INFO_REFS_REDIRECT"),
		"send follow-up source RPCs to the final /info/refs redirect host")
	addSourceAuth(cmd, &req.SourceAuth)
	cmd.Flags().StringVar(&req.TargetDir, "target-dir", "", "directory to initialize as a SHA256 bare repository")
	cmd.Flags().StringVar(&req.TargetURL, "target-url", "", "existing SHA256 repository to push the converted refs to")
	addTargetAuth(cmd, &req.TargetAuth)

	allRefsFlag(cmd, allRefsUsageScopeOnly, &req.AllRefs)
	excludeRefPrefixFlag(cmd, &req.ExcludeRefPrefixes)
	cmd.Flags().BoolVar(&req.IncludePullRefs, "include-pull-refs", false,
		"with --all-refs, also convert server-internal pull/merge-request refs (refs/pull/*, refs/pull-requests/*, refs/merge-requests/*); off by default because they hold unmerged foreign code")
	addProtocolFlag(cmd, &protocolVal)
	cmd.Flags().BoolVarP(&req.Verbose, "verbose", "v", false, "verbose logging")
	cmd.Flags().BoolVarP(&req.Quiet, "quiet", "q", false,
		"do not print a status line per step on stderr; the summary is still printed")
	cmd.Flags().BoolVar(&req.Progress, "progress", false,
		"show live object counts beside the running phase on stderr (TTY only)")
	cmd.Flags().BoolVar(&req.Check, "check", false,
		"verify the output after conversion (config, HEAD, refs, git fsck --full)")
	cmd.Flags().BoolVar(&req.VerifyTips, "verify-tips", false,
		"also convert every ref tip back to SHA1, from its whole history, and confirm it matches the source; takes about as long as the conversion and reuses its code, so see the docs for a check with git alone; implies --check and cannot be combined with --rewrite-messages")
	cmd.Flags().StringVar(&req.SignMode, "sign-mode", sha256convert.SignModeNone,
		"post-conversion signing: `none` (default), or `tips` to sign each branch tip as refs/tags/converted/<branch> via `git tag -s`")
	cmd.Flags().StringVar(&req.SignKey, "sign-key", "",
		"signing key id to pass to `git tag -s -u`; default uses the repo's user.signingkey")
	cmd.Flags().BoolVar(&req.KeepSourceObjects, "keep-source-objects", false,
		"keep the temporary SHA1 store on disk after conversion (for debugging)")
	cmd.Flags().StringVar(&req.MappingFile, "write-mapping", "",
		"write the full SHA1 → SHA256 mapping as a TSV to this path; useful for rewriting external references")
	cmd.Flags().BoolVar(&req.RewriteMessages, "rewrite-messages", false,
		"rewrite SHA1 hash references found in commit and tag messages to SHA256; rewritten objects no longer convert back to their SHA1 originals, so their signatures stop verifying")
	cmd.Flags().StringSliceVar(&req.CommitHeaders.Copy, "copy-commit-header", nil,
		"copy this commit header, which git does not convert, byte for byte; its value must never hold an object ID (repeatable; change-id is always copied)")
	cmd.Flags().StringSliceVar(&req.CommitHeaders.Translate, "translate-commit-header", nil,
		"translate the single object ID this commit header holds, as for a parent; the object must be reachable from a converted ref (repeatable)")
	cmd.Flags().Bool("no-rewrite-messages", false, "no effect: messages are no longer rewritten unless --rewrite-messages is passed")
	if err := cmd.Flags().MarkDeprecated("no-rewrite-messages", "messages are no longer rewritten by default; pass --rewrite-messages to opt in"); err != nil {
		panic(err)
	}
	cmd.Flags().BoolVar(&req.SkipOriginNotes, "no-origin-notes", false,
		"do not write a refs/notes/sha1-origin ref recording each commit's original SHA1")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")

	return cmd
}

// resolveConvertSHA256Args fills the source URL and the target from flags
// and/or positional args (see resolvePositionalEndpoints). A positional
// target is a URL to push to when git would read it as a remote, as for
// https://host/repo.git or the SCP-style git@host:repo.git, and a directory
// otherwise.
func resolveConvertSHA256Args(req *sha256convert.Request, args []string) error {
	target := ""
	if err := resolvePositionalEndpoints(&req.SourceURL, &target, args); err != nil {
		return err
	}
	isURL := isRemoteTarget(target)
	switch {
	case target == "":
	case isURL && req.TargetURL == "":
		req.TargetURL = target
	case !isURL && req.TargetDir == "":
		req.TargetDir = target
	default:
		// The argument is not quoted. It may be a URL carrying credentials.
		return errors.New("unexpected argument: the target is already set via flags")
	}
	if req.SourceURL == "" || (req.TargetDir == "" && req.TargetURL == "") {
		return errors.New("convert-sha256 requires a source URL and a target directory or URL")
	}
	return nil
}

// isRemoteTarget reports whether git would read target as a remote rather
// than a local path. An SCP-style address then reaches the target
// connection, which refuses SSH, instead of naming a new directory.
func isRemoteTarget(target string) bool {
	if strings.Contains(target, "://") {
		return true
	}
	u, err := transport.ParseURL(target)
	return err == nil && u.Scheme != "file"
}

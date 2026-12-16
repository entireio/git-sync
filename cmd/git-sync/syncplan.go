package main

import (
	"errors"
	"fmt"

	gitsync "entire.io/entire/git-sync"
	"entire.io/entire/git-sync/unstable"
	"github.com/spf13/cobra"
)

func newSyncCmd() *cobra.Command {
	return newSyncLikeCmd("sync", "Mirror refs and objects from source to target", false, gitsync.ModeSync)
}

func newReplicateCmd() *cobra.Command {
	return newSyncLikeCmd("replicate", "Fast-forward-only mirror from source to target", false, gitsync.ModeReplicate)
}

func newPlanCmd() *cobra.Command {
	return newSyncLikeCmd("plan", "Show what a sync or replicate would do without pushing", true, "")
}

func newSyncLikeCmd(name, short string, dryRun bool, defaultMode gitsync.OperationMode) *cobra.Command {
	var (
		mappings    []string
		jsonOutput  bool
		sourceAuth  gitsync.EndpointAuth
		targetAuth  gitsync.EndpointAuth
		branches    string
		modeValue   = defaultOperationMode(defaultMode)
		protocolVal = newProtocolFlag()
		legacyForce bool
		req         = unstable.SyncRequest{DryRun: dryRun}
	)

	cmd := &cobra.Command{
		Use:           name + " [flags] <source-url> <target-url>",
		Short:         short,
		Args:          cobra.MaximumNArgs(2),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if legacyForce {
				return errors.New("--force has been removed; use --force-with-lease (previous semantics) or --force-blind (real overwrite)")
			}
			req.Policy.Mode = gitsync.OperationMode(modeValue)
			req.Policy.Protocol = gitsync.ProtocolMode(protocolVal)

			if err := resolvePositionalEndpoints(&req.Source.URL, &req.Target.URL, args); err != nil {
				return err
			}

			if branches != "" {
				req.Scope.Branches = splitCSV(branches)
			}
			parsed, err := parseMappings(mappings)
			if err != nil {
				return err
			}
			req.Scope.Mappings = parsed

			if req.Source.URL == "" || req.Target.URL == "" {
				return fmt.Errorf("%s requires source and target repository URLs", name)
			}

			client := unstable.New(unstable.Options{
				Auth: gitsync.StaticAuthProvider{Source: sourceAuth, Target: targetAuth},
			})

			var result unstable.Result
			ctx := cmd.Context()
			switch {
			case dryRun:
				result, err = client.Plan(ctx, req)
			case req.Policy.Mode == gitsync.ModeReplicate:
				result, err = client.Replicate(ctx, req)
			default:
				result, err = client.Sync(ctx, req)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			printOutput(jsonOutput, result)

			if !dryRun && result.Blocked > 0 {
				return errors.New("one or more branches were skipped because the target was not fast-forwardable")
			}
			return nil
		},
	}

	addSourceEndpoint(cmd, &req.Source)
	addTargetEndpoint(cmd, &req.Target)
	addSourceAuth(cmd, &sourceAuth)
	addTargetAuth(cmd, &targetAuth)

	cmd.Flags().StringVar(&branches, "branch", "", "comma-separated branch list; default is all source branches")
	cmd.Flags().StringArrayVar(&mappings, "map", nil, "ref mapping in src:dst form; short names map branches, full refs map exact refs")
	if name == "plan" {
		cmd.Flags().Var(&modeValue, "mode", "operation mode: sync or replicate")
	}
	cmd.Flags().BoolVar(&req.Policy.IncludeTags, "tags", false, "mirror tags")
	cmd.Flags().BoolVar(&req.Policy.ForceWithLease, "force-with-lease", false, "allow non-fast-forward branch updates and retarget tags; receive-pack rejects updates where the target moved during the run (lease captured at session start)")
	cmd.Flags().BoolVar(&req.Policy.ForceBlind, "force-blind", false, "allow non-fast-forward branch updates and retarget tags; overwrite regardless of current target tip (matches `git push --force`)")
	cmd.Flags().BoolVar(&legacyForce, "force", false, "removed: pick --force-with-lease (previous semantics) or --force-blind (real overwrite)")
	if err := cmd.Flags().MarkHidden("force"); err != nil {
		panic(err)
	}
	cmd.MarkFlagsMutuallyExclusive("force-with-lease", "force-blind")
	cmd.Flags().BoolVar(&req.Policy.Prune, "prune", false, "delete managed target refs that no longer exist on source")
	cmd.Flags().BoolVar(&req.Policy.Atomic, "atomic", false, "sha256 to sha1 sync only: push every ref update and its origin notes in one atomic request; ignores --target-max-ref-updates and requires a target that supports atomic pushes")
	cmd.Flags().BoolVar(&req.Policy.RetranslateTags, "retranslate-tags", false, "sha256 to sha1 sync only: translate tags the target already has and record the origin notes their commits lack; the tags are never changed")
	cmd.Flags().BoolVar(&req.Policy.TrustOriginNotes, "trust-origin-notes", false, "sha256 to sha1 sync only: build on commits refs/notes/sha1-origin records even when they do not convert back to the noted SHA1 commit, as after a convert-sha256 before v0.11.0 or with --rewrite-messages")
	cmd.Flags().StringSliceVar(&req.Policy.CopyCommitHeaders, "copy-commit-header", nil, "sha256 to sha1 sync only: copy this commit header, which git does not convert, byte for byte (repeatable; change-id is always copied)")
	cmd.Flags().StringSliceVar(&req.Policy.TranslateCommitHeaders, "translate-commit-header", nil, "sha256 to sha1 sync only: translate the single object ID this commit header holds, as for a parent (repeatable)")
	// Tag inclusion is now handled at the library level (AllRefs implies
	// it in BuildDesiredRefs). Replicate keeps strict failure semantics —
	// its contract is "target refs match source," so BestEffort is not
	// bundled there; sync/plan get it for the best-effort UX.
	var implies []*bool
	usage := allRefsUsageBestEffort
	if defaultMode == gitsync.ModeReplicate {
		usage = allRefsUsageStrict
	} else {
		implies = append(implies, &req.Policy.BestEffort)
	}
	allRefsFlag(cmd, usage, &req.Scope.AllRefs, implies...)
	excludeRefPrefixFlag(cmd, &req.Scope.ExcludeRefPrefixes)
	cmd.Flags().BoolVar(&req.Options.CollectStats, "stats", false, "print transfer statistics")
	cmd.Flags().BoolVar(&req.Options.MeasureMemory, "measure-memory", false, "sample elapsed time and Go heap usage")
	cmd.Flags().BoolVar(&req.Options.Progress, "progress", false, "show live per-side throughput on stderr (TTY only)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	cmd.Flags().IntVar(&req.Options.MaterializedMaxObjects, "materialized-max-objects", unstable.DefaultMaterializedMaxObjects, "abort non-relay materialized syncs above this many objects")
	cmd.Flags().Int64Var(&req.Options.MaxPackBytes, "max-pack-bytes", 0, "abort bootstrap-relay push if the streamed source pack exceeds this many bytes")
	cmd.Flags().Int64Var(&req.Options.TargetMaxPackBytes, "target-max-pack-bytes", 0, "target receive-pack body size limit; batches are planned and auto-subdivided to fit")
	cmd.Flags().Int64Var(&req.Options.BootstrapFallbackMaxPackBytes, "bootstrap-fallback-max-pack-bytes", 0, "local byte ceiling for indivisible bootstrap checkpoints with no known server limit (0 disables fallback)")
	cmd.Flags().IntVar(&req.Options.TargetMaxRefUpdates, "target-max-ref-updates", 0, "max ref-update commands per receive-pack request; 0 uses the default (env GITSYNC_MAX_REF_UPDATES_PER_PUSH or 5000). Raise for entire-server targets (up to 25000); lower for providers that reject large ref pushes")
	cmd.Flags().StringVar(&req.Options.BootstrapStrategy, "bootstrap-strategy", "", "checkpoint chain ordering for bootstrap: \"first-parent\" (default) or \"topo\". Use \"topo\" for merge-heavy repos where individual first-parent steps drag in unboundedly large side branches; requires the target to allow non-fast-forward updates on the refs/gitsync/ namespace")
	cmd.Flags().IntVar(&req.Options.MaxHaves, "max-haves", 0, "cap on the target ref tips each fetch offers the source as haves; 0 (default) offers them all. Set it (256 is what git fetch uses) when a target with thousands of refs makes the source slow to answer; the source may then resend objects the target already holds")
	addProtocolFlag(cmd, &protocolVal)
	cmd.Flags().BoolVarP(&req.Options.Verbose, "verbose", "v", false, "verbose logging")

	return cmd
}

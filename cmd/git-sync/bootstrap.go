package main

import (
	"errors"
	"fmt"

	gitsync "entire.io/entire/git-sync"
	"entire.io/entire/git-sync/unstable"
	"github.com/spf13/cobra"
)

func newBootstrapCmd() *cobra.Command {
	var (
		mappings    []string
		jsonOutput  bool
		sourceAuth  gitsync.EndpointAuth
		targetAuth  gitsync.EndpointAuth
		branches    string
		protocolVal = newProtocolFlag()
		req         = unstable.BootstrapRequest{}
	)

	cmd := &cobra.Command{
		Use:           "bootstrap [flags] <source-url> <target-url>",
		Short:         "Seed an empty target by streaming the source pack",
		Args:          cobra.MaximumNArgs(2),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			req.Protocol = gitsync.ProtocolMode(protocolVal)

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
				return errors.New("bootstrap requires source and target repository URLs")
			}

			result, err := unstable.New(unstable.Options{
				Auth: gitsync.StaticAuthProvider{Source: sourceAuth, Target: targetAuth},
			}).Bootstrap(cmd.Context(), req)
			if err != nil {
				return fmt.Errorf("bootstrap: %w", err)
			}
			printOutput(jsonOutput, result)
			return nil
		},
	}

	addSourceEndpoint(cmd, &req.Source)
	addTargetEndpoint(cmd, &req.Target)
	addSourceAuth(cmd, &sourceAuth)
	addTargetAuth(cmd, &targetAuth)

	cmd.Flags().StringVar(&branches, "branch", "", "comma-separated branch list; default is all source branches")
	cmd.Flags().StringArrayVar(&mappings, "map", nil, "ref mapping in src:dst form; short names map branches, full refs map exact refs")
	cmd.Flags().BoolVar(&req.IncludeTags, "tags", false, "mirror tags")
	allRefsFlag(cmd, allRefsUsageBestEffort, &req.Scope.AllRefs, &req.BestEffort)
	excludeRefPrefixFlag(cmd, &req.Scope.ExcludeRefPrefixes)
	cmd.Flags().BoolVar(&req.Options.CollectStats, "stats", false, "print transfer statistics")
	cmd.Flags().BoolVar(&req.Options.MeasureMemory, "measure-memory", false, "sample elapsed time and Go heap usage")
	cmd.Flags().BoolVar(&req.Options.Progress, "progress", false, "show live per-side throughput on stderr (TTY only)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	cmd.Flags().Int64Var(&req.Options.MaxPackBytes, "max-pack-bytes", 0, "abort bootstrap if the streamed source pack exceeds this many bytes")
	cmd.Flags().Int64Var(&req.Options.TargetMaxPackBytes, "target-max-pack-bytes", 0, "target receive-pack body size limit; batches are planned and auto-subdivided to fit")
	cmd.Flags().Int64Var(&req.Options.BootstrapFallbackMaxPackBytes, "bootstrap-fallback-max-pack-bytes", 0, "local byte ceiling for indivisible bootstrap checkpoints with no known server limit (0 disables fallback)")
	cmd.Flags().IntVar(&req.Options.TargetMaxRefUpdates, "target-max-ref-updates", 0, "max ref-update commands per receive-pack request; 0 uses the default (env GITSYNC_MAX_REF_UPDATES_PER_PUSH or 5000). Raise for entire-server targets (up to 25000); lower for providers that reject large ref pushes")
	cmd.Flags().StringVar(&req.Options.BootstrapStrategy, "bootstrap-strategy", "", "checkpoint chain ordering: \"first-parent\" (default) or \"topo\". Use \"topo\" for merge-heavy repos where individual first-parent steps drag in unboundedly large side branches; requires the target to allow non-fast-forward updates on the refs/gitsync/ namespace")
	cmd.Flags().IntVar(&req.Options.MaxHaves, "max-haves", 0, "cap on the target ref tips each fetch offers the source as haves; 0 (default) offers them all. Set it (256 is what git fetch uses) when a target with thousands of refs makes the source slow to answer; the source may then resend objects the target already holds")
	addProtocolFlag(cmd, &protocolVal)
	cmd.Flags().BoolVarP(&req.Options.Verbose, "verbose", "v", false, "verbose logging")

	return cmd
}

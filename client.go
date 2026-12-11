package gitsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"entire.io/entire/git-sync/internal/syncer"
	"entire.io/entire/git-sync/internal/validation"
)

// Options configures a Client. It is intentionally small in the first public cut.
type Options struct {
	HTTPClient *http.Client
	Auth       AuthProvider
	// BootstrapLogger receives one structured diagnostic per checkpoint upload,
	// including failures, one per GitHub repository-size lookup (warning
	// level when the size could not be read), and the bootstrap planning and
	// progress lines (Info for progress, Warn for pushes the target refused
	// or timed out and for leftover resume markers, Debug for per-branch
	// detail), independently of
	// verbose protocol logging. Records carry the caller's context.
	// Nil disables these diagnostics. Bytes read are not proof of bytes
	// accepted by the target.
	BootstrapLogger *slog.Logger
	// BootstrapFallbackMaxPackBytes bounds indivisible checkpoint uploads when
	// the target has not announced a limit. Positive values disable projection
	// and the batching margin for these uploads only. Non-positive disables the
	// fallback. This is local policy, not evidence of the target's capacity.
	BootstrapFallbackMaxPackBytes int64
	// BootstrapBatchThreshold opts Replicate into checkpointed transfer when
	// an empty target lacks at least this many refs or a live bootstrap marker
	// remains. On empty targets below that threshold, a speculative branch
	// pack switches to batching after 512 MiB. Non-positive keeps the
	// existing preflight and fallback behavior.
	// Requires a protocol v2 source with fetch filtering.
	BootstrapBatchThreshold int
	// ResumePartialBootstrap also applies the threshold to missing creates
	// on a populated target. Leave false for ordinary incremental jobs.
	ResumePartialBootstrap bool
	// OnProgress, when non-nil, is called each time a bootstrap landed
	// something on the target: a checkpoint advanced a temp ref, or a ref was
	// created. It is the signal a caller uses to tell a slow bootstrap from a
	// stuck one, and to extend a time budget while work keeps landing.
	//
	// Bootstrap only, including the batched bootstrap a replicate falls back
	// to when the target refuses its pack; incremental, materialized and
	// plain replicate pushes do not report through it. A create is reported
	// once the target confirmed it: an "ok" in its per-ref status, even when
	// the push failed as a whole, or, for a branch create that status left in
	// doubt or refused, the branch at the pushed hash in the target's ref
	// listing. That listing cannot tell which run created the branch, so two
	// overlapping runs can both report it. Only branch creates are checked
	// against the listing: against a target that sends no per-ref status,
	// other creates (one-shot, branch groups, subsumed branches, tags and
	// other refs) are never reported. Deleting bootstrap scaffolding is not
	// progress and is not reported.
	//
	// Called synchronously from the goroutine driving the sync, after the
	// target confirmed the update; implementations must return quickly and
	// must not call back into the Client. Nil disables it.
	OnProgress func(ProgressEvent)
}

// Client provides the public orchestration API for git-sync.
type Client struct {
	httpClient                    *http.Client
	auth                          AuthProvider
	bootstrapLogger               *slog.Logger
	bootstrapFallbackMaxPackBytes int64
	bootstrapBatchThreshold       int
	resumePartialBootstrap        bool
	onProgress                    func(ProgressEvent)
}

// New constructs a new Client.
func New(opts Options) *Client {
	return &Client{
		httpClient: opts.HTTPClient, auth: opts.Auth, bootstrapLogger: opts.BootstrapLogger,
		bootstrapFallbackMaxPackBytes: opts.BootstrapFallbackMaxPackBytes,
		bootstrapBatchThreshold:       opts.BootstrapBatchThreshold,
		resumePartialBootstrap:        opts.ResumePartialBootstrap,
		onProgress:                    opts.OnProgress,
	}
}

// syncerProgress adapts Options.OnProgress to the syncer's event type. Nil
// stays nil, so the strategy skips the per-event work entirely.
func syncerProgress(fn func(ProgressEvent)) func(syncer.ProgressEvent) {
	if fn == nil {
		return nil
	}
	return func(e syncer.ProgressEvent) {
		fn(ProgressEvent{Kind: progressKind(e.Kind), Ref: e.Ref.String(), Hash: hashString(e.Hash)})
	}
}

// progressKind maps the syncer's progress kind to the public one. A switch
// rather than a cast, so the exhaustive linter flags a kind added to the
// strategy without a public counterpart.
func progressKind(k syncer.ProgressKind) ProgressKind {
	switch k {
	case syncer.ProgressTempRefAdvanced:
		return ProgressTempRefAdvanced
	case syncer.ProgressRefCreated:
		return ProgressRefCreated
	}
	return ProgressKind(k)
}

// Probe inspects a source remote and optional target remote.
func (c *Client) Probe(ctx context.Context, req ProbeRequest) (ProbeResult, error) {
	if err := req.Validate(); err != nil {
		return ProbeResult{}, err
	}
	cfg, err := c.buildProbeConfig(ctx, req)
	if err != nil {
		return ProbeResult{}, err
	}
	result, err := syncer.Probe(ctx, cfg)
	if err != nil {
		return ProbeResult{}, fmt.Errorf("probe: %w", err)
	}
	return fromProbeResult(result), nil
}

// Plan computes ref actions without pushing.
//
// On a run that reached the remotes, the returned PlanResult is populated even when
// the error is non-nil: Execution carries the strategy that ran (OperationMode,
// TransferMode, Reason, Batch) and Refs the plan it attempted, so a caller can
// report WHICH path failed rather than only that something did. Counts are NOT
// populated on that path — Applied is 0 even where refs were pushed before the
// failure — so read Refs for what was attempted and ignore Counts entirely.
//
// A request that never got that far — Validate or config resolution failing —
// still returns a zero PlanResult, since there is no run to describe.
func (c *Client) Plan(ctx context.Context, req PlanRequest) (PlanResult, error) {
	if err := req.Validate(); err != nil {
		return PlanResult{}, err
	}
	cfg, err := c.buildSyncConfig(ctx, SyncRequest(req), true)
	if err != nil {
		return PlanResult{}, err
	}
	result, err := syncer.Run(ctx, cfg)
	if err != nil {
		return fromSyncResult(result), fmt.Errorf("plan: %w", err)
	}
	return fromSyncResult(result), nil
}

// Sync executes a sync between two remotes.
//
// On a run that reached the remotes, the returned SyncResult is populated even when
// the error is non-nil: Execution carries the strategy that ran (OperationMode,
// TransferMode, Reason, Batch) and Refs the plan it attempted, so a caller can
// report WHICH path failed rather than only that something did. Counts are NOT
// populated on that path — Applied is 0 even where refs were pushed before the
// failure — so read Refs for what was attempted and ignore Counts entirely.
//
// A request that never got that far — Validate or config resolution failing —
// still returns a zero SyncResult, since there is no run to describe.
func (c *Client) Sync(ctx context.Context, req SyncRequest) (SyncResult, error) {
	if err := req.Validate(); err != nil {
		return SyncResult{}, err
	}
	cfg, err := c.buildSyncConfig(ctx, req, false)
	if err != nil {
		return SyncResult{}, err
	}
	result, err := syncer.Run(ctx, cfg)
	if err != nil {
		return fromSyncResult(result), fmt.Errorf("sync: %w", err)
	}
	return fromSyncResult(result), nil
}

// Replicate executes source-authoritative relay-only replication between two remotes.
//
// Populates the returned SyncResult on error the same way Sync does.
func (c *Client) Replicate(ctx context.Context, req SyncRequest) (SyncResult, error) {
	req.Policy.Mode = ModeReplicate
	return c.Sync(ctx, req)
}

func (c *Client) buildProbeConfig(ctx context.Context, req ProbeRequest) (syncer.Config, error) {
	sourceAuth, err := c.authFor(ctx, req.Source, SourceRole)
	if err != nil {
		return syncer.Config{}, err
	}
	cfg := syncer.Config{
		Source:             syncerEndpoint(req.Source, sourceAuth),
		HTTPClient:         c.httpClient,
		IncludeTags:        req.IncludeTags,
		AllRefs:            req.AllRefs,
		ExcludeRefPrefixes: append([]string(nil), req.ExcludeRefPrefixes...),
		ShowStats:          req.CollectStats,
		ProtocolMode:       string(req.Protocol),
	}
	if req.Target != nil {
		targetAuth, err := c.authFor(ctx, *req.Target, TargetRole)
		if err != nil {
			return syncer.Config{}, err
		}
		cfg.Target = syncerEndpoint(*req.Target, targetAuth)
	}
	return cfg, nil
}

func (c *Client) buildSyncConfig(ctx context.Context, req SyncRequest, dryRun bool) (syncer.Config, error) {
	sourceAuth, err := c.authFor(ctx, req.Source, SourceRole)
	if err != nil {
		return syncer.Config{}, err
	}
	targetAuth, err := c.authFor(ctx, req.Target, TargetRole)
	if err != nil {
		return syncer.Config{}, err
	}
	return syncer.Config{
		Source:                        syncerEndpoint(req.Source, sourceAuth),
		Target:                        syncerEndpoint(req.Target, targetAuth),
		BootstrapLogger:               c.bootstrapLogger,
		BootstrapFallbackMaxPackBytes: c.bootstrapFallbackMaxPackBytes,
		BootstrapBatchThreshold:       c.bootstrapBatchThreshold,
		ResumePartialBootstrap:        c.resumePartialBootstrap,
		OnProgress:                    syncerProgress(c.onProgress),
		HTTPClient:                    c.httpClient,
		Branches:                      append([]string(nil), req.Scope.Branches...),
		Mappings:                      validationMappings(req.Scope.Mappings),
		AllRefs:                       req.Scope.AllRefs,
		ExcludeRefPrefixes:            append([]string(nil), req.Scope.ExcludeRefPrefixes...),
		ExcludeRefs:                   append([]string(nil), req.Scope.ExcludeRefs...),
		IncludeRefPrefixes:            append([]string(nil), req.Scope.IncludeRefPrefixes...),
		IndependentHistoryRefPrefixes: append([]string(nil), req.Scope.IndependentHistoryRefPrefixes...),
		IncludeTags:                   req.Policy.IncludeTags,
		DryRun:                        dryRun,
		ShowStats:                     req.CollectStats,
		Mode:                          string(req.Policy.Mode),
		ForceWithLease:                req.Policy.ForceWithLease,
		ForceBlind:                    req.Policy.ForceBlind,
		Prune:                         req.Policy.Prune,
		BestEffort:                    req.Policy.BestEffort,
		Atomic:                        req.Policy.Atomic,
		RetranslateTags:               req.Policy.RetranslateTags,
		CopyCommitHeaders:             req.Policy.CopyCommitHeaders,
		TranslateCommitHeaders:        req.Policy.TranslateCommitHeaders,
		AllowEmptySource:              req.Policy.AllowEmptySource,
		AllowEmptyScope:               req.Policy.AllowEmptyScope,
		SourceAssertedEmpty:           req.Policy.SourceAssertedEmpty,
		TargetAssertedEmpty:           req.Policy.TargetAssertedEmpty,
		ProtocolMode:                  string(req.Policy.Protocol),
		MaterializedMaxObjects:        syncer.DefaultMaterializedMaxObjects,
	}, nil
}

func (c *Client) authFor(ctx context.Context, endpoint Endpoint, role EndpointRole) (EndpointAuth, error) {
	if c.auth == nil {
		return EndpointAuth{}, nil
	}
	auth, err := c.auth.AuthFor(ctx, endpoint, role)
	if err != nil {
		return EndpointAuth{}, fmt.Errorf("resolve auth for %s: %w", role, err)
	}
	return auth, nil
}

func (r SyncRequest) Validate() error {
	return validateSyncFields(r.Source, r.Target, r.Scope, r.Policy)
}

func (r PlanRequest) Validate() error {
	return validateSyncFields(r.Source, r.Target, r.Scope, r.Policy)
}

// validateSyncFields validates the fields shared by SyncRequest and
// PlanRequest, whose Validate methods are otherwise identical.
func validateSyncFields(source, target Endpoint, scope RefScope, policy SyncPolicy) error {
	if source.URL == "" {
		return errors.New("source URL is required")
	}
	if target.URL == "" {
		return errors.New("target URL is required")
	}
	if err := validateOperationMode(policy.Mode); err != nil {
		return err
	}
	if err := policy.Validate(); err != nil {
		return err
	}
	if _, err := validation.NormalizeProtocolMode(string(policy.Protocol)); err != nil {
		return fmt.Errorf("normalize protocol: %w", err)
	}
	if _, err := validation.ValidateMappings(validationMappings(scope.Mappings), scope.AllRefs); err != nil {
		return fmt.Errorf("validate mappings: %w", err)
	}
	// The half of the AllowEmptySource contract that needs the scope as well as
	// the policy, so it cannot live on SyncPolicy.Validate. Silently accepting
	// it left the caller with the historical "no source refs matched" and no
	// hint that their policy had been discarded.
	if policy.AllowEmptySource && !scope.AllRefs {
		return errors.New("AllowEmptySource requires Scope.AllRefs; a narrowed scope cannot establish that a repository is empty")
	}
	// The scoped members of the same family. The syncer repeats them at the
	// edge that covers the callers which bypass this one.
	if err := validation.ValidateIncludeRefPrefixes(scope.IncludeRefPrefixes); err != nil {
		return fmt.Errorf("validate include ref prefixes: %w", err)
	}
	if err := validation.ValidateIndependentHistoryRefPrefixes(scope.IndependentHistoryRefPrefixes); err != nil {
		return fmt.Errorf("validate independent history ref prefixes: %w", err)
	}
	if policy.AllowEmptyScope && len(scope.IncludeRefPrefixes) == 0 {
		return errors.New("AllowEmptyScope requires Scope.IncludeRefPrefixes; without a scope to be empty the policy has nothing to act on")
	}
	// The empty-scope rule reads "the source advertised refs" off a listing
	// AllRefs keeps unnarrowed; under a narrower scope RefPrefixes asks for
	// refs/heads/ alone, so a refs/tags/ include prefix would see an empty
	// advertisement for a reason that has nothing to do with the namespace.
	if policy.AllowEmptyScope && !scope.AllRefs {
		return errors.New("AllowEmptyScope requires Scope.AllRefs; a narrowed listing cannot tell an empty namespace from one it never asked about")
	}
	if policy.AllowEmptySource && len(scope.IncludeRefPrefixes) > 0 {
		return errors.New("AllowEmptySource and Scope.IncludeRefPrefixes are mutually exclusive; a prefix-scoped listing cannot establish that a repository is empty (use AllowEmptyScope)")
	}
	return nil
}

func (r ProbeRequest) Validate() error {
	if r.Source.URL == "" {
		return errors.New("source URL is required")
	}
	if r.Target != nil && r.Target.URL == "" {
		return errors.New("target URL is required when target endpoint is provided")
	}
	if _, err := validation.NormalizeProtocolMode(string(r.Protocol)); err != nil {
		return fmt.Errorf("normalize protocol: %w", err)
	}
	return nil
}

func syncerEndpoint(ep Endpoint, auth EndpointAuth) syncer.Endpoint {
	return syncer.Endpoint{
		URL:                    ep.URL,
		Username:               auth.Username,
		Token:                  auth.Token,
		BearerToken:            auth.BearerToken,
		SkipTLSVerify:          auth.SkipTLSVerify,
		FollowInfoRefsRedirect: ep.FollowInfoRefsRedirect,
	}
}

func validateOperationMode(mode OperationMode) error {
	switch mode {
	case "", ModeSync, ModeReplicate:
		return nil
	default:
		return fmt.Errorf("unsupported operation mode %q", mode)
	}
}

func validationMappings(mappings []RefMapping) []validation.RefMapping {
	out := make([]validation.RefMapping, 0, len(mappings))
	for _, mapping := range mappings {
		out = append(out, validation.RefMapping{
			Source: mapping.Source,
			Target: mapping.Target,
		})
	}
	return out
}

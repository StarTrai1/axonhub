package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
)

// ChannelModelsCandidate represents a resolved channel and its matched model entries.
type ChannelModelsCandidate struct {
	Channel   *biz.Channel
	Priority  int
	Models    []biz.ChannelModelEntry
	APIFormat string // selected endpoint API format for this candidate
	// modelAPIFormats stores the selected endpoint format for each model entry.
	// Models are retried in order, so the candidate-level APIFormat is updated
	// from this slice whenever the current model changes.
	modelAPIFormats    []string
	TraceSticky        bool // selected from the last successful trace or thread channel
	ModelRoutingPolicy *ModelRoutingPolicy
	// DefaultMaxTokens is the AxonHub model card output limit, used as the
	// Anthropic max_tokens fallback when the client omitted an output cap.
	// Zero means the catalog model has no usable limit.
	DefaultMaxTokens int64
	// ContextTokens bounds exact retained-history replay; zero disables it.
	ContextTokens int
}

// ModelRoutingPolicy contains model-level overrides carried from model
// resolution into the load-balancing decorator without another database query.
type ModelRoutingPolicy struct {
	LoadBalancerStrategy string
	TraceStickyMode      string
}

// resolvedAssociationCandidate keeps the association-level metadata produced by
// resolution so request-dependent filtering can run afterwards without mixing
// conditional logic into association matching.
type resolvedAssociationCandidate struct {
	channel  *biz.Channel
	priority int
	models   []biz.ChannelModelEntry
	when     *objects.ModelAssociationWhen
}

// CandidateSelector defines the interface for selecting channel model candidates.
type CandidateSelector interface {
	Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error)
}

// PreviousChannelProvider provides the most recently selected channel for
// trace and thread routing scopes.
type PreviousChannelProvider interface {
	GetPreviousChannelID(ctx context.Context, traceID int) (int, error)
	GetPreviousChannelIDByThread(ctx context.Context, threadID int) (int, error)
}

// associationCacheEntry stores cached association resolution results.
type associationCacheEntry struct {
	associations            []*objects.ModelAssociation
	associationSignature    string
	candidates              []*resolvedAssociationCandidate
	channelCount            int
	latestChannelUpdateTime time.Time
	latestModelUpdateTime   time.Time
	channelCacheVersion     int64
	cachedAt                time.Time
}

const (
	// associationCacheTTL is the time-to-live for association cache entries.
	// After this duration, cache entries are invalidated even if channels haven't changed.
	associationCacheTTL        = 5 * time.Minute
	associationCacheMaxEntries = 1024
)

// DefaultSelector directly selects enabled channels supporting the requested model.
type DefaultSelector struct {
	ChannelService *biz.ChannelService
	ModelService   *biz.ModelService // Optional: for AxonHub Model resolution
	SystemService  *biz.SystemService

	// Association resolution cache
	cacheMu                  sync.RWMutex
	associationCache         map[string]*associationCacheEntry
	associationCachePrunedAt time.Time
}

func NewDefaultSelector(channelService *biz.ChannelService, modelService *biz.ModelService, systemService *biz.SystemService) *DefaultSelector {
	return &DefaultSelector{
		ChannelService:   channelService,
		ModelService:     modelService,
		SystemService:    systemService,
		associationCache: make(map[string]*associationCacheEntry),
	}
}

func (s *DefaultSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	searchOnly := s.selectSearchOnlyCandidates(ctx, req)
	searchOnly = append(searchOnly, s.selectImageOnlyCandidates(ctx, req)...)
	candidates, err := s.selectModelOrChannelCandidates(ctx, req)
	if err != nil {
		if len(searchOnly) == 0 || !errors.Is(err, biz.ErrInvalidModel) {
			return nil, err
		}
	}
	if len(searchOnly) == 0 && !isStandaloneSearch(req) {
		return filterSearchOnlyCandidates(candidates, req, ctx), nil
	}
	// Dedicated search channels are injected before project/key profile filters.
	// They do not create generation associations for the requested model.
	seen := make(map[int]bool, len(candidates))
	// Dedicated search selection owns the explicit model even when this channel
	// also appears through a matching generation model association.
	if isStandaloneSearch(req) || isStandaloneImage(req) {
		candidates = filterSearchOnlyCandidates(candidates, nil, ctx)
	}
	for _, candidate := range candidates {
		seen[candidate.Channel.ID] = true
	}
	for _, candidate := range searchOnly {
		if !seen[candidate.Channel.ID] {
			candidates = append(candidates, candidate)
		}
	}
	return filterSearchOnlyCandidates(candidates, req, ctx), nil
}

func (s *DefaultSelector) selectModelOrChannelCandidates(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	candidates, err := s.selectModelCandidates(ctx, req)
	if err != nil {
		if ent.IsNotFound(err) {
			// Check if fallback to legacy channel selection is allowed
			settings := s.modelSettings(ctx)
			if settings.FallbackToChannelsOnModelNotFound {
				return s.selectChannelCadidates(ctx, req)
			}

			return nil, fmt.Errorf("%w: %q", biz.ErrInvalidModel, req.Model)
		}

		return nil, fmt.Errorf("%w: %q", err, req.Model)
	}

	return candidates, nil
}

// modelSettings prefers the snapshot of the request being served, since the
// selector is shared across requests.
func (s *DefaultSelector) modelSettings(ctx context.Context) *biz.SystemModelSettings {
	if settings := requestSettingsFromContext(ctx); settings != nil {
		return &settings.ModelSettings
	}

	return s.SystemService.ModelSettingsOrDefault(ctx)
}

// selectChannelCadidates performs the original channel selection logic.
func (s *DefaultSelector) selectChannelCadidates(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	channels := s.ChannelService.GetEnabledChannels()

	candidates := make([]*ChannelModelsCandidate, 0, len(channels))
	for _, ch := range channels {
		entries := ch.GetModelEntries()

		entry, ok := entries[req.Model]
		if !ok || !allowsChannelModelForRequest(ch, entry, req.RequestType) {
			continue
		}

		endpoints, forced := applyForcedAPIFormatsForRequest(ctx, ch, []biz.ChannelModelEntry{entry}, req.Model, req.RequestType, ch.ResolveEndpoints())
		apiFormat := selectEndpointAPIFormat(ctx, ch, endpoints, req, forced, entry.ActualModel)
		if requiresExplicitEndpoint(req.RequestType) && apiFormat == "" {
			continue
		}

		candidates = append(candidates, &ChannelModelsCandidate{
			Channel:   ch,
			Priority:  0,
			Models:    []biz.ChannelModelEntry{entry},
			APIFormat: apiFormat,
		})
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "selected channel candidates for model",
			log.String("model", req.Model),
			log.Int("count", len(candidates)),
			log.Any("candidates", candidates),
		)
	}

	return candidates, nil
}

func (s *DefaultSelector) selectModelCandidates(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	model, err := s.ModelService.GetModelByModelID(ctx, req.Model, model.StatusEnabled)
	if err != nil {
		return nil, fmt.Errorf("failed to query AxonHub Model: %w", err)
	}

	systemSettings := s.modelSettings(ctx)
	developerAssociationCount, modelAssociationCount, developerInheritanceDisabled := effectiveAssociationSourceCounts(systemSettings, model)
	associations := biz.EffectiveModelAssociations(systemSettings, model)
	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "computed effective model associations",
			log.String("model", model.ModelID),
			log.String("developer", model.Developer),
			log.Int("developer_association_count", developerAssociationCount),
			log.Int("model_association_count", modelAssociationCount),
			log.Bool("developer_inheritance_disabled", developerInheritanceDisabled),
			log.Int("effective_association_count", len(associations)),
		)
	}
	if len(associations) == 0 {
		if log.DebugEnabled(ctx) {
			log.Debug(ctx, "model has no associations", log.String("model", req.Model))
		}

		return []*ChannelModelsCandidate{}, nil
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "model associations found",
			log.String("model", req.Model),
			log.Int("association_count", len(associations)),
			log.Any("associations", associations),
		)
	}

	resolvedCandidates, err := s.resolveAssociations(ctx, model, associations)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve associations: %w", err)
	}

	candidates := filterResolvedCandidatesForRequest(ctx, req, resolvedCandidates)
	if len(candidates) == 0 {
		if log.DebugEnabled(ctx) {
			log.Debug(ctx, "no candidates matched request conditions",
				log.String("model", req.Model),
			)
		}

		return []*ChannelModelsCandidate{}, nil
	}

	strategy := objects.RoutingPolicyDefault
	traceStickyMode := objects.RoutingPolicyDefault
	if model.Settings != nil {
		strategy = objects.NormalizeRoutingPolicyValue(model.Settings.LoadBalancerStrategy)
		traceStickyMode = objects.NormalizeRoutingPolicyValue(model.Settings.TraceStickyMode)
	}
	modelRoutingPolicy := &ModelRoutingPolicy{
		LoadBalancerStrategy: strategy,
		TraceStickyMode:      traceStickyMode,
	}
	defaultMaxTokens := modelCardOutputLimit(model)
	for _, candidate := range candidates {
		candidate.ModelRoutingPolicy = modelRoutingPolicy
		candidate.DefaultMaxTokens = defaultMaxTokens
		if model.ModelCard != nil {
			candidate.ContextTokens = model.ModelCard.Limit.Context
		}
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "selected model candidates for model",
			log.String("model", req.Model),
			log.Int("count", len(candidates)),
			log.Any("candidates", candidates),
		)
	}

	return candidates, nil
}

// resolveAssociations resolves model associations into an intermediate form that
// still retains each association's `When` condition. The caller can then apply
// request-specific filtering in a dedicated pass after structural matching.
// Results are cached per model ID and invalidated when channel count, latest
// update time, or model update time changes.
func (s *DefaultSelector) resolveAssociations(
	ctx context.Context,
	model *ent.Model,
	associations []*objects.ModelAssociation,
) ([]*resolvedAssociationCandidate, error) {
	// Read version before channels to avoid storing an older channel snapshot with
	// a newer cache version if the enabled-channels cache swaps between the reads.
	// The inverse interleaving only causes a conservative cache miss.
	channelCacheVersion := s.ChannelService.GetCacheVersion()
	channels := s.ChannelService.GetEnabledChannels()
	if len(channels) == 0 {
		return []*resolvedAssociationCandidate{}, nil
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "resolving associations",
			log.String("model", model.ModelID),
			log.Int("enabled_channels", len(channels)),
			log.Any("channel_names", lo.Map(channels, func(ch *biz.Channel, _ int) string { return ch.Name })),
		)
	}

	// Use model ID as cache key
	modelID := model.ModelID
	associationSignature := modelAssociationSignature(associations)
	channelCount := len(channels)
	latestChannelUpdateTime := s.getLatestChannelUpdateTime(channels)
	latestModelUpdateTime := model.UpdatedAt

	// Try to get from cache
	s.cacheMu.RLock()

	if entry, ok := s.associationCache[modelID]; ok {
		// Check if cache is still valid:
		// 1. Channel cache version hasn't changed (most reliable: detects any cache swap)
		// 2. Channel count hasn't changed
		// 3. No channel has been updated
		// 4. Model hasn't been updated
		// 5. Cache hasn't expired (5 minutes)
		if entry.channelCacheVersion == channelCacheVersion &&
			entry.associationSignature == associationSignature &&
			entry.channelCount == channelCount &&
			entry.latestChannelUpdateTime.Equal(latestChannelUpdateTime) &&
			entry.latestModelUpdateTime.Equal(latestModelUpdateTime) &&
			time.Since(entry.cachedAt) < associationCacheTTL {
			s.cacheMu.RUnlock()

			if log.DebugEnabled(ctx) {
				log.Debug(ctx, "using cached association resolution",
					log.String("model_id", modelID),
					log.Int("candidates", len(entry.candidates)),
					log.Duration("age", time.Since(entry.cachedAt)))
			}

			return entry.candidates, nil
		}
	}

	s.cacheMu.RUnlock()

	// Cache miss or invalid, resolve associations first. Request-specific `When`
	// filtering is intentionally deferred to a separate pass afterwards.
	matches := biz.MatchAssociations(associations, channels)

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "association matching results",
			log.String("model", model.ModelID),
			log.Int("matched_associations", len(matches)),
			log.Any("connections", lo.FlatMap(matches, func(match *biz.AssociationMatch, _ int) []map[string]any {
				return lo.Map(match.Connections, func(conn *biz.ModelChannelConnection, _ int) map[string]any {
					return map[string]any{
						"channel_id":   conn.Channel.ID,
						"channel_name": conn.Channel.Name,
						"priority":     conn.Priority,
						"model_count":  len(conn.Models),
						"has_when":     match.Association != nil && match.Association.When != nil,
						"models": lo.Map(conn.Models, func(entry biz.ChannelModelEntry, _ int) map[string]any {
							return map[string]any{
								"request_model": entry.RequestModel,
								"actual_model":  entry.ActualModel,
							}
						}),
					}
				})
			})),
		)
	}

	// Build channel lookup map for O(1) access
	channelMap := make(map[int]*biz.Channel, len(channels))
	for _, ch := range channels {
		channelMap[ch.ID] = ch
	}

	resolvedCandidates := make([]*resolvedAssociationCandidate, 0, len(matches))
	for _, match := range matches {
		for _, conn := range match.Connections {
			bizCh, found := channelMap[conn.Channel.ID]
			if !found || bizCh == nil {
				continue
			}

			resolvedCandidates = append(resolvedCandidates, &resolvedAssociationCandidate{
				channel:  bizCh,
				priority: conn.Priority,
				models:   append([]biz.ChannelModelEntry(nil), conn.Models...),
				when:     match.Association.When,
			})
		}
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "resolved association candidates",
			log.String("model", modelID),
			log.Int("resolved_candidates", len(resolvedCandidates)),
			log.Any("resolved_candidates_detail", lo.Map(resolvedCandidates, func(candidate *resolvedAssociationCandidate, _ int) map[string]any {
				return map[string]any{
					"channel_id":   candidate.channel.ID,
					"channel_name": candidate.channel.Name,
					"priority":     candidate.priority,
					"model_count":  len(candidate.models),
					"has_when":     candidate.when != nil,
				}
			})),
		)
	}

	// Update cache
	s.cacheMu.Lock()
	s.pruneAssociationCacheLocked(time.Now(), channelCacheVersion)
	s.associationCache[modelID] = &associationCacheEntry{
		associations:            append([]*objects.ModelAssociation(nil), associations...),
		associationSignature:    associationSignature,
		candidates:              resolvedCandidates,
		channelCount:            channelCount,
		latestChannelUpdateTime: latestChannelUpdateTime,
		latestModelUpdateTime:   latestModelUpdateTime,
		channelCacheVersion:     channelCacheVersion,
		cachedAt:                time.Now(),
	}
	s.cacheMu.Unlock()

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "cached association resolution",
			log.String("cache_key", model.ModelID),
			log.Int("candidates", len(resolvedCandidates)))
	}

	return resolvedCandidates, nil
}

// Opportunistic bounded eviction releases removed models and old channel
// snapshots without introducing another background worker or changing validity
// checks on reads. Caller holds cacheMu for writing.
func (s *DefaultSelector) pruneAssociationCacheLocked(now time.Time, channelVersion int64) {
	if len(s.associationCache) < associationCacheMaxEntries && now.Sub(s.associationCachePrunedAt) < associationCacheTTL {
		return
	}
	s.associationCachePrunedAt = now
	var oldestKey string
	var oldestTime time.Time
	for key, entry := range s.associationCache {
		if now.Sub(entry.cachedAt) >= associationCacheTTL || entry.channelCacheVersion != channelVersion {
			delete(s.associationCache, key)
			continue
		}
		if oldestTime.IsZero() || entry.cachedAt.Before(oldestTime) {
			oldestKey, oldestTime = key, entry.cachedAt
		}
	}
	if len(s.associationCache) >= associationCacheMaxEntries {
		delete(s.associationCache, oldestKey)
	}
}

func modelAssociationSignature(associations []*objects.ModelAssociation) string {
	h := fnv.New64a()
	writeSignatureInt(h, len(associations))
	for _, assoc := range associations {
		writeAssociationSignature(h, assoc)
	}

	return strconv.FormatUint(h.Sum64(), 16)
}

func writeAssociationSignature(h hash.Hash64, assoc *objects.ModelAssociation) {
	if assoc == nil {
		writeSignatureString(h, "<nil>")
		return
	}

	writeSignatureString(h, assoc.Type)
	writeSignatureInt(h, assoc.Priority)
	writeSignatureBool(h, assoc.Disabled)
	writeAssociationWhenSignature(h, assoc.When)
	if assoc.ChannelModel != nil {
		writeSignatureString(h, "channelModel")
		writeSignatureInt(h, assoc.ChannelModel.ChannelID)
		writeSignatureString(h, assoc.ChannelModel.ModelID)
	}
	if assoc.ChannelRegex != nil {
		writeSignatureString(h, "channelRegex")
		writeSignatureInt(h, assoc.ChannelRegex.ChannelID)
		writeSignatureString(h, assoc.ChannelRegex.Pattern)
	}
	if assoc.Regex != nil {
		writeSignatureString(h, "regex")
		writeSignatureString(h, assoc.Regex.Pattern)
		writeExcludeSignature(h, assoc.Regex.Exclude)
	}
	if assoc.ModelID != nil {
		writeSignatureString(h, "modelId")
		writeSignatureString(h, assoc.ModelID.ModelID)
		writeExcludeSignature(h, assoc.ModelID.Exclude)
	}
	if assoc.ChannelTagsModel != nil {
		writeSignatureString(h, "channelTagsModel")
		writeStringSliceSignature(h, assoc.ChannelTagsModel.ChannelTags)
		writeSignatureString(h, assoc.ChannelTagsModel.ModelID)
	}
	if assoc.ChannelTagsRegex != nil {
		writeSignatureString(h, "channelTagsRegex")
		writeStringSliceSignature(h, assoc.ChannelTagsRegex.ChannelTags)
		writeSignatureString(h, assoc.ChannelTagsRegex.Pattern)
	}
}

func writeAssociationWhenSignature(h hash.Hash64, when *objects.ModelAssociationWhen) {
	if when == nil {
		writeSignatureString(h, "when:nil")
		return
	}

	writeSignatureString(h, "when")
	writeSignatureBool(h, when.Enabled)
	writeConditionSignature(h, when.Condition)
}

func writeConditionSignature(h hash.Hash64, condition *objects.Condition) {
	if condition == nil {
		writeSignatureString(h, "condition:nil")
		return
	}

	writeSignatureString(h, string(condition.Type))
	writeSignatureString(h, condition.Logic)
	writeSignatureString(h, condition.Field)
	writeSignatureString(h, condition.Operator)
	writeSignatureString(h, fmt.Sprintf("%T:%v", condition.Value, condition.Value))
	writeSignatureInt(h, len(condition.Conditions))
	for i := range condition.Conditions {
		writeConditionSignature(h, &condition.Conditions[i])
	}
}

func writeExcludeSignature(h hash.Hash64, excludes []*objects.ExcludeAssociation) {
	writeSignatureInt(h, len(excludes))
	for _, exclude := range excludes {
		if exclude == nil {
			writeSignatureString(h, "<nil>")
			continue
		}

		writeSignatureString(h, exclude.ChannelNamePattern)
		writeSignatureIntSlice(h, exclude.ChannelIds)
		writeStringSliceSignature(h, exclude.ChannelTags)
	}
}

func writeStringSliceSignature(h hash.Hash64, values []string) {
	writeSignatureInt(h, len(values))
	for _, value := range values {
		writeSignatureString(h, value)
	}
}

func writeSignatureIntSlice(h hash.Hash64, values []int) {
	writeSignatureInt(h, len(values))
	for _, value := range values {
		writeSignatureInt(h, value)
	}
}

func writeSignatureString(h hash.Hash64, value string) {
	_, _ = io.WriteString(h, value)
	_, _ = h.Write([]byte{0})
}

func writeSignatureInt(h hash.Hash64, value int) {
	writeSignatureString(h, strconv.Itoa(value))
}

func writeSignatureBool(h hash.Hash64, value bool) {
	if value {
		writeSignatureString(h, "1")
		return
	}

	writeSignatureString(h, "0")
}

func effectiveAssociationSourceCounts(systemSettings *biz.SystemModelSettings, m *ent.Model) (developerCount int, modelCount int, developerInheritanceDisabled bool) {
	if m == nil {
		return 0, 0, false
	}

	if m.Settings != nil {
		modelCount = len(m.Settings.Associations)
		developerInheritanceDisabled = m.Settings.DisableDeveloperSettingsInheritance
	}

	if systemSettings == nil || m.Developer == "" {
		return developerCount, modelCount, developerInheritanceDisabled
	}

	for _, developerSettings := range systemSettings.DeveloperSettings {
		if developerSettings == nil || developerSettings.Developer != m.Developer {
			continue
		}

		return len(developerSettings.Associations), modelCount, developerInheritanceDisabled
	}

	return developerCount, modelCount, developerInheritanceDisabled
}

func aggregateChannelModelCandidates(resolvedCandidates []*resolvedAssociationCandidate) []*ChannelModelsCandidate {
	type candidateKey struct {
		channelID int
		priority  int
	}

	type channelModelKey struct {
		channelID   int
		actualModel string
	}

	candidates := make([]*ChannelModelsCandidate, 0, len(resolvedCandidates))
	candidateIndexByKey := make(map[candidateKey]int, len(resolvedCandidates))
	seenChannelModels := make(map[channelModelKey]struct{}, len(resolvedCandidates))

	for _, resolved := range resolvedCandidates {
		if resolved == nil || resolved.channel == nil {
			continue
		}

		key := candidateKey{channelID: resolved.channel.ID, priority: resolved.priority}

		modelsToAppend := make([]biz.ChannelModelEntry, 0, len(resolved.models))
		for _, entry := range resolved.models {
			modelKey := channelModelKey{
				channelID:   resolved.channel.ID,
				actualModel: entry.ActualModel,
			}
			if _, exists := seenChannelModels[modelKey]; exists {
				continue
			}

			seenChannelModels[modelKey] = struct{}{}

			modelsToAppend = append(modelsToAppend, entry)
		}

		if len(modelsToAppend) == 0 {
			continue
		}

		idx, ok := candidateIndexByKey[key]
		if !ok {
			candidates = append(candidates, &ChannelModelsCandidate{
				Channel:  resolved.channel,
				Priority: resolved.priority,
				Models:   []biz.ChannelModelEntry{},
			})
			idx = len(candidates) - 1
			candidateIndexByKey[key] = idx
		}

		candidates[idx].Models = append(candidates[idx].Models, modelsToAppend...)
	}

	return candidates
}

func modelCardOutputLimit(m *ent.Model) int64 {
	if m == nil || m.ModelCard == nil || m.ModelCard.Limit.Output <= 0 {
		return 0
	}

	return int64(m.ModelCard.Limit.Output)
}

// getLatestChannelUpdateTime returns the latest update time among all channels.
func (s *DefaultSelector) getLatestChannelUpdateTime(channels []*biz.Channel) time.Time {
	if len(channels) == 0 {
		return time.Time{}
	}

	latest := channels[0].UpdatedAt
	for _, ch := range channels[1:] {
		if ch.UpdatedAt.After(latest) {
			latest = ch.UpdatedAt
		}
	}

	return latest
}

// SelectedChannelsSelector is a decorator that filters candidates by allowed channel IDs.
type SelectedChannelsSelector struct {
	wrapped           CandidateSelector
	allowedChannelIDs []int
}

// WithSelectedChannelsSelector creates a selector that filters by allowed channel IDs.
// If allowedChannelIDs is nil or empty, all candidates from the wrapped selector are returned.
func WithSelectedChannelsSelector(wrapped CandidateSelector, allowedChannelIDs []int) *SelectedChannelsSelector {
	return &SelectedChannelsSelector{
		wrapped:           wrapped,
		allowedChannelIDs: allowedChannelIDs,
	}
}

func (s *SelectedChannelsSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	candidates, err := s.wrapped.Select(ctx, req)
	if err != nil {
		return nil, err
	}

	// If no allowed IDs specified, return all candidates
	if len(s.allowedChannelIDs) == 0 {
		return candidates, nil
	}

	// Build allowed set for O(1) lookup
	allowedSet := lo.SliceToMap(s.allowedChannelIDs, func(id int) (int, struct{}) {
		return id, struct{}{}
	})

	// Filter candidates by allowed channel IDs
	filtered := lo.Filter(candidates, func(c *ChannelModelsCandidate, _ int) bool {
		_, ok := allowedSet[c.Channel.ID]
		return ok
	})

	return filtered, nil
}

// LoadBalancedSelector is a decorator that sorts candidates using load balancing strategies.
type LoadBalancedSelector struct {
	wrapped                     CandidateSelector
	loadBalancer                *LoadBalancer
	loadBalancers               map[string]*LoadBalancer
	retryPolicy                 *biz.RetryPolicy
	previousChannelProvider     PreviousChannelProvider
	retainManualSwitchCandidate bool
	apiKey                      *ent.APIKey
	effectiveRoutingPolicy      *EffectiveRoutingPolicy
	quotaGate                   *QuotaRoutingGate
}

// WithManualSwitchCandidate retains one extra distinct-channel candidate for
// an explicit operator switch without changing automatic retry limits.
func (s *LoadBalancedSelector) WithManualSwitchCandidate() *LoadBalancedSelector {
	s.retainManualSwitchCandidate = true

	return s
}

// WithLoadBalancedSelector creates a selector that applies load balancing to sort candidates.
// The retry policy determines the trace sticky mode and how many candidates to keep.
func WithLoadBalancedSelector(wrapped CandidateSelector, loadBalancer *LoadBalancer, retryPolicy *biz.RetryPolicy) *LoadBalancedSelector {
	return &LoadBalancedSelector{
		wrapped:      wrapped,
		loadBalancer: loadBalancer,
		retryPolicy:  retryPolicy,
	}
}

// WithTraceStickyLoadBalancedSelector creates a load-balanced selector that
// can prioritize the last successful trace or thread channel before normal
// load balancing.
func WithTraceStickyLoadBalancedSelector(
	wrapped CandidateSelector,
	loadBalancer *LoadBalancer,
	retryPolicy *biz.RetryPolicy,
	previousChannelProvider PreviousChannelProvider,
) *LoadBalancedSelector {
	return &LoadBalancedSelector{
		wrapped:                 wrapped,
		loadBalancer:            loadBalancer,
		retryPolicy:             retryPolicy,
		previousChannelProvider: previousChannelProvider,
	}
}

// WithRoutingPolicyLoadBalancedSelector applies the effective request routing
// policy after the mapped model has been resolved.
func WithRoutingPolicyLoadBalancedSelector(
	wrapped CandidateSelector,
	loadBalancers map[string]*LoadBalancer,
	retryPolicy *biz.RetryPolicy,
	previousChannelProvider PreviousChannelProvider,
	apiKey *ent.APIKey,
	effectiveRoutingPolicy *EffectiveRoutingPolicy,
	quotaGate *QuotaRoutingGate,
) *LoadBalancedSelector {
	return &LoadBalancedSelector{
		wrapped:                 wrapped,
		loadBalancers:           loadBalancers,
		retryPolicy:             retryPolicy,
		previousChannelProvider: previousChannelProvider,
		apiKey:                  apiKey,
		effectiveRoutingPolicy:  effectiveRoutingPolicy,
		quotaGate:               quotaGate,
	}
}

func (s *LoadBalancedSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	return s.selectCandidates(ctx, req, false)
}

// SelectAll returns the effective policy ordering without applying the retry
// shortlist or tracking a selection. The caller tracks the first candidate
// that can actually serve its request.
func (s *LoadBalancedSelector) SelectAll(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	return s.selectCandidates(ctx, req, true)
}

func (s *LoadBalancedSelector) selectCandidates(ctx context.Context, req *llm.Request, selectAll bool) ([]*ChannelModelsCandidate, error) {
	candidates, err := s.wrapped.Select(ctx, req)
	if err != nil {
		return nil, err
	}

	retryPolicy := s.retryPolicy
	loadBalancer := s.loadBalancer
	traceStickyMode := retryPolicy.TraceStickyMode
	if s.effectiveRoutingPolicy != nil {
		var modelRoutingPolicy *ModelRoutingPolicy
		if len(candidates) > 0 && candidates[0] != nil {
			modelRoutingPolicy = candidates[0].ModelRoutingPolicy
		}

		resolvedPolicy := deriveRoutingPolicy(retryPolicy, s.apiKey, modelRoutingPolicy)
		var appliedStrategy string
		loadBalancer, appliedStrategy = resolveLoadBalancer(s.loadBalancers, resolvedPolicy.LoadBalancerStrategy)
		if appliedStrategy != resolvedPolicy.LoadBalancerStrategy {
			log.Warn(ctx, "configured load balancer strategy is unavailable, falling back",
				log.String("requested_strategy", resolvedPolicy.LoadBalancerStrategy),
				log.String("applied_strategy", appliedStrategy),
			)
			resolvedPolicy.LoadBalancerStrategy = appliedStrategy
		}
		*s.effectiveRoutingPolicy = resolvedPolicy
		traceStickyMode = resolvedPolicy.TraceStickyMode
	}

	requiredCount := 1
	if selectAll {
		requiredCount = len(candidates)
	} else if retryPolicy.Enabled {
		requiredCount = 1 + retryPolicy.MaxChannelRetries
	}

	stickyID, stickyOK := 0, false
	if traceStickyMode == biz.TraceStickyPreferPreviousChannel {
		stickyID, stickyOK = s.resolveStickyChannelID(ctx, req, candidates)
	}

	var quotaFallback []*ChannelModelsCandidate
	if s.quotaGate != nil {
		var lastResort []*ChannelModelsCandidate
		candidates, lastResort = s.quotaGate.Filter(ctx, candidates, req, stickyID)
		quotaFallback = quotaFallbackCandidates(lastResort, quotaFallbackLimit(retryPolicy))
	}

	// Prefer the parent only after quota admission, before load balancing trims
	// the candidate list to fit the retry budget.
	pinned, remaining := extractStickyCandidate(candidates, guardianReviewParentChannelID(ctx))
	if pinned == nil && stickyOK {
		pinned, remaining = s.pinStickyCandidate(candidates, stickyID)
		if pinned != nil {
			pinned.TraceSticky = true
		}
	}
	if pinned != nil {
		fallbackCount := max(requiredCount-1, 0)
		if s.retainManualSwitchCandidate {
			fallbackCount++
		}
		fallbackCandidates := s.sortCandidatesWithCursor(ctx, loadBalancer, remaining, req, fallbackCount, requiredCount, false, false)
		result := make([]*ChannelModelsCandidate, 0, 1+len(fallbackCandidates)+len(quotaFallback))
		result = append(result, pinned)
		result = append(result, fallbackCandidates...)
		result = append(result, quotaFallback...)

		if loadBalancer != nil && !selectAll {
			loadBalancer.TrackSelection(pinned)
		}

		return result, nil
	}

	if !selectAll && s.retainManualSwitchCandidate && candidatesContainDistinctChannels(candidates) {
		// Automatic retry limits remain enforced by the pipeline.
		requiredCount++
	}

	preferred := s.sortCandidatesWithCursor(ctx, loadBalancer, candidates, req, requiredCount, requiredCount, !selectAll, true)
	if len(quotaFallback) == 0 {
		return preferred, nil
	}

	result := make([]*ChannelModelsCandidate, 0, len(preferred)+len(quotaFallback))
	result = append(result, preferred...)
	result = append(result, quotaFallback...)

	return result, nil
}

func resolveLoadBalancer(loadBalancers map[string]*LoadBalancer, strategy string) (*LoadBalancer, string) {
	if loadBalancer := loadBalancers[strategy]; loadBalancer != nil {
		return loadBalancer, strategy
	}

	if loadBalancer := loadBalancers[biz.LoadBalancerStrategyAdaptive]; loadBalancer != nil {
		return loadBalancer, biz.LoadBalancerStrategyAdaptive
	}

	return nil, strategy
}

const (
	routingTierPreferredOrder = iota
	routingTierStandardOrder
	routingTierFallbackOrder
)

func candidateRoutingTierOrder(candidate *ChannelModelsCandidate) int {
	if candidate == nil || candidate.Channel == nil {
		return routingTierStandardOrder
	}

	switch candidate.Channel.Policies.EffectiveRoutingTier() {
	case objects.RoutingTierPreferred:
		return routingTierPreferredOrder
	case objects.RoutingTierFallback:
		return routingTierFallbackOrder
	default:
		return routingTierStandardOrder
	}
}

func highestRoutingTierCandidates(candidates []*ChannelModelsCandidate) []*ChannelModelsCandidate {
	if len(candidates) == 0 {
		return candidates
	}

	highestOrder := routingTierFallbackOrder
	for _, candidate := range candidates {
		highestOrder = min(highestOrder, candidateRoutingTierOrder(candidate))
	}

	return lo.Filter(candidates, func(candidate *ChannelModelsCandidate, _ int) bool {
		return candidateRoutingTierOrder(candidate) == highestOrder
	})
}

func candidatesContainDistinctChannels(candidates []*ChannelModelsCandidate) bool {
	firstChannelID := 0
	for _, candidate := range candidates {
		if candidate == nil || candidate.Channel == nil {
			continue
		}

		if firstChannelID == 0 {
			firstChannelID = candidate.Channel.ID
			continue
		}

		if candidate.Channel.ID != firstChannelID {
			return true
		}
	}

	return false
}

// resolveStickyChannelID selects the previous trace channel first, then the
// previous thread channel. When candidates are supplied, it preserves the
// old behavior of falling through to the thread when the trace channel is not
// among the candidates.
func (s *LoadBalancedSelector) resolveStickyChannelID(
	ctx context.Context,
	req *llm.Request,
	candidateSets ...[]*ChannelModelsCandidate,
) (int, bool) {
	if s.previousChannelProvider == nil {
		return 0, false
	}
	if len(candidateSets) > 0 && len(candidateSets[0]) == 0 {
		return 0, false
	}
	hasCandidate := func(channelID int) bool {
		if len(candidateSets) == 0 {
			return channelID != 0
		}
		for _, candidate := range candidateSets[0] {
			if candidate != nil && candidate.Channel != nil && candidate.Channel.ID == channelID {
				return true
			}
		}
		return false
	}

	if trace, ok := contexts.GetTrace(ctx); ok && trace != nil {
		channelID, err := s.previousChannelProvider.GetPreviousChannelID(ctx, trace.ID)
		if err != nil {
			log.Warn(ctx, "failed to get previous trace channel", log.Int("trace_id", trace.ID), log.Cause(err))
		} else if hasCandidate(channelID) {
			return channelID, true
		}
	}

	threadID := 0
	if thread, ok := contexts.GetThread(ctx); ok && thread != nil {
		threadID = thread.ID
	} else if trace, ok := contexts.GetTrace(ctx); ok && trace != nil {
		threadID = trace.ThreadID
	}

	if threadID == 0 {
		return 0, false
	}

	channelID, err := s.previousChannelProvider.GetPreviousChannelIDByThread(ctx, threadID)
	if err != nil {
		log.Warn(ctx, "failed to get previous thread channel", log.Int("thread_id", threadID), log.Cause(err))
		return 0, false
	}

	if !hasCandidate(channelID) {
		return 0, false
	}

	return channelID, true
}

func (s *LoadBalancedSelector) pinStickyCandidate(
	candidates []*ChannelModelsCandidate,
	channelID int,
) (*ChannelModelsCandidate, []*ChannelModelsCandidate) {
	if candidate, _ := extractStickyCandidate(highestRoutingTierCandidates(candidates), channelID); candidate == nil {
		return nil, candidates
	}
	return extractStickyCandidate(candidates, channelID)
}

// extractStickyCandidate returns the highest-priority candidate for channelID
// and removes every candidate for that channel from the fallback set. This
// prevents a sticky channel from receiving another retry budget through a
// duplicate association entry after its same-channel retries are exhausted.
func extractStickyCandidate(
	candidates []*ChannelModelsCandidate,
	channelID int,
) (*ChannelModelsCandidate, []*ChannelModelsCandidate) {
	if channelID == 0 {
		return nil, candidates
	}

	var stickyCandidate *ChannelModelsCandidate
	remainingCandidates := make([]*ChannelModelsCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate == nil || candidate.Channel == nil || candidate.Channel.ID != channelID {
			remainingCandidates = append(remainingCandidates, candidate)
			continue
		}

		if stickyCandidate == nil || candidate.Priority < stickyCandidate.Priority {
			stickyCandidate = candidate
		}
	}

	if stickyCandidate == nil {
		return nil, candidates
	}

	stickyClone := *stickyCandidate

	return &stickyClone, remainingCandidates
}

func (s *LoadBalancedSelector) sortCandidates(
	ctx context.Context,
	loadBalancer *LoadBalancer,
	candidates []*ChannelModelsCandidate,
	req *llm.Request,
	requiredCount int,
	// sortTopK stays the retry-policy size even when fewer candidates are
	// required: the partial sort orders tied scores differently for each k.
	sortTopK int,
	trackSelection bool,
) []*ChannelModelsCandidate {
	return s.sortCandidatesWithCursor(ctx, loadBalancer, candidates, req, requiredCount, sortTopK, trackSelection, trackSelection)
}

func (s *LoadBalancedSelector) sortCandidatesWithCursor(
	ctx context.Context,
	loadBalancer *LoadBalancer,
	candidates []*ChannelModelsCandidate,
	req *llm.Request,
	requiredCount int,
	// sortTopK stays the retry-policy size even when fewer candidates are
	// required: the partial sort orders tied scores differently for each k.
	sortTopK int,
	trackSelection bool,
	advanceCursor bool,
) []*ChannelModelsCandidate {
	if requiredCount <= 0 {
		return nil
	}

	if len(candidates) <= 1 {
		if loadBalancer != nil && len(candidates) == 1 {
			if trackSelection {
				loadBalancer.TrackModelSelection(req.Model, candidates[0])
			} else if advanceCursor {
				loadBalancer.advanceRoundRobinCursor(req.Model, candidates[0])
			}
		}
		return candidates
	}

	// Route tier is the outer ordering boundary. Association priority and the
	// configured load-balancing strategy continue to apply within each tier.
	type candidateGroupKey struct {
		routingTierOrder int
		priority         int
	}

	priorityGroups := make(map[candidateGroupKey][]*ChannelModelsCandidate)
	for _, c := range candidates {
		key := candidateGroupKey{
			routingTierOrder: candidateRoutingTierOrder(c),
			priority:         c.Priority,
		}
		priorityGroups[key] = append(priorityGroups[key], c)
	}

	// Preferred, standard, and fallback tiers are considered in that order;
	// lower association priority values remain higher priority within a tier.
	priorities := lo.Keys(priorityGroups)
	slices.SortFunc(priorities, func(a, b candidateGroupKey) int {
		if a.routingTierOrder != b.routingTierOrder {
			return a.routingTierOrder - b.routingTierOrder
		}
		return a.priority - b.priority
	})

	// For each priority group, apply load balancing to sort candidates within the group.
	// If multiple physical channels exist, retain enough entries to expose at least
	// one distinct manual-switch target even when association entries share a channel.
	var result []*ChannelModelsCandidate
	mustIncludeDistinctChannel := s.retainManualSwitchCandidate && candidatesContainDistinctChannels(candidates)

groups:
	for _, groupKey := range priorities {
		group := priorityGroups[groupKey]

		// Apply load balancing to sort candidates within this priority group.
		useStream := req.Stream != nil && *req.Stream
		// Defer selection tracking until every tier has been assembled. Tracking
		// each group here would incorrectly count standard and fallback channels
		// that were only added to the retry plan and never selected.
		var sortedCandidates []*ChannelModelsCandidate
		if s.retainManualSwitchCandidate {
			limit := max(requiredCount-len(result), 1)
			if mustIncludeDistinctChannel && !candidatesContainDistinctChannels(result) {
				limit = max(limit, 2)
			}
			if loadBalancer == nil {
				sortedCandidates = group
			} else {
				sortedCandidates = loadBalancer.sortForGroup(ctx, group, req.Model, useStream, limit, advanceCursor && len(result) == 0)
			}
		} else if loadBalancer == nil {
			sortedCandidates = group
		} else {
			sortedCandidates = loadBalancer.sortForGroup(ctx, group, req.Model, useStream, sortTopK, advanceCursor && len(result) == 0)
		}

		for _, candidate := range sortedCandidates {
			result = append(result, candidate)
			if len(result) >= requiredCount &&
				(!mustIncludeDistinctChannel || candidatesContainDistinctChannels(result)) {
				break groups
			}
		}
	}

	// Priority groups are sorted independently, but only the first candidate in
	// the final result is selected for the initial attempt. Track it once after
	// assembling the result so fallback groups are not counted prematurely.
	if trackSelection && loadBalancer != nil && len(result) > 0 {
		loadBalancer.TrackSelection(result[0])
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "Load balanced candidates for model",
			log.String("model", req.Model),
			log.Int("total_candidates", len(candidates)),
			log.Int("sorted_candidates", len(result)),
			log.Int("required_count", requiredCount))
	}

	return result
}

// quotaFallbackLimit bounds how many last-resort candidates a request may
// append. Channel switching stops at MaxChannelRetries, so candidates beyond
// that budget could never be reached; disabled retries append nothing.
func quotaFallbackLimit(policy *biz.RetryPolicy) int {
	if policy == nil || !policy.Enabled || policy.MaxChannelRetries <= 0 {
		return 0
	}

	return policy.MaxChannelRetries
}

// quotaFallbackCandidates returns the pressured candidates that the quota gate
// kept out of the preferred list, appended after every preferred candidate so
// only a request that exhausted them can reach these channels. The routing
// priority order is preserved and each channel appears once, so the limited
// retry budget is not spent on duplicate candidates of the same channel.
func quotaFallbackCandidates(candidates []*ChannelModelsCandidate, limit int) []*ChannelModelsCandidate {
	if len(candidates) == 0 || limit <= 0 {
		return nil
	}

	ordered := orderCandidatesByPriority(candidates)
	fallback := make([]*ChannelModelsCandidate, 0, min(len(ordered), limit))
	seenChannels := make(map[int]struct{}, len(ordered))

	for _, candidate := range ordered {
		if len(fallback) >= limit {
			break
		}

		if _, ok := seenChannels[candidate.Channel.ID]; ok {
			continue
		}

		seenChannels[candidate.Channel.ID] = struct{}{}
		fallback = append(fallback, candidate)
	}

	return fallback
}

// orderCandidatesByPriority sorts candidates by routing priority (lower value
// first) and preserves the original order inside a priority group.
func orderCandidatesByPriority(candidates []*ChannelModelsCandidate) []*ChannelModelsCandidate {
	groups := make(map[int][]*ChannelModelsCandidate, len(candidates))
	for _, candidate := range candidates {
		if candidate == nil {
			continue
		}

		groups[candidate.Priority] = append(groups[candidate.Priority], candidate)
	}

	priorities := lo.Keys(groups)
	slices.Sort(priorities)

	ordered := make([]*ChannelModelsCandidate, 0, len(candidates))
	for _, priority := range priorities {
		ordered = append(ordered, groups[priority]...)
	}

	return ordered
}

// TagsFilterSelector is a decorator that filters candidates by allowed channel tags.
type TagsFilterSelector struct {
	wrapped   CandidateSelector
	tags      []string
	matchMode objects.ChannelTagsMatchMode
}

// WithChannelTagsFilterSelector creates a selector that filters by tags and match mode.
// If tags is empty, all candidates from the wrapped selector are returned.
func WithChannelTagsFilterSelector(wrapped CandidateSelector, tags []string, matchMode objects.ChannelTagsMatchMode) *TagsFilterSelector {
	return &TagsFilterSelector{
		wrapped:   wrapped,
		tags:      tags,
		matchMode: matchMode,
	}
}

func (s *TagsFilterSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	candidates, err := s.wrapped.Select(ctx, req)
	if err != nil {
		return nil, err
	}

	if len(s.tags) == 0 {
		return candidates, nil
	}

	candidates = lo.Filter(candidates, func(c *ChannelModelsCandidate, _ int) bool {
		return matchChannelTagsFilter(s.tags, s.matchMode, c.Channel.Tags)
	})

	return candidates, nil
}

func matchChannelTagsFilter(allowedTags []string, matchMode objects.ChannelTagsMatchMode, channelTags []string) bool {
	return objects.MatchChannelTags(allowedTags, matchMode, channelTags)
}

// SpecifiedChannelSelector allows selecting specific channels (including disabled ones) for testing.
type SpecifiedChannelSelector struct {
	ChannelService *biz.ChannelService
	ChannelID      objects.GUID
	// SelectedAPIKey, if non-empty, forces the outbound to use this specific API key.
	// Used by the channel key test flow to test a single key.
	SelectedAPIKey string
}

func NewSpecifiedChannelSelector(channelService *biz.ChannelService, channelID objects.GUID) *SpecifiedChannelSelector {
	return &SpecifiedChannelSelector{
		ChannelService: channelService,
		ChannelID:      channelID,
	}
}

func (s *SpecifiedChannelSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	var channel *biz.Channel
	var err error
	if s.SelectedAPIKey != "" {
		channel, err = s.ChannelService.GetChannelWithKey(ctx, s.ChannelID.ID, s.SelectedAPIKey)
	} else {
		channel, err = s.ChannelService.GetChannel(ctx, s.ChannelID.ID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get channel for test: %w", err)
	}

	entries := channel.GetModelEntries()

	entry, ok := entries[req.Model]
	if !ok {
		entry, ok = channel.GetDirectModelEntries()[req.Model]
	}
	if !ok {
		return nil, fmt.Errorf("model %s not supported in channel %s", req.Model, channel.Name)
	}

	if !allowsChannelModelForRequest(channel, entry, req.RequestType) {
		return nil, nil
	}

	endpoints, forced := applyForcedAPIFormatsForRequest(ctx, channel, []biz.ChannelModelEntry{entry}, req.Model, req.RequestType, channel.ResolveEndpoints())
	apiFormat := selectEndpointAPIFormat(ctx, channel, endpoints, req, forced, entry.ActualModel)
	if requiresExplicitEndpoint(req.RequestType) && apiFormat == "" {
		return []*ChannelModelsCandidate{}, nil
	}

	candidate := &ChannelModelsCandidate{
		Channel:   channel,
		Priority:  0,
		Models:    []biz.ChannelModelEntry{entry},
		APIFormat: apiFormat,
	}

	return []*ChannelModelsCandidate{candidate}, nil
}

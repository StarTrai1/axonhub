package provider_quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/oauth"
	"github.com/looplj/axonhub/llm/transformer/openai/codex"
)

// CodexUsageResponse matches ChatGPT backend API response.
type CodexUsageResponse struct {
	PlanType             string                     `json:"plan_type,omitempty"`
	RateLimit            *CodeRateLimitInfo         `json:"rate_limit,omitempty"`
	CodeReviewRateLimit  *CodeRateLimitInfo         `json:"code_review_rate_limit,omitempty"`
	Credits              json.RawMessage            `json:"credits,omitempty"`
	AdditionalRateLimits []CodexAdditionalRateLimit `json:"additional_rate_limits,omitempty"`
}

type CodexAdditionalRateLimit struct {
	LimitName       string             `json:"limit_name,omitempty"`
	MeteredFeature  string             `json:"metered_feature,omitempty"`
	NormalModelSlug string             `json:"normal_model_slug,omitempty"`
	RateLimit       *CodeRateLimitInfo `json:"rate_limit,omitempty"`
}

type CodeRateLimitInfo struct {
	Allowed         *bool            `json:"allowed,omitempty"`
	LimitReached    *bool            `json:"limit_reached,omitempty"`
	PrimaryWindow   *CodeUsageWindow `json:"primary_window,omitempty"`
	SecondaryWindow *CodeUsageWindow `json:"secondary_window,omitempty"`
}

type CodeUsageWindow struct {
	UsedPercent        *float64 `json:"used_percent,omitempty"`
	ResetAt            *int64   `json:"reset_at,omitempty"`
	ResetAfterSeconds  *int     `json:"reset_after_seconds,omitempty"`
	LimitWindowSeconds *int     `json:"limit_window_seconds,omitempty"`
}

type CodexResetCredit struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	ResetType   string `json:"reset_type,omitempty"`
	GrantedAt   string `json:"granted_at,omitempty"`
	ExpiresAt   string `json:"expires_at,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

type CodexResetCreditsResponse struct {
	Credits        []CodexResetCredit `json:"credits"`
	AvailableCount *int               `json:"available_count"`
}

type CodexResetConsumeResponse struct {
	Code         string           `json:"code"`
	WindowsReset int              `json:"windows_reset"`
	Credit       CodexResetCredit `json:"credit"`
}

type CodexQuotaChecker struct {
	httpClient *httpclient.HttpClient
}

const codexResetStatusAvailable = "available"

var _ Resetter = (*CodexQuotaChecker)(nil)

func NewCodexQuotaChecker(httpClient *httpclient.HttpClient) *CodexQuotaChecker {
	return &CodexQuotaChecker{
		httpClient: httpClient,
	}
}

func (c *CodexQuotaChecker) Reset(ctx context.Context, ch *ent.Channel, resetID string) error {
	resets, err := c.ListResets(ctx, ch)
	if err != nil {
		return err
	}

	if len(resets.Resets) == 0 {
		return fmt.Errorf("no available codex reset credit")
	}

	selected := resets.Resets[0]
	if resetID != "" {
		found := false
		for _, reset := range resets.Resets {
			if reset.ID == resetID {
				selected = reset
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("codex reset credit %q is not available", resetID)
		}
	}

	result, err := c.consumeResetCredit(ctx, ch, selected.ID)
	if err != nil {
		return err
	}
	if !strings.EqualFold(result.Code, "reset") {
		return fmt.Errorf("codex reset credit was not consumed: %s", result.Code)
	}

	return nil
}

func (c *CodexQuotaChecker) ListResets(ctx context.Context, ch *ent.Channel) (ResetList, error) {
	response, err := c.listResetCredits(ctx, ch)
	if err != nil {
		return ResetList{Supported: true}, err
	}

	resets := make([]Reset, 0, len(response.Credits))
	for _, credit := range response.Credits {
		if !isAvailableResetCredit(credit, time.Now()) {
			continue
		}

		resets = append(resets, Reset{
			ID:          credit.ID,
			Status:      credit.Status,
			Type:        credit.ResetType,
			GrantedAt:   parseCodexResetTime(credit.GrantedAt),
			ExpiresAt:   parseCodexResetTime(credit.ExpiresAt),
			Title:       credit.Title,
			Description: credit.Description,
		})
	}
	// The first available credit is the default for an untargeted reset.
	// Keep the provider's order for ties and credits without an expiry.
	slices.SortStableFunc(resets, func(a, b Reset) int {
		switch {
		case a.ExpiresAt == nil && b.ExpiresAt == nil:
			return 0
		case a.ExpiresAt == nil:
			return 1
		case b.ExpiresAt == nil:
			return -1
		default:
			return a.ExpiresAt.Compare(*b.ExpiresAt)
		}
	})
	availableCount := len(resets)
	if response.AvailableCount != nil && *response.AvailableCount > availableCount {
		availableCount = *response.AvailableCount
	}

	return ResetList{
		Supported:      true,
		AvailableCount: availableCount,
		Resets:         resets,
	}, nil
}

func (c *CodexQuotaChecker) listResetCredits(ctx context.Context, ch *ent.Channel) (*CodexResetCreditsResponse, error) {
	accessToken, accountID, err := c.extractCodexCredentials(ch)
	if err != nil {
		return nil, err
	}

	httpRequest := httpclient.NewRequestBuilder().
		WithMethod("GET").
		WithURL("https://chatgpt.com/backend-api/wham/rate-limit-reset-credits").
		WithBearerToken(accessToken).
		WithHeader("ChatGPT-Account-Id", accountID).
		WithHeader("Content-Type", "application/json").
		Build()

	hc := c.httpClient
	if ch.Settings != nil && ch.Settings.Proxy != nil {
		hc = c.httpClient.WithProxy(ch.Settings.Proxy)
	}

	resp, err := hc.Do(ctx, httpRequest)
	if err != nil {
		return nil, fmt.Errorf("list codex reset credits failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list codex reset credits failed with status %d", resp.StatusCode)
	}

	var result CodexResetCreditsResponse
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("failed to parse codex reset credits response: %w", err)
	}

	return &result, nil
}

func parseCodexResetTime(value string) *time.Time {
	if value == "" {
		return nil
	}

	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil
	}

	return &parsed
}

func (c *CodexQuotaChecker) consumeResetCredit(ctx context.Context, ch *ent.Channel, creditID string) (*CodexResetConsumeResponse, error) {
	accessToken, accountID, err := c.extractCodexCredentials(ch)
	if err != nil {
		return nil, err
	}

	httpRequest := httpclient.NewRequestBuilder().
		WithMethod("POST").
		WithURL("https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume").
		WithBearerToken(accessToken).
		WithHeader("ChatGPT-Account-Id", accountID).
		WithHeader("Content-Type", "application/json").
		WithBody(map[string]string{
			"credit_id":         creditID,
			"redeem_request_id": uuid.NewString(),
		}).
		Build()

	hc := c.httpClient
	if ch.Settings != nil && ch.Settings.Proxy != nil {
		hc = c.httpClient.WithProxy(ch.Settings.Proxy)
	}

	resp, err := hc.Do(ctx, httpRequest)
	if err != nil {
		return nil, fmt.Errorf("consume codex reset credit failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("consume codex reset credit failed with status %d", resp.StatusCode)
	}

	var result CodexResetConsumeResponse
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("failed to parse codex reset consume response: %w", err)
	}

	return &result, nil
}

func (c *CodexQuotaChecker) extractCodexCredentials(ch *ent.Channel) (string, string, error) {
	if ch.Credentials.OAuth == nil && strings.TrimSpace(ch.Credentials.APIKey) == "" {
		return "", "", fmt.Errorf("channel has no credentials")
	}

	var accessToken string
	if ch.Credentials.OAuth != nil {
		accessToken = ch.Credentials.OAuth.AccessToken
	} else if strings.TrimSpace(ch.Credentials.APIKey) != "" {
		creds, err := oauth.ParseCredentialsJSON(ch.Credentials.APIKey)
		if err != nil {
			return "", "", fmt.Errorf("failed to parse OAuth credentials: %w", err)
		}
		accessToken = creds.AccessToken
	}

	if accessToken == "" {
		return "", "", fmt.Errorf("OAuth missing access_token")
	}

	accountID := codex.ExtractChatGPTAccountIDFromJWT(accessToken)
	if accountID == "" {
		return "", "", fmt.Errorf("failed to extract ChatGPT account id from access token")
	}

	return accessToken, accountID, nil
}

func (c *CodexQuotaChecker) CheckQuota(ctx context.Context, ch *ent.Channel) (QuotaData, error) {
	accessToken, accountID, err := c.extractCodexCredentials(ch)
	if err != nil {
		return QuotaData{}, err
	}

	httpRequest := httpclient.NewRequestBuilder().
		WithMethod("GET").
		WithURL("https://chatgpt.com/backend-api/wham/usage").
		WithBearerToken(accessToken).
		WithHeader("ChatGPT-Account-Id", accountID).
		WithHeader("Content-Type", "application/json").
		Build()

	// Use proxy-configured HTTP client if available
	hc := c.httpClient
	if ch.Settings != nil && ch.Settings.Proxy != nil {
		hc = c.httpClient.WithProxy(ch.Settings.Proxy)
	}

	resp, err := hc.Do(ctx, httpRequest)
	if err != nil {
		// The usage endpoint is OAuth-backed: a 401 means the stored credential
		// can no longer produce a trustworthy quota answer, not that this poll
		// failed transiently. Other statuses keep their ordinary check error so
		// the existing retry/keep semantics stay unchanged.
		if upstream, ok := errors.AsType[*httpclient.Error](err); ok && upstream.StatusCode == http.StatusUnauthorized {
			return QuotaData{}, errors.Join(ErrInvalidCredentials, &httpclient.Error{StatusCode: upstream.StatusCode})
		}

		return QuotaData{}, fmt.Errorf("quota request failed: %w", err)
	}

	return c.parseResponse(resp.Body)
}

func isAvailableResetCredit(credit CodexResetCredit, now time.Time) bool {
	if !strings.EqualFold(strings.TrimSpace(credit.Status), codexResetStatusAvailable) {
		return false
	}
	if resetType := strings.TrimSpace(credit.ResetType); resetType != "" && !strings.EqualFold(resetType, "codex_rate_limits") {
		return false
	}
	if strings.TrimSpace(credit.ExpiresAt) == "" {
		return true
	}

	expiresAt, err := time.Parse(time.RFC3339, strings.TrimSpace(credit.ExpiresAt))
	return err == nil && expiresAt.After(now)
}

func (c *CodexQuotaChecker) parseResponse(body []byte) (QuotaData, error) {
	var response CodexUsageResponse

	if err := json.Unmarshal(body, &response); err != nil {
		return QuotaData{}, fmt.Errorf("failed to parse codex usage response: %w", err)
	}

	// Convert to raw data map
	rawData := map[string]any{
		"plan_type": response.PlanType,
	}

	if response.RateLimit != nil {
		rawData["rate_limit"] = convertRateLimitToMap(response.RateLimit)
	}

	if response.CodeReviewRateLimit != nil {
		rawData["code_review_rate_limit"] = convertRateLimitToMap(response.CodeReviewRateLimit)
	}

	if len(response.AdditionalRateLimits) > 0 {
		additionalRateLimits := make([]map[string]any, 0, len(response.AdditionalRateLimits))
		for _, additional := range response.AdditionalRateLimits {
			entry := map[string]any{
				"limit_name":      additional.LimitName,
				"metered_feature": additional.MeteredFeature,
			}
			if additional.NormalModelSlug != "" {
				entry["normal_model_slug"] = additional.NormalModelSlug
			}
			if additional.RateLimit != nil {
				entry["rate_limit"] = convertRateLimitToMap(additional.RateLimit)
			}
			additionalRateLimits = append(additionalRateLimits, entry)
		}
		rawData["additional_rate_limits"] = additionalRateLimits
	}

	// Extra credits are display-only. They are neither routing limits nor quota resets.
	if credits := parseCodexCredits(response.Credits); credits != nil {
		rawData["credits"] = credits
	}

	now := time.Now()
	limits := make([]QuotaLimitStatus, 0, 2)
	if response.RateLimit != nil {
		rateLimitExhausted := codexRateLimitExhausted(response.RateLimit)
		windows := []struct {
			name  string
			value *CodeUsageWindow
		}{
			{name: QuotaWindowPrimary, value: response.RateLimit.PrimaryWindow},
			{name: QuotaWindowSecondary, value: response.RateLimit.SecondaryWindow},
		}

		for _, candidate := range windows {
			limit, ok := buildCodexQuotaLimit(candidate.name, candidate.value, rateLimitExhausted, now)
			if ok {
				limits = append(limits, limit)
			}
		}
	}

	normalizedStatus := codexAggregateStatus(response.RateLimit, limits)
	nextResetAt := codexEarliestFutureReset(limits, now)

	return NormalizeQuotaData(QuotaData{
		Status:       normalizedStatus,
		ProviderType: "codex",
		RawData:      rawData,
		NextResetAt:  nextResetAt,
		Ready:        IsReadyStatus(normalizedStatus),
		Limits:       limits,
	}), nil
}

// Decode optional fields independently so malformed credit data cannot fail a quota check.
func parseCodexCredits(raw json.RawMessage) map[string]any {
	var fields map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil
	}

	credits := make(map[string]any)
	for _, key := range []string{"has_credits", "unlimited"} {
		var flag *bool
		if json.Unmarshal(fields[key], &flag) == nil && flag != nil {
			credits[key] = *flag
		}
	}

	// Both quoted and numeric decimals must survive the JSON round trip without rounding.
	var balance json.Number
	if json.Unmarshal(fields["balance"], &balance) == nil && balance != "" {
		credits["balance"] = balance.String()
	}

	return credits
}

func codexRateLimitExhausted(rateLimit *CodeRateLimitInfo) bool {
	return rateLimit.LimitReached != nil && *rateLimit.LimitReached ||
		(rateLimit.Allowed != nil && !*rateLimit.Allowed)
}

func buildCodexQuotaLimit(name string, window *CodeUsageWindow, rateLimitExhausted bool, now time.Time) (QuotaLimitStatus, bool) {
	if window == nil {
		return QuotaLimitStatus{}, false
	}

	duration, ok := codexWindowDuration(window.LimitWindowSeconds)
	if !ok || window.UsedPercent != nil && (math.IsNaN(*window.UsedPercent) || math.IsInf(*window.UsedPercent, 0) || *window.UsedPercent < 0) {
		return QuotaLimitStatus{}, false
	}

	usageRatio := 0.0
	status := "unknown"
	if window.UsedPercent != nil {
		status = "available"
		usageRatio = min(*window.UsedPercent/100, 1)
		if usageRatio >= 1 {
			status = "exhausted"
		} else if usageRatio >= WarningThresholdRatio {
			status = "warning"
		}
	}

	// Account-level exhaustion can be caused by just one window. Preserve each
	// measured percentage; use the account flag only when usage was omitted.
	if rateLimitExhausted && window.UsedPercent == nil {
		status = "exhausted"
		usageRatio = 1
	}

	resetAt := codexWindowResetAt(window, now)
	label := NormalizeQuotaWindowLabel(duration)
	if label == "" {
		label = name
	}

	return NewTokenLimitStatus(status, usageRatio, resetAt).WithWindow(label, duration), true
}

func codexWindowDuration(seconds *int) (time.Duration, bool) {
	if seconds == nil {
		return 0, true
	}

	const maxDurationSeconds = int64(1<<63-1) / int64(time.Second)
	if *seconds <= 0 || int64(*seconds) > maxDurationSeconds {
		return 0, false
	}

	return time.Duration(*seconds) * time.Second, true
}

func codexWindowResetAt(window *CodeUsageWindow, now time.Time) *time.Time {
	if window.ResetAt != nil && *window.ResetAt > 0 {
		resetAt := time.Unix(*window.ResetAt, 0)
		return &resetAt
	}

	if resetAfter, ok := codexWindowDuration(window.ResetAfterSeconds); ok && resetAfter > 0 {
		resetAt := now.Add(resetAfter)
		return &resetAt
	}

	return nil
}

func codexAggregateStatus(rateLimit *CodeRateLimitInfo, limits []QuotaLimitStatus) string {
	status := "unknown"
	if rateLimit != nil && rateLimit.Allowed != nil && *rateLimit.Allowed {
		status = "available"
	}
	if rateLimit != nil && codexRateLimitExhausted(rateLimit) {
		status = "exhausted"
	}

	for _, limit := range limits {
		if codexStatusRank(limit.Status) > codexStatusRank(status) {
			status = limit.Status
		}
	}

	return status
}

func codexStatusRank(status string) int {
	switch status {
	case "exhausted":
		return 3
	case "warning":
		return 2
	case "available":
		return 1
	default:
		return 0
	}
}

func codexEarliestFutureReset(limits []QuotaLimitStatus, now time.Time) *time.Time {
	var earliest *time.Time
	for _, limit := range limits {
		if limit.NextResetAt == nil || !limit.NextResetAt.After(now) {
			continue
		}
		if earliest == nil || limit.NextResetAt.Before(*earliest) {
			resetAt := *limit.NextResetAt
			earliest = &resetAt
		}
	}

	return earliest
}

func (c *CodexQuotaChecker) SupportsChannel(ch *ent.Channel) bool {
	return ch.Type == channel.TypeCodex
}

func convertRateLimitToMap(rateLimit *CodeRateLimitInfo) map[string]any {
	result := make(map[string]any)

	if rateLimit.Allowed != nil {
		result["allowed"] = *rateLimit.Allowed
	}

	if rateLimit.LimitReached != nil {
		result["limit_reached"] = *rateLimit.LimitReached
	}

	if rateLimit.PrimaryWindow != nil {
		result["primary_window"] = convertWindowToMap(rateLimit.PrimaryWindow)
	}

	if rateLimit.SecondaryWindow != nil {
		result["secondary_window"] = convertWindowToMap(rateLimit.SecondaryWindow)
	}

	return result
}

func convertWindowToMap(window *CodeUsageWindow) map[string]any {
	result := make(map[string]any)
	if window.UsedPercent != nil {
		result["used_percent"] = *window.UsedPercent
	}

	if window.ResetAt != nil {
		result["reset_at"] = *window.ResetAt
	}

	if window.ResetAfterSeconds != nil {
		result["reset_after_seconds"] = *window.ResetAfterSeconds
	}

	if window.LimitWindowSeconds != nil {
		result["limit_window_seconds"] = *window.LimitWindowSeconds
	}

	return result
}

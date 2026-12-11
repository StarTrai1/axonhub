package codex

import (
	"context"
	"strings"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// Explicit request tiers and model aliases take precedence over the channel's
// default speed. Relays with both aliases select the matching exact model;
// providers without aliases receive the native service_tier parameter.
func (t *OutboundTransformer) resolveSpeed(model string, serviceTier *string) (string, *string) {
	base, aliasTier, alias := SpeedModel(model)
	if !alias && t.speedModels[model] {
		base, aliasTier, alias = relaySpeedModel(model)
	}
	if t.preserveSpeedModel && alias && t.defaultServiceTier == "" && (serviceTier == nil || strings.TrimSpace(*serviceTier) == "") {
		return model, serviceTier
	}
	tier := ""
	if serviceTier != nil {
		tier = strings.TrimSpace(*serviceTier)
	}
	if alias && tier == "" {
		if t.speedModels[model] {
			return model, nil
		}
		tier = aliasTier
	}
	if alias {
		model = base
	}
	if tier == "" {
		tier = t.defaultServiceTier
	}
	if tier == "" {
		return model, serviceTier
	}
	tier = shared.GPT6ServiceTier(model, tier)
	if tier == "fast" {
		tier = "priority"
	}
	suffix := ""
	if tier == "priority" {
		suffix = "-fast"
	}
	if tier == "ultrafast" {
		suffix = "-ultrafast"
	}
	if suffix != "" && t.speedModels[model+suffix] {
		return model + suffix, nil
	}
	return model, lo.ToPtr(tier)
}

// relaySpeedModel is only used for model names explicitly configured on a
// relay channel. It must not infer aliases for unlisted or official models.
func relaySpeedModel(model string) (base, tier string, ok bool) {
	if base, ok := strings.CutSuffix(model, "-ultrafast"); ok && base != "" {
		return base, "ultrafast", true
	}
	if base, ok := strings.CutSuffix(model, "-fast"); ok && base != "" {
		return base, "priority", true
	}
	return "", "", false
}

func responsesCompatibilityModel(model string) string {
	if base, ok := fastModelBase(model); ok && shared.UsesGPT62Contract(base) {
		return base
	}
	return model
}

func (t *OutboundTransformer) transformResponsesRequest(ctx context.Context, request *llm.Request, compatibilityModel string) (*httpclient.Request, error) {
	if compatibilityModel == request.Model {
		return t.responsesOutbound.TransformRequest(ctx, request)
	}
	normalized := *request
	normalized.Model = compatibilityModel
	wire, err := t.responsesOutbound.TransformRequest(ctx, &normalized)
	if err != nil {
		return nil, err
	}
	wire.Body, err = sjson.SetBytes(wire.Body, "model", request.Model)
	if err != nil {
		return nil, err
	}
	return wire, nil
}

// normalizeFastModelRequest runs after body pass-through and overrides. These
// fields resolve to an exact configured relay alias or a native service tier.
// Patch only those fields so native Responses extensions survive.
func (t *OutboundTransformer) normalizeFastModelRequest(request *httpclient.Request) *httpclient.Request {
	if t == nil || request == nil {
		return request
	}
	if !gjson.ValidBytes(request.Body) {
		return request
	}
	model := gjson.GetBytes(request.Body, "model").String()
	if model == "" {
		return request
	}
	oldTier := gjson.GetBytes(request.Body, "service_tier").String()
	baseModel, resolvedTier := t.resolveSpeed(model, lo.ToPtr(oldTier))
	tier := ""
	if resolvedTier != nil {
		tier = *resolvedTier
	}
	if baseModel == model && tier == oldTier {
		return request
	}

	body, err := sjson.SetBytes(request.Body, "model", baseModel)
	if err != nil {
		return request
	}
	if tier == "" {
		body, err = sjson.DeleteBytes(body, "service_tier")
	} else {
		body, err = sjson.SetBytes(body, "service_tier", tier)
	}
	if err != nil {
		return request
	}

	cloned := *request
	cloned.Body = body
	if len(request.JSONBody) > 0 {
		cloned.JSONBody = body
	}
	if t.isOfficialCodex() {
		cloned.Headers = request.Headers.Clone()
		if cloned.Headers == nil {
			cloned.Headers = make(map[string][]string)
		}
		cloned.Headers.Set(RoutingHintHeader, "model="+baseModel+";tier="+tier)
	}

	return &cloned
}

package shared

import (
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
)

// IsGPT6Model matches known models without guessing from a provider prefix.
func IsGPT6Model(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "gpt-6-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-luna":
		return true
	default:
		return UsesGPT62Contract(model)
	}
}

func IsGPT62Model(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "gpt-6.2-astra", "gpt-6.2-sol":
		return true
	default:
		return false
	}
}

// IsGPT63Astra recognizes dated snapshots without rewriting the requested ID.
func IsGPT63Astra(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "gpt-6.3-astra" || model == "gpt-6.3-astra-fast" {
		return true
	}
	date, ok := strings.CutPrefix(model, "gpt-6.3-astra-")
	if !ok || len(date) != len(time.DateOnly) {
		return false
	}
	_, err := time.Parse(time.DateOnly, date)
	return err == nil
}

// UsesGPT62Contract identifies the models sharing the 6.2 prefix, tool and cache rules.
func UsesGPT62Contract(model string) bool {
	return IsGPT62Model(model) || IsGPT63Astra(model)
}

// GPT6ServiceTier preserves an explicit speed selection on migration to Astra 6.3.
func GPT6ServiceTier(model, tier string) string {
	if tier == "ultrafast" && IsGPT63Astra(model) {
		return "fast"
	}
	return tier
}

// GPT6ResponsesRequirement describes the native data a Chat-only route would lose.
func GPT6ResponsesRequirement(model string, request *llm.Request) string {
	if GPT6ToolsRequireResponses(model, request) {
		return "tool calls require a Responses endpoint"
	}
	if request == nil || !IsGPT63Astra(model) {
		return ""
	}
	for _, message := range request.Messages {
		for _, part := range message.Content.MultipleContent {
			if part.Type == "input_audio" || part.Type == "input_video_reference" {
				return "audio and video references require a Responses endpoint"
			}
		}
	}
	if ext := request.ProviderExtensions; ext != nil && ext.OpenAIResponses != nil {
		if r := ext.OpenAIResponses.Request; r != nil && gjson.GetBytes(r.ReasoningExperimental, "persistent").IsObject() {
			return "persistent reasoning requires a Responses endpoint"
		}
	}
	return ""
}

func NormalizeGPT6Effort(model, effort string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if effort == llm.ReasoningEffortMinimal ||
		(effort == llm.ReasoningEffortNone && (model == "gpt-6-astra" || model == "gpt-6.1-sol" || UsesGPT62Contract(model))) {
		return llm.ReasoningEffortLow
	}
	return effort
}

func GPT6ToolsRequireResponses(model string, request *llm.Request) bool {
	modern := UsesGPT62Contract(model)
	if request == nil || (!modern && model != "gpt-6.1-sol" && model != "gpt-6.1-terra") {
		return false
	}
	if len(request.Tools) > 0 {
		return true
	}
	for _, message := range request.Messages {
		if len(message.ToolCalls) > 0 || message.Role == "tool" {
			return true
		}
	}
	if !modern || request.ProviderExtensions == nil || request.ProviderExtensions.OpenAIResponses == nil {
		return false
	}
	return responsesExtensionsHaveTools(request.ProviderExtensions.OpenAIResponses.Request)
}

func responsesExtensionsHaveTools(extensions *llm.OpenAIResponsesRequestExtensions) bool {
	if extensions == nil {
		return false
	}
	if len(extensions.RawTools) > 0 {
		return true
	}
	for _, item := range extensions.RawInputItems {
		if isResponsesToolInput(item.Type) {
			return true
		}
	}
	return false
}

func isResponsesToolInput(itemType string) bool {
	switch itemType {
	case "additional_tools", "tool_search_output", "mcp_list_tools", "mcp_approval_request", "mcp_approval_response":
		return true
	default:
		return strings.HasSuffix(itemType, "_call") || strings.HasSuffix(itemType, "_call_output")
	}
}

// GPT6EffectiveEffort follows ordered configuration updates without changing the
// request-level effort, which remains part of the reusable prompt prefix.
func GPT6EffectiveEffort(model, effort string, body []byte) string {
	for _, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("type").String() == "configuration_update" {
			if updated := item.Get("reasoning.effort").String(); updated != "" {
				effort = updated
			}
		}
	}
	return NormalizeGPT6Effort(model, effort)
}

func astraSettingsNeedMigration(reasoning, tier gjson.Result) bool {
	return tier.String() == "ultrafast" || reasoning.Get("mode").String() == "pro" ||
		(reasoning.Get("effort").Exists() && reasoning.Get("experimental.persistent").IsObject())
}

func GPT6ResponsesNeedsNormalization(model string, body []byte) bool {
	if !IsGPT6Model(model) {
		return false
	}
	if UsesGPT62Contract(model) && gjson.GetBytes(body, "prompt_cache_retention").Exists() {
		return true
	}
	astra := IsGPT63Astra(model)
	if astra && astraSettingsNeedMigration(gjson.GetBytes(body, "reasoning"), gjson.GetBytes(body, "service_tier")) {
		return true
	}
	effort := gjson.GetBytes(body, "reasoning.effort").String()
	if NormalizeGPT6Effort(model, effort) != effort {
		return true
	}
	for _, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("type").String() == "configuration_update" {
			if astra && astraSettingsNeedMigration(item.Get("reasoning"), item.Get("service_tier")) {
				return true
			}
			updated := item.Get("reasoning.effort").String()
			if NormalizeGPT6Effort(model, updated) != updated {
				return true
			}
		}
	}
	if GPT6EffectiveEffort(model, effort, body) == llm.ReasoningEffortNone {
		return false
	}
	for _, field := range []string{"temperature", "top_p", "top_logprobs"} {
		if gjson.GetBytes(body, field).Exists() {
			return true
		}
	}
	for _, field := range gjson.GetBytes(body, "include").Array() {
		if field.String() == "message.output_text.logprobs" {
			return true
		}
	}
	return false
}

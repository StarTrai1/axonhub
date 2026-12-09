package biz

import (
	"bytes"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/codex"
)

// Keep only protocol-defined labels, never arbitrary strings from a payload.
func speedTier(value gjson.Result) string {
	switch value.String() {
	case "priority", "fast":
		return "fast"
	case "ultrafast":
		return "ultrafast"
	case "default", "standard":
		return "standard"
	case "auto", "flex":
		return value.String()
	}
	return ""
}

func openAISpeed(body []byte, prefix string) string {
	if tier := gjson.GetBytes(body, prefix+"service_tier"); tier.Exists() {
		return speedTier(tier)
	}
	_, tier, known := codex.SpeedModel(gjson.GetBytes(body, prefix+"model").String())
	if known {
		if tier == "priority" {
			return "fast"
		}
		return tier
	}
	return ""
}

func requestedSpeedTier(format llm.APIFormat, body []byte) string {
	switch format {
	case llm.APIFormatAnthropicMessage:
		// Anthropic capacity tiers and its fast generation mode are independent.
		return speedTier(gjson.GetBytes(body, "speed"))
	case llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseWebSocket, llm.APIFormatOpenAIResponseCompact, llm.APIFormatOpenAIChatCompletion:
		return openAISpeed(body, "")
	}
	return ""
}

func reportedSpeedTier(format llm.APIFormat, body []byte, event bool) string {
	switch format {
	case llm.APIFormatAnthropicMessage:
		tier := speedTier(gjson.GetBytes(body, "usage.speed"))
		if tier == "" && event {
			tier = speedTier(gjson.GetBytes(body, "message.usage.speed"))
		}
		return tier
	case llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseWebSocket, llm.APIFormatOpenAIResponseCompact:
		if event {
			return openAISpeed(body, "response.")
		}
		return openAISpeed(body, "")
	case llm.APIFormatOpenAIChatCompletion:
		return openAISpeed(body, "")
	}
	return ""
}

func executionResponseTier(format llm.APIFormat, body any, chunks []*httpclient.StreamEvent) string {
	// Stream aggregators may synthesize metadata. Prefer the latest raw provider
	// frame reporting a tier, even when chunk storage is disabled.
	for i := len(chunks) - 1; i >= 0; i-- {
		chunk := chunks[i]
		if chunk == nil || !(bytes.Contains(chunk.Data, []byte(`"service_tier"`)) || bytes.Contains(chunk.Data, []byte(`"speed"`)) || bytes.Contains(chunk.Data, []byte("-fast\"")) || bytes.Contains(chunk.Data, []byte("-ultrafast\""))) {
			continue
		}
		if tier := reportedSpeedTier(format, chunk.Data, true); tier != "" {
			return tier
		}
	}
	if len(chunks) == 0 {
		if raw, ok := body.([]byte); ok {
			return reportedSpeedTier(format, raw, false)
		}
	}
	return ""
}

package orchestrator

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// LiteLLM exposes a provider-wrapped ID even when its upstream did not
// retain a store=false turn. The prefix is only a protocol hint. Both the
// live lane and the authenticated accepted window must own this response.
func (c *responsesContinuation) liteLLMToolTurn(ctx context.Context, state *PersistenceState, target responsesAttemptTarget, payload map[string]json.RawMessage) (*shared.ResponsesSnapshot, error) {
	// base64 of "litellm:custom_llm". Never decode or log the provider ID.
	if !strings.HasPrefix(c.previous, "resp_bGl0ZWxsbTpjdXN0b21fbGxt") || !shared.IsResponsesWebSocket(ctx) ||
		shared.GetResponsesLane(ctx) == nil || c.store == nil || c.store.loadWindow == nil ||
		c.owner == nil || c.owner.ID != c.previous || !originMatches(c.owner.Origin, target.origin) ||
		target.origin.Format != string(llm.APIFormatOpenAIResponseWebSocket) || !target.forwardsID ||
		state.CurrentCandidate == nil || state.CurrentCandidate.Channel == nil || state.CurrentCandidate.Channel.Type != channel.TypeCodex ||
		state.CurrentCandidate.Channel.Credentials.IsOAuth() || payload["tools"] != nil || payload["conversation"] != nil || payload["prompt"] != nil ||
		string(payload["store"]) != "false" || gjson.GetBytes(payload["client_metadata"], "ws_request_header_x_openai_internal_codex_responses_lite").String() != "true" {
		return nil, nil
	}
	endpoint, err := url.Parse(c.owner.Origin.Endpoint)
	if err != nil || endpoint.Hostname() == "" || strings.EqualFold(endpoint.Hostname(), "chatgpt.com") || strings.EqualFold(endpoint.Hostname(), "api.openai.com") {
		return nil, nil
	}
	results := liteToolResults(payload["input"])
	if len(results) == 0 {
		return nil, nil
	}
	lookup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	body, response, origin, found, err := c.store.loadWindow(lookup, c.previous)
	if err != nil {
		return nil, err
	}
	if !found || !origin.SameEndpoint(c.owner.Origin) || origin.Auth == "" ||
		gjson.GetBytes(response, "id").String() != c.previous || gjson.GetBytes(response, "status").String() != "completed" ||
		!responsesBodyCanContinue(gjson.ParseBytes(response)) || gjson.GetBytes(body, "previous_response_id").String() != "" ||
		gjson.GetBytes(body, "model").String() != origin.Model || !gjson.GetBytes(body, "input").IsArray() {
		return nil, nil
	}
	previous := gjson.GetBytes(body, "client_metadata")
	for _, key := range []string{"thread_id", "x-codex-window-id", "turn_id"} {
		value := gjson.GetBytes(payload["client_metadata"], key).String()
		if value == "" || previous.Get(key).String() != value {
			return nil, nil
		}
	}
	seen := make(map[string]bool)
	for _, item := range gjson.GetBytes(response, "output").Array() {
		kind := item.Get("type").String()
		if kind != "function_call" && kind != "custom_tool_call" {
			continue
		}
		id := item.Get("call_id").String()
		if seen[id] || results[id] != kind || item.Get("name").String() == "" {
			return nil, nil
		}
		seen[id] = true
	}
	tools := gjson.GetBytes(body, "tools")
	if len(seen) != len(results) || !tools.IsArray() || len(body)+len(response)+len(c.original) > nativeCompactionMaxSourceBytes {
		return nil, nil
	}
	// The relay lifted additional_tools out of the original Lite input. The
	// next frame omits those declarations and refers to them by call ID.
	payload["tools"] = json.RawMessage(tools.Raw)
	return &shared.ResponsesSnapshot{
		Input:  responseSessionInputItems([]byte(gjson.GetBytes(body, "input").Raw)),
		Output: responseSessionInputItems([]byte(gjson.GetBytes(response, "output").Raw)),
	}, nil
}

func liteToolResults(raw []byte) map[string]string {
	items := gjson.ParseBytes(raw)
	if !items.IsArray() {
		return nil
	}
	results := make(map[string]string)
	hasCustom := false
	for _, item := range items.Array() {
		switch kind := item.Get("type").String(); kind {
		case "function_call_output", "custom_tool_call_output":
			id := item.Get("call_id").String()
			if id == "" || results[id] != "" || item.Get("output").Type == gjson.Null {
				return nil
			}
			results[id] = strings.TrimSuffix(kind, "_output")
			hasCustom = hasCustom || kind == "custom_tool_call_output"
		case "message", "":
			if role := item.Get("role").String(); role != "developer" && (role != "user" || len(results) == 0) {
				return nil
			}
		default:
			return nil
		}
	}
	// Ordinary function results remain incremental. Only custom results
	// require the relay to receive the matching call explicitly.
	if !hasCustom {
		return nil
	}
	return results
}

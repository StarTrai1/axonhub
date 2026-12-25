package codex

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// Normalize the wire dialect once at the transport boundary. Archives and the
// client's Lite input retain their original tool declarations. A relay receives
// public Responses tool declarations, not a Lite body without its Lite header.
func (t *OutboundTransformer) normalizeResponsesContract(request *httpclient.Request) *httpclient.Request {
	if t == nil || request == nil || !gjson.ValidBytes(request.Body) {
		return request
	}
	if request.RequestType == string(llm.RequestTypeAlphaSearch) {
		return request
	}
	if t.isOfficialCodex() {
		if cleaned := stripCodexBreakpoints(request.Body); !bytes.Equal(cleaned, request.Body) {
			request = withResponsesContractBody(request, cleaned)
		}
	}
	if request.RequestType == string(llm.RequestTypeCompact) || request.APIFormat == string(llm.APIFormatOpenAIResponseCompact) {
		if t.isOfficialCodex() && shared.IsGPT63Astra(gjson.GetBytes(request.Body, "model").String()) {
			return withResponsesContractBody(request, stripOfficialGPT62CacheOptions(request.Body))
		}
		return request
	}
	body := request.Body
	if t.isOfficialCodex() {
		body = normalizeInlineAudio(stripOfficialGPT62CacheOptions(body))
		if strings.EqualFold(request.Headers.Get(responses.ResponsesLiteHeader), "true") {
			if bytes.Equal(body, request.Body) {
				return request
			}
			return withResponsesContractBody(request, body)
		}
	} else {
		body = liftRelayToolDeclarations(body)
		// Subsequent Lite frames can omit additional_tools. Their private
		// reasoning mode still has no counterpart in the public relay API.
		if gjson.GetBytes(body, "client_metadata.ws_request_header_x_openai_internal_codex_responses_lite").String() == "true" && gjson.GetBytes(body, "reasoning.context").Exists() {
			body, _ = sjson.DeleteBytes(body, "reasoning.context")
		}
	}
	// The Codex backend requires an instructions string even for a user-only
	// health probe. Absence and the empty string carry the same prompt meaning.
	if value := gjson.GetBytes(body, "instructions"); !value.Exists() || value.Type == gjson.Null {
		body, _ = sjson.SetBytes(body, "instructions", "")
	}
	if !gjson.GetBytes(body, "tools").Exists() {
		body, _ = sjson.SetRawBytes(body, "tools", []byte("[]"))
	}
	if !gjson.GetBytes(body, "parallel_tool_calls").Exists() {
		body, _ = sjson.SetBytes(body, "parallel_tool_calls", true)
	}
	return withResponsesContractBody(request, body)
}

// Body passthrough can bypass the typed Responses conversion. Only adapt
// message content, keeping tool arguments and other opaque data untouched.
func normalizeInlineAudio(body []byte) []byte {
	if !bytes.Contains(body, []byte(`"input_audio"`)) {
		return body
	}
	for i, item := range gjson.GetBytes(body, "input").Array() {
		if kind := item.Get("type").String(); kind != "" && kind != "message" {
			continue
		}
		for j, part := range item.Get("content").Array() {
			if part.Get("type").String() != "input_audio" || part.Get("audio_url").Exists() || part.Get("file_id").Exists() {
				continue
			}
			url := responses.InlineAudioURL(part.Get("input_audio.format").String(), part.Get("input_audio.data").String())
			if url == "" {
				continue
			}
			path := "input." + strconv.Itoa(i) + ".content." + strconv.Itoa(j)
			updated, err := sjson.SetBytes(body, path+".audio_url", url)
			if err == nil {
				body, _ = sjson.DeleteBytes(updated, path+".input_audio")
			}
		}
	}
	return body
}

// Public Responses supports explicit cache boundaries. ChatGPT Codex only
// accepts the cache key. Never edit a tool's schema, arguments or output.
func stripCodexBreakpoints(body []byte) []byte {
	if !bytes.Contains(body, []byte("prompt_cache_breakpoint")) {
		return body
	}
	for i, item := range gjson.GetBytes(body, "input").Array() {
		prefix := "input." + strconv.Itoa(i)
		if item.Get("prompt_cache_breakpoint").Exists() {
			body, _ = sjson.DeleteBytes(body, prefix+".prompt_cache_breakpoint")
		}
		if kind := item.Get("type").String(); kind != "" && kind != "message" {
			continue
		}
		for j, part := range item.Get("content").Array() {
			if part.Get("prompt_cache_breakpoint").Exists() {
				body, _ = sjson.DeleteBytes(body, prefix+".content."+strconv.Itoa(j)+".prompt_cache_breakpoint")
			}
		}
	}
	return body
}

func stripOfficialGPT62CacheOptions(body []byte) []byte {
	model := gjson.GetBytes(body, "model").String()
	if base, ok := fastModelBase(model); ok {
		model = base
	}
	if !shared.UsesGPT62Contract(model) {
		return body
	}
	body, _ = sjson.DeleteBytes(body, "prompt_cache_options")
	body, _ = sjson.DeleteBytes(body, "prompt_cache_retention")
	return body
}

func withResponsesContractBody(request *httpclient.Request, body []byte) *httpclient.Request {
	clone := *request
	clone.Body = body
	if len(request.JSONBody) > 0 {
		clone.JSONBody = body
	}
	return &clone
}

func liftRelayToolDeclarations(body []byte) []byte {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body
	}
	var items []json.RawMessage
	var definitions []json.RawMessage
	if tools := gjson.GetBytes(body, "tools"); tools.Exists() && !tools.IsArray() {
		return body
	}
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		if !tool.IsObject() || tool.Get("type").String() == "" {
			return body
		}
		definitions = append(definitions, json.RawMessage(tool.Raw))
	}
	lifted := false
	for _, item := range input.Array() {
		if item.Get("type").String() != "additional_tools" {
			items = append(items, json.RawMessage(item.Raw))
			continue
		}
		if !item.Get("tools").IsArray() {
			return body // Invalid data must still reach normal validation intact.
		}
		lifted = true
		for _, tool := range item.Get("tools").Array() {
			if !tool.IsObject() || tool.Get("type").String() == "" {
				return body
			}
			if tool.Get("type").String() == "namespace" && tool.Get("name").String() == "functions" {
				if !tool.Get("tools").IsArray() {
					return body
				}
				for _, child := range tool.Get("tools").Array() {
					if !child.IsObject() || child.Get("type").String() == "" {
						return body
					}
					definitions = append(definitions, json.RawMessage(child.Raw))
				}
			} else {
				definitions = append(definitions, json.RawMessage(tool.Raw))
			}
		}
	}
	if !lifted {
		return body
	}
	// Later declarations update a definition without changing its position.
	// Keep namespaces intact; flattening arbitrary namespaces changes call names.
	tools := mergeRelayToolDefinitions(definitions)
	for i, item := range items {
		typ := gjson.GetBytes(item, "type").String()
		if (typ == "function_call" || typ == "custom_tool_call") && gjson.GetBytes(item, "namespace").String() == "functions" {
			items[i], _ = sjson.DeleteBytes(item, "namespace")
		}
	}
	rawInput, _ := json.Marshal(items)
	rawTools, _ := json.Marshal(tools)
	result, err := sjson.SetRawBytes(body, "input", rawInput)
	if err != nil {
		return body
	}
	result, err = sjson.SetRawBytes(result, "tools", rawTools)
	if err != nil {
		return body
	}
	// This field selects a private Lite reasoning mode, not reasoning effort.
	result, _ = sjson.DeleteBytes(result, "reasoning.context")
	return result
}

func mergeRelayToolDefinitions(definitions []json.RawMessage) []json.RawMessage {
	tools := make([]json.RawMessage, 0, len(definitions))
	positions := make(map[string]int, len(definitions))
	for _, tool := range definitions {
		typ := gjson.GetBytes(tool, "type").String()
		key := typ + ":" + gjson.GetBytes(tool, "name").String()
		if index, found := positions[key]; found {
			if typ == "namespace" {
				var children []json.RawMessage
				for _, declaration := range []json.RawMessage{tools[index], tool} {
					for _, child := range gjson.GetBytes(declaration, "tools").Array() {
						children = append(children, json.RawMessage(child.Raw))
					}
				}
				raw, _ := json.Marshal(mergeRelayToolDefinitions(children))
				tool, _ = sjson.SetRawBytes(tool, "tools", raw)
			}
			tools[index] = tool
		} else {
			positions[key] = len(tools)
			tools = append(tools, tool)
		}
	}
	return tools
}

package responses

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/internal/pkg/xjson"
	"github.com/looplj/axonhub/llm/internal/pkg/xmap"
	"github.com/looplj/axonhub/llm/internal/pkg/xurl"
	"github.com/looplj/axonhub/llm/transformer"
)

var _ transformer.Inbound = (*InboundTransformer)(nil)

// InboundTransformer implements transformer.Inbound for OpenAI Responses API format.
type InboundTransformer struct {
	webSocket bool
}

// NewInboundTransformer creates a new OpenAI Responses InboundTransformer.
func NewInboundTransformer() *InboundTransformer {
	return &InboundTransformer{}
}

func NewWebSocketInboundTransformer() *InboundTransformer {
	return &InboundTransformer{webSocket: true}
}

// APIFormat returns the API format of the transformer.
func (t *InboundTransformer) APIFormat() llm.APIFormat {
	if t.webSocket {
		return llm.APIFormatOpenAIResponseWebSocket
	}
	return llm.APIFormatOpenAIResponse
}

// TransformRequest transforms OpenAI Responses API HTTP request to llm.Request.
func (t *InboundTransformer) TransformRequest(ctx context.Context, httpReq *httpclient.Request) (*llm.Request, error) {
	if httpReq == nil {
		return nil, fmt.Errorf("%w: http request is nil", transformer.ErrInvalidRequest)
	}

	if len(httpReq.Body) == 0 {
		return nil, fmt.Errorf("%w: request body is empty", transformer.ErrInvalidRequest)
	}
	if !utf8.Valid(httpReq.Body) {
		return nil, fmt.Errorf("%w: request body must be valid UTF-8", transformer.ErrInvalidRequest)
	}
	if err := validatePreviousResponseID(httpReq.Body); err != nil {
		return nil, err
	}
	if t.webSocket {
		body, err := AdaptRequestBody(httpReq.Body, t.APIFormat(), llm.APIFormatOpenAIResponse)
		if err != nil {
			return nil, err
		}
		cloned := *httpReq
		cloned.Body = body
		httpReq = &cloned
	}
	for _, input := range gjson.GetBytes(httpReq.Body, "input").Array() {
		for _, content := range input.Get("content").Array() {
			if content.Get("type").String() != "input_video" && content.Get("type").String() != "video_url" {
				continue
			}
			url := content.Get("video_url")
			if url.IsObject() {
				url = url.Get("url")
			}
			if url.Type != gjson.String || url.String() == "" {
				return nil, fmt.Errorf("%w: input_video requires a nonempty video_url", transformer.ErrInvalidRequest)
			}
		}
	}
	if gjson.GetBytes(httpReq.Body, "stream_id").Exists() {
		return nil, &llm.ResponseError{
			StatusCode: http.StatusBadRequest,
			Detail: llm.ErrorDetail{
				Message: "Unsupported parameter: stream_id",
				Type:    "invalid_request_error",
				Param:   "stream_id",
			},
		}
	}

	// Check content type
	contentType := httpReq.Headers.Get("Content-Type")
	if contentType != "" && !strings.Contains(strings.ToLower(contentType), "application/json") {
		return nil, fmt.Errorf("%w: unsupported content type: %s", transformer.ErrInvalidRequest, contentType)
	}

	var req Request
	if err := json.Unmarshal(httpReq.Body, &req); err != nil {
		return nil, fmt.Errorf("%w: failed to decode responses api request: %w", transformer.ErrInvalidRequest, err)
	}

	// Validate required fields
	if req.Model == "" {
		return nil, fmt.Errorf("%w: model is required", transformer.ErrInvalidRequest)
	}

	converted, err := convertToLLMRequest(&req, httpReq.Body)
	if err != nil {
		return nil, err
	}
	converted.APIFormat = t.APIFormat()
	return converted, nil
}

// Ownership checks and raw-body forwarding must agree on one top-level ID.
// Inspect it before decoding into maps, which collapse duplicate keys.
func validatePreviousResponseID(body []byte) error {
	const field = "previous_response_id"
	var invalid, seen bool
	// The read-only view and all results stay within this scan. Avoid copying
	// large inline media just to validate a top-level key.
	gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body))).ForEach(func(key, value gjson.Result) bool {
		if !strings.EqualFold(key.Str, field) {
			return true
		}
		invalid = seen || key.Str != field || (value.Type != gjson.String && value.Type != gjson.Null)
		seen = true
		return !invalid
	})
	if invalid {
		return fmt.Errorf("%w: previous_response_id must be a unique lowercase field containing a string or null", transformer.ErrInvalidRequest)
	}
	return nil
}

// TransformResponse transforms llm.Response to OpenAI Responses API HTTP response.
func (t *InboundTransformer) TransformResponse(ctx context.Context, chatResp *llm.Response) (*httpclient.Response, error) {
	if chatResp == nil {
		return nil, fmt.Errorf("chat completion response is nil")
	}

	// Convert to Responses API format
	resp := convertToResponsesAPIResponse(mapResponseFunctionNames(chatResp, false))

	body, err := json.Marshal(resp)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal responses api response: %w", err)
	}

	return &httpclient.Response{
		StatusCode: http.StatusOK,
		Body:       body,
		Headers: http.Header{
			"Content-Type":  []string{"application/json"},
			"Cache-Control": []string{"no-cache"},
		},
	}, nil
}

type ResponseError struct {
	Error ResponseErrorDetail `json:"error"`
}

type ResponseErrorDetail struct {
	// LimitWindowMinutes is provider quota metadata consumed by Codex 0.159.
	LimitWindowMinutes json.RawMessage `json:"limit_window_minutes,omitempty"`
	Misalignment       json.RawMessage `json:"misalignment,omitempty"`

	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
	Param   string `json:"param,omitempty"`
}

// TransformError transforms LLM error response to HTTP error response in Responses API format.
func (t *InboundTransformer) TransformError(ctx context.Context, rawErr error) *httpclient.Error {
	if rawErr == nil {
		return &httpclient.Error{
			StatusCode: http.StatusInternalServerError,
			Status:     http.StatusText(http.StatusInternalServerError),
			Body:       xjson.MustMarshal(&ResponseError{Error: ResponseErrorDetail{Message: "internal server error", Type: "internal_error"}}),
		}
	}

	if errors.Is(rawErr, transformer.ErrInvalidModel) {
		return &httpclient.Error{
			StatusCode: http.StatusUnprocessableEntity,
			Status:     http.StatusText(http.StatusUnprocessableEntity),
			Body:       xjson.MustMarshal(&ResponseError{Error: ResponseErrorDetail{Message: rawErr.Error(), Type: "invalid_model_error"}}),
		}
	}

	if llmErr, ok := errors.AsType[*llm.ResponseError](rawErr); ok {
		errResp := ResponseError{
			Error: ResponseErrorDetail{
				LimitWindowMinutes: llmErr.Detail.LimitWindowMinutes,
				Misalignment:       cloneRaw(llmErr.Detail.Misalignment),

				Message: llmErr.Detail.Message,
				Type:    llmErr.Detail.Type,
				Code:    llmErr.Detail.Code,
				Param:   llmErr.Detail.Param,
			},
		}

		return &httpclient.Error{
			StatusCode: llmErr.StatusCode,
			Status:     http.StatusText(llmErr.StatusCode),
			Body:       xjson.MustMarshal(&errResp),
		}
	}

	if httpErr, ok := errors.AsType[*httpclient.Error](rawErr); ok {
		return httpErr
	}

	// Handle validation errors
	if errors.Is(rawErr, transformer.ErrInvalidRequest) {
		errResp := ResponseError{
			Error: ResponseErrorDetail{
				Message: rawErr.Error(),
				Type:    "invalid_request_error",
			},
		}

		return &httpclient.Error{
			StatusCode: http.StatusBadRequest,
			Status:     http.StatusText(http.StatusBadRequest),
			Body:       xjson.MustMarshal(&errResp),
		}
	}

	errResp := ResponseError{
		Error: ResponseErrorDetail{
			Message: rawErr.Error(),
			Type:    "internal_error",
		},
	}

	return &httpclient.Error{
		StatusCode: http.StatusInternalServerError,
		Status:     http.StatusText(http.StatusInternalServerError),
		Body:       xjson.MustMarshal(&errResp),
	}
}

// convertToLLMRequest converts OpenAI Responses API Request to llm.Request.
func convertToLLMRequest(req *Request, rawBody ...[]byte) (*llm.Request, error) {
	chatReq := &llm.Request{
		Model:               req.Model,
		Temperature:         req.Temperature,
		Stream:              req.Stream,
		Metadata:            maps.Clone(req.Metadata),
		RequestType:         llm.RequestTypeChat,
		APIFormat:           llm.APIFormatOpenAIResponse,
		MaxCompletionTokens: req.MaxOutputTokens,
		User:                req.User,
		Store:               req.Store,
		TopLogprobs:         req.TopLogprobs,
		TopP:                req.TopP,
		SafetyIdentifier:    req.SafetyIdentifier,
		ServiceTier:         req.ServiceTier,
		ParallelToolCalls:   req.ParallelToolCalls,
		PromptCacheKey:      req.PromptCacheKey,
		PromptCacheOptions:  req.PromptCacheOptions,
		PreviousResponseID:  req.PreviousResponseID,
		TransformerMetadata: map[string]any{},
		TransformOptions:    llm.TransformOptions{},
	}

	// Store help fields in TransformerMetadata
	if len(req.Include) > 0 {
		chatReq.TransformerMetadata["include"] = req.Include
	}

	if req.MaxToolCalls != nil {
		chatReq.TransformerMetadata["max_tool_calls"] = req.MaxToolCalls
	}

	if req.PromptCacheRetention != nil {
		chatReq.TransformerMetadata["prompt_cache_retention"] = req.PromptCacheRetention
	}

	if req.Truncation != nil {
		chatReq.TransformerMetadata["truncation"] = req.Truncation
	}

	// Convert reasoning
	if req.Reasoning != nil {
		chatReq.ReasoningMode = req.Reasoning.Mode

		if req.Reasoning.Effort != "" {
			chatReq.ReasoningEffort = req.Reasoning.Effort
		}

		if req.Reasoning.MaxTokens != nil {
			chatReq.ReasoningBudget = req.Reasoning.MaxTokens
		}

		// Priority: summary > generate_summary
		if req.Reasoning.Summary != "" {
			chatReq.ReasoningSummary = lo.ToPtr(req.Reasoning.Summary)
		} else if req.Reasoning.GenerateSummary != "" {
			chatReq.ReasoningSummary = lo.ToPtr(req.Reasoning.GenerateSummary)
		}
	}

	// Convert stream options
	if req.StreamOptions != nil {
		if req.StreamOptions.ReasoningSummaryDelivery != nil {
			chatReq.TransformerMetadata["reasoning_summary_delivery"] = req.StreamOptions.ReasoningSummaryDelivery
		}
		chatReq.StreamOptions = &llm.StreamOptions{}
		if req.StreamOptions.IncludeObfuscation != nil {
			chatReq.TransformerMetadata["include_obfuscation"] = req.StreamOptions.IncludeObfuscation
		}
	}

	if len(req.Tools) > 0 {
		tools, err := convertToolsToLLM(req.Tools)
		if err != nil {
			return nil, err
		}
		chatReq.Tools = tools
	}

	// Convert instructions to system message
	messages := make([]llm.Message, 0)
	if req.Instructions != "" {
		messages = append(messages, llm.Message{
			Role: "system",
			Content: llm.MessageContent{
				Content: lo.ToPtr(req.Instructions),
			},
		})
	}

	// Decode native tool identities before normalizing their names below.
	if req.Input.Items != nil {
		chatReq.TransformOptions.ArrayInputs = lo.ToPtr(true)
	}

	inputMessages, err := convertInputToMessages(&req.Input)
	if err != nil {
		return nil, err
	}

	messages = append(messages, inputMessages...)

	chatReq.Messages = messages

	// Preserve tool selection independently of namespace declaration normalization.
	chatReq.ToolChoice = convertToolChoiceToLLM(req.ToolChoice)

	// Convert text format to response format
	if req.Text != nil && req.Text.Format != nil && req.Text.Format.Type != "" {
		chatReq.ResponseFormat = &llm.ResponseFormat{
			Type: req.Text.Format.Type,
		}

		// Reconstruct json_schema from TextFormat fields
		if req.Text.Format.Type == "json_schema" && req.Text.Format.Name != "" {
			jsonSchema := rawJSONSchema{
				Name:        req.Text.Format.Name,
				Description: req.Text.Format.Description,
				Schema:      req.Text.Format.Schema,
				Strict:      req.Text.Format.Strict,
			}
			if data, err := json.Marshal(jsonSchema); err == nil {
				chatReq.ResponseFormat.JSONSchema = data
			}
		}
	}

	// Convert text verbosity
	if req.Text != nil {
		chatReq.Verbosity = req.Text.Verbosity
	}

	if len(rawBody) > 0 {
		attachOpenAIResponsesRequestExtensions(chatReq, req, rawBody[0])
	}

	result, err := flattenRequestFunctionNames(chatReq)
	if err != nil {
		return nil, err
	}
	result.TransformerMetadata = namespaceMetadata(result)
	return result, nil
}

// convertToolChoiceToLLM preserves Responses tool selection without imposing
// Chat Completions naming or selection restrictions on other outbounds.
func convertToolChoiceToLLM(src *ToolChoice) *llm.ToolChoice {
	if src == nil {
		return nil
	}
	result := &llm.ToolChoice{ToolChoice: src.Mode}
	if src.Type != nil {
		result.NamedToolChoice = &llm.NamedToolChoice{
			Type: *src.Type,
			Function: llm.ToolFunction{
				Name:      lo.FromPtr(src.Name),
				Namespace: lo.FromPtr(src.Namespace),
			},
		}
	}
	for _, opt := range src.Tools {
		result.Tools = append(result.Tools, llm.ToolOption{Type: opt.Type, Name: opt.Name})
	}
	return result
}

// convertInputToMessages converts Responses API input to llm.Message slice.
// It merges consecutive tool calls while preserving native local function names.
// Request and response boundaries encode names when entering the unified model.
func convertInputToMessages(input *Input) ([]llm.Message, error) {
	if input == nil {
		return nil, nil
	}

	// If input is a simple text string
	if input.Text != nil {
		return []llm.Message{
			{
				Role: "user",
				Content: llm.MessageContent{
					Content: input.Text,
				},
			},
		}, nil
	}

	// If input is an array of items
	items := sanitizeMalformedFunctionCalls(input.Items)
	messages := make([]llm.Message, 0, len(items))
	i := 0

	for i < len(items) {
		item := &items[i]

		// Handle reasoning item - merge with subsequent function_call or text items
		if item.Type == "reasoning" {
			msg, consumed, err := convertReasoningWithFollowing(items, i)
			if err != nil {
				return nil, err
			}

			if msg != nil {
				messages = append(messages, *msg)
			}

			i += consumed

			continue
		}

		if item.Type == "function_call" || item.Type == "custom_tool_call" {
			msg := llm.Message{Role: "assistant"}

			for i < len(items) {
				callItem := &items[i]
				if callItem.Type != "function_call" && callItem.Type != "custom_tool_call" {
					break
				}

				callMsg, err := convertItemToMessage(callItem)
				if err != nil {
					return nil, err
				}
				if callMsg != nil {
					msg.ToolCalls = append(msg.ToolCalls, callMsg.ToolCalls...)
				}
				i++
			}

			messages = append(messages, msg)

			continue
		}

		// Handle regular items
		msg, err := convertItemToMessage(item)
		if err != nil {
			return nil, err
		}

		if msg != nil {
			messages = append(messages, *msg)
		}

		i++
	}

	return messages, nil
}

// sanitizeMalformedFunctionCalls removes poisoned ordinary function calls from
// replay history together with their matching outputs. Some Chat-compatible
// upstreams can truncate arguments mid-JSON; replaying such a call makes the
// next provider reject the entire conversation. Custom tools use free-form
// input and are intentionally left untouched.
func sanitizeMalformedFunctionCalls(items []Item) []Item {
	validityByCallID := make(map[string][]bool)
	for i := range items {
		if items[i].Type == "function_call" {
			validityByCallID[items[i].CallID] = append(
				validityByCallID[items[i].CallID],
				validFunctionArguments(items[i].Arguments),
			)
		}
	}

	if len(validityByCallID) == 0 {
		return items
	}

	outputIndexByCallID := make(map[string]int)
	sanitized := make([]Item, 0, len(items))
	for i := range items {
		item := items[i]
		switch item.Type {
		case "function_call":
			if !validFunctionArguments(item.Arguments) {
				continue
			}
		case "function_call_output":
			validity := validityByCallID[item.CallID]
			idx := outputIndexByCallID[item.CallID]
			outputIndexByCallID[item.CallID] = idx + 1
			if idx < len(validity) && !validity[idx] {
				continue
			}
		}

		sanitized = append(sanitized, item)
	}

	return sanitized
}

func validFunctionArguments(arguments string) bool {
	return strings.TrimSpace(arguments) == "" || json.Valid([]byte(arguments))
}

// convertReasoningWithFollowing converts a reasoning item and merges it with subsequent
// function_call items or text content into a single assistant message.
// Returns the merged message and the number of items consumed.
func convertReasoningWithFollowing(items []Item, startIdx int) (*llm.Message, int, error) {
	if startIdx >= len(items) || items[startIdx].Type != "reasoning" {
		return nil, 0, nil
	}

	msg := &llm.Message{Role: "assistant"}
	consumed := 0

	// Collect all consecutive reasoning items before looking for the assistant
	// content or tool call they belong to. Each item keeps its own ID, summary,
	// and opaque encrypted content.
	for i := startIdx; i < len(items) && items[i].Type == "reasoning"; i++ {
		reasoningItem := &items[i]
		reasoningText := reasoningItemText(*reasoningItem)

		msg.ReasoningItems = append(msg.ReasoningItems, llm.ReasoningItem{
			ID:        reasoningItem.ID,
			Content:   reasoningText,
			Signature: lo.FromPtr(reasoningItem.EncryptedContent),
		})
		consumed++
	}

	// Keep scalar fallbacks for Chat-compatible upstreams, which do not consume
	// ReasoningItems. The item slice remains authoritative for Responses replay.
	var aggregateReasoning strings.Builder
	for _, item := range msg.ReasoningItems {
		aggregateReasoning.WriteString(item.Content)
	}
	if aggregateReasoning.Len() > 0 {
		msg.ReasoningContent = lo.ToPtr(aggregateReasoning.String())
	}
	if signature := msg.ReasoningItems[len(msg.ReasoningItems)-1].Signature; signature != "" {
		msg.ReasoningSignature = lo.ToPtr(signature)
	}

	// Look ahead for subsequent function_call items to merge
	for i := startIdx + consumed; i < len(items); i++ {
		nextItem := &items[i]

		switch nextItem.Type {
		case "function_call":
			// Merge function_call into the same assistant message
			msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{
				ID:                  nextItem.CallID,
				Type:                "function",
				Async:               nextItem.Async,
				TransformerMetadata: encryptedFunctionArgsMetadata(nextItem),
				Function: llm.FunctionCall{
					Name:      nextItem.Name,
					Namespace: nextItem.Namespace,
					Arguments: nextItem.Arguments,
				},
			})
			consumed++

		case "custom_tool_call":
			// Merge custom_tool_call into the same assistant message
			inputStr := ""
			if nextItem.Input != nil {
				inputStr = *nextItem.Input
			}

			msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{
				ID:                  nextItem.CallID,
				Type:                llm.ToolTypeResponsesCustomTool,
				TransformerMetadata: customToolItemMetadata(nextItem.ID),
				Async:               nextItem.Async,
				ResponseCustomToolCall: &llm.ResponseCustomToolCall{
					CallID: nextItem.CallID,
					Name:   nextItem.Name,
					Input:  inputStr,
				},
			})
			consumed++

		case "message", "input_text", "":
			// If we encounter a text message with assistant role, merge its content
			if nextItem.Role == "assistant" {
				msg.ID = nextItem.ID
				msg.Phase = nextItem.Phase
				if nextItem.Content != nil && len(nextItem.Content.Items) > 0 && nextItem.isOutputMessageContent() {
					msg.Content = convertContentItemsToMessageContent(nextItem.GetContentItems())
				} else if nextItem.Content != nil {
					msg.Content = convertToMessageContent(*nextItem.Content)
				} else if nextItem.Text != nil {
					msg.Content = llm.MessageContent{Content: nextItem.Text}
				}

				consumed++
			} else {
				// Non-assistant message, stop merging
				return msg, consumed, nil
			}

		default:
			// Any other type (including function_call_output), stop merging
			return msg, consumed, nil
		}
	}

	return msg, consumed, nil
}

// convertItemToMessage converts a single input item to an llm.Message.
func convertItemToMessage(item *Item) (*llm.Message, error) {
	if item == nil {
		return nil, nil
	}

	switch item.Type {
	case "message", "input_text", "":
		msg := &llm.Message{
			ID:    item.ID,
			Role:  item.Role,
			Phase: item.Phase,
		}

		// Handle content - check Content.Items first (output message format from JSON)
		if item.Content != nil && len(item.Content.Items) > 0 && item.isOutputMessageContent() {
			msg.Content = convertContentItemsToMessageContent(item.GetContentItems())
		} else if item.Content != nil {
			msg.Content = convertToMessageContent(*item.Content)
		} else if item.Text != nil {
			msg.Content = llm.MessageContent{Content: item.Text}
		}
		if item.Content != nil {
			for _, part := range item.Content.Items {
				if part.Type == "refusal" {
					msg.Refusal += lo.FromPtr(part.Refusal)
				}
			}
		}

		return msg, nil
	case "input_image":
		// Input image as a standalone item
		if item.ImageURL != nil || item.FileID != nil {
			return &llm.Message{
				Role: lo.Ternary(item.Role != "", item.Role, "user"),
				Content: llm.MessageContent{
					MultipleContent: []llm.MessageContentPart{
						{
							Type: "image_url",
							ImageURL: &llm.ImageURL{
								URL:    lo.FromPtr(item.ImageURL),
								FileID: lo.FromPtr(item.FileID),
								Detail: item.Detail,
							},
							PromptCacheBreakpoint: item.PromptCacheBreakpoint,
						},
					},
				},
			}, nil
		}

		return nil, nil
	case "input_file":
		return responseInputFileMessage(item), nil

	case "function_call":
		// Function call from assistant - convert to tool call
		return &llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				{
					ID:                  item.CallID,
					Type:                "function",
					Async:               item.Async,
					TransformerMetadata: encryptedFunctionArgsMetadata(item),
					Function: llm.FunctionCall{
						Name:      item.Name,
						Namespace: item.Namespace,
						Arguments: item.Arguments,
					},
				},
			},
		}, nil

	case "custom_tool_call":
		// Custom tool call from assistant - convert to tool call with ResponseCustomToolCall
		inputStr := ""
		if item.Input != nil {
			inputStr = *item.Input
		}

		return &llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				{
					ID:                  item.CallID,
					Type:                llm.ToolTypeResponsesCustomTool,
					TransformerMetadata: customToolItemMetadata(item.ID),
					Async:               item.Async,
					ResponseCustomToolCall: &llm.ResponseCustomToolCall{
						CallID: item.CallID,
						Name:   item.Name,
						Input:  inputStr,
					},
				},
			},
		}, nil

	case "web_search_call":
		return anthropicWebSearchMessage(item), nil

	case "function_call_output":
		if item.Output == nil {
			return nil, fmt.Errorf("%w: %s", transformer.ErrInvalidRequest, "function_call_output item must have non-nil Output")
		}
		// Function call output - convert to tool message
		msg := &llm.Message{
			ID:              item.ID,
			Role:            "tool",
			Content:         convertToMessageContent(*item.Output),
			ToolCallIsError: incompleteToolOutput(item.Status),
		}
		if item.CallID != "" {
			msg.ToolCallID = lo.ToPtr(item.CallID)
		}
		if item.Name != "" {
			msg.ToolCallName = lo.ToPtr(item.Name)
		}
		if item.Namespace != "" {
			msg.ToolCallNamespace = lo.ToPtr(item.Namespace)
		}

		return msg, nil

	case "custom_tool_call_output":
		if item.Output == nil {
			return nil, fmt.Errorf("%w: %s", transformer.ErrInvalidRequest, "custom_tool_call_output item must have non-nil Output")
		}
		// Custom tool call output - convert to tool message
		msg := &llm.Message{
			ID:              item.ID,
			Role:            "tool",
			Content:         convertToMessageContent(*item.Output),
			ToolCallIsError: incompleteToolOutput(item.Status),
		}
		if item.CallID != "" {
			msg.ToolCallID = lo.ToPtr(item.CallID)
		}
		if item.Name != "" {
			msg.ToolCallName = lo.ToPtr(item.Name)
		}
		if item.Namespace != "" {
			msg.ToolCallNamespace = lo.ToPtr(item.Namespace)
		}

		return msg, nil

	case "reasoning":
		// Reasoning is handled by convertReasoningWithFollowing in convertInputToMessages
		// This case should not be reached in normal flow, but return nil to skip if it does
		return nil, nil

	case "compaction", "compaction_summary":
		return compactionMessageFromItem(item, item.Type), nil

	default:
		// Skip unknown types
		return nil, nil
	}
}

func convertToMessageContent(content Input) llm.MessageContent {
	items := convertToMessageContentParts(content)
	// If only one text item, return simple Content
	if len(items) == 1 &&
		(items[0].Type == "text" || items[0].Type == "input_text") &&
		items[0].Text != nil &&
		items[0].PromptCacheBreakpoint == nil {
		return llm.MessageContent{
			Content: items[0].Text,
		}
	}

	return llm.MessageContent{
		MultipleContent: items,
	}
}

// convertContentItemsToMessageContent converts []ContentItem to llm.MessageContent.
// This handles the output message format where content is an array of ContentItem.
func convertContentItemsToMessageContent(items []ContentItem) llm.MessageContent {
	// If only one text item, return simple Content
	if len(items) == 1 && (items[0].Type == "output_text" || items[0].Type == "input_text" || items[0].Type == "text") {
		return llm.MessageContent{
			Content: lo.ToPtr(items[0].Text),
		}
	}

	// Convert to MultipleContent
	parts := make([]llm.MessageContentPart, 0, len(items))
	for _, item := range items {
		switch item.Type {
		case "output_text", "input_text", "text":
			parts = append(parts, llm.MessageContentPart{
				Type: "text",
				Text: lo.ToPtr(item.Text),
			})
		}
	}

	return llm.MessageContent{
		MultipleContent: parts,
	}
}

// convertToMessageContentParts converts content items to []llm.MessageContentPart.
func convertToMessageContentParts(input Input) []llm.MessageContentPart {
	if input.Text != nil {
		return []llm.MessageContentPart{
			{
				Type: "input_text",
				Text: input.Text,
			},
		}
	}

	parts := make([]llm.MessageContentPart, 0, len(input.Items))
	for i := range input.Items {
		part, err := convertContentItemToPart(&input.Items[i])
		if err != nil || part == nil {
			continue
		}

		parts = append(parts, *part)
	}

	return parts
}

// convertContentItemToPart converts a content item to llm.MessageContentPart.
func convertContentItemToPart(item *Item) (*llm.MessageContentPart, error) {
	if item == nil {
		return nil, nil
	}

	switch item.Type {
	case "input_text", "text", "output_text":
		if item.Text != nil {
			return &llm.MessageContentPart{
				ID:                    item.ID,
				Type:                  "text",
				Text:                  item.Text,
				PromptCacheBreakpoint: item.PromptCacheBreakpoint,
			}, nil
		}

		return nil, nil

	case "input_audio":
		if item.AudioURL == nil && item.FileID == nil {
			return nil, nil
		}
		return &llm.MessageContentPart{
			ID: item.ID, Type: "input_audio",
			InputAudio:            &llm.InputAudio{URL: lo.FromPtr(item.AudioURL), FileID: lo.FromPtr(item.FileID)},
			PromptCacheBreakpoint: item.PromptCacheBreakpoint,
		}, nil

	case "input_image":
		if item.ImageURL != nil || item.FileID != nil {
			return &llm.MessageContentPart{
				ID:   item.ID,
				Type: "image_url",
				ImageURL: &llm.ImageURL{
					URL:    lo.FromPtr(item.ImageURL),
					FileID: lo.FromPtr(item.FileID),
					Detail: item.Detail,
				},
				PromptCacheBreakpoint: item.PromptCacheBreakpoint,
			}, nil
		}

		return nil, nil

	case "input_video_reference":
		return &llm.MessageContentPart{
			Type:                  item.Type,
			VideoReference:        &llm.VideoReference{Execution: item.Execution, FileID: lo.FromPtr(item.FileID), VideoID: item.VideoID},
			PromptCacheBreakpoint: item.PromptCacheBreakpoint,
		}, nil

	case "input_video", "video_url":
		if item.VideoURL == nil || *item.VideoURL == "" {
			return nil, fmt.Errorf("%w: input_video requires a video_url", transformer.ErrInvalidRequest)
		}
		return &llm.MessageContentPart{
			Type:                  "video_url",
			VideoURL:              &llm.VideoURL{URL: *item.VideoURL, Processing: item.Processing},
			PromptCacheBreakpoint: item.PromptCacheBreakpoint,
		}, nil

	case "input_file":
		message := responseInputFileMessage(item)
		if message == nil || len(message.Content.MultipleContent) == 0 {
			return nil, nil
		}
		return &message.Content.MultipleContent[0], nil

	case "compaction", "compaction_summary":
		return compactionContentPartFromItem(item, item.Type), nil

	default:
		return nil, nil
	}
}

func responseInputFileMessage(item *Item) *llm.Message {
	document := &llm.DocumentURL{
		FileID:   lo.FromPtr(item.FileID),
		Filename: lo.FromPtr(item.Filename),
	}
	if item.FileData != nil {
		document.URL = *item.FileData
	} else if item.FileURL != nil {
		document.URL = *item.FileURL
	}
	if parsed := xurl.ParseDataURL(document.URL); parsed != nil {
		document.MIMEType = parsed.MediaType
	}
	if document.URL == "" && document.FileID == "" {
		return nil
	}

	return &llm.Message{
		Role: lo.Ternary(item.Role != "", item.Role, "user"),
		Content: llm.MessageContent{MultipleContent: []llm.MessageContentPart{{
			ID:                    item.ID,
			Type:                  "document",
			Document:              document,
			PromptCacheBreakpoint: item.PromptCacheBreakpoint,
		}}},
	}
}

// convertToolsToLLM converts Responses API tools to llm.Tool slice.
func convertToolsToLLM(tools []Tool) ([]llm.Tool, error) {
	result := make([]llm.Tool, 0, len(tools))

	for _, tool := range tools {
		switch tool.Type {
		case "function":
			params, err := json.Marshal(tool.Parameters)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal function parameters: %w", err)
			}

			result = append(result, llm.Tool{
				Type:  "function",
				Async: tool.Async,
				Function: llm.Function{
					Name:        tool.Name,
					Description: tool.Description,
					Parameters:  params,
					Strict:      tool.Strict,
				},
			})

		case "image_generation":
			result = append(result, llm.Tool{
				Type: llm.ToolTypeImageGeneration,
				ImageGeneration: &llm.ImageGeneration{
					Background:        tool.Background,
					InputFidelity:     tool.InputFidelity,
					Moderation:        tool.Moderation,
					OutputCompression: tool.OutputCompression,
					OutputFormat:      tool.OutputFormat,
					PartialImages:     tool.PartialImages,
					Quality:           tool.Quality,
					Size:              tool.Size,
				},
			})

		case "web_search":
			webSearch := &llm.WebSearch{
				ExternalWebAccess:  tool.ExternalWebAccess,
				IndexedWebAccess:   tool.IndexedWebAccess,
				SearchContextSize:  tool.SearchContextSize,
				SearchContentTypes: append([]string(nil), tool.SearchContentTypes...),
			}
			if tool.Filters != nil {
				webSearch.AllowedDomains = append(webSearch.AllowedDomains, tool.Filters.AllowedDomains...)
				webSearch.BlockedDomains = append(webSearch.BlockedDomains, tool.Filters.BlockedDomains...)
			}
			if tool.UserLocation != nil {
				locationType := tool.UserLocation.Type
				if locationType == "" {
					locationType = "approximate"
				}
				webSearch.UserLocation = llm.WebSearchToolUserLocation{
					Type:     locationType,
					City:     tool.UserLocation.City,
					Country:  tool.UserLocation.Country,
					Region:   tool.UserLocation.Region,
					Timezone: tool.UserLocation.Timezone,
				}
			}
			result = append(result, llm.Tool{
				Type:      llm.ToolTypeWebSearch,
				WebSearch: webSearch,
			})

		case "custom":
			customTool := &llm.ResponseCustomTool{
				Name:        tool.Name,
				Description: tool.Description,
			}
			if tool.Format != nil {
				customTool.Format = &llm.ResponseCustomToolFormat{
					Type:       tool.Format.Type,
					Syntax:     tool.Format.Syntax,
					Definition: tool.Format.Definition,
				}
			}

			result = append(result, llm.Tool{
				Type:               llm.ToolTypeResponsesCustomTool,
				Async:              tool.Async,
				ResponseCustomTool: customTool,
			})

		case "namespace":
			for _, subTool := range tool.Tools {
				if subTool.Type != "function" {
					continue
				}

				params, err := json.Marshal(subTool.Parameters)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal namespace tool parameters: %w", err)
				}

				result = append(result, llm.Tool{
					Type:  "function",
					Async: subTool.Async,
					Function: llm.Function{
						Name:        subTool.Name,
						Namespace:   tool.Name,
						Description: subTool.Description,
						Parameters:  params,
						Strict:      subTool.Strict,
					},
				})
			}

		default:
			// Skip unsupported tool types
			continue
		}
	}

	return result, nil
}

const (
	anthropicTypeMetadataKey              = "anthropic_type"
	anthropicBlockIndexMetadataKey        = "anthropic_block_index"
	anthropicToolResultContentMetadataKey = "anthropic_tool_result_content"
	anthropicServerToolUseType            = "server_tool_use"
	anthropicWebSearchToolResultType      = "web_search_tool_result"
	webSearchFunctionName                 = "web_search"
)

func anthropicWebSearchCallItem(toolCall llm.ToolCall, inlineResults []llm.InlineToolResult) (Item, bool) {
	if !isAnthropicWebSearchToolCall(toolCall) {
		return Item{}, false
	}

	query := webSearchQueryFromArguments(toolCall.Function.Arguments)
	item := Item{
		ID:     responsesWebSearchCallID(toolCall.ID),
		Type:   "web_search_call",
		Status: lo.ToPtr("completed"),
		Action: NewWebSearchAction(&WebSearchAction{Type: "search", Query: query}),
	}

	for _, result := range inlineResults {
		if result.ToolCallID != toolCall.ID || metadataString(result.TransformerMetadata, anthropicTypeMetadataKey) != anthropicWebSearchToolResultType {
			continue
		}

		item.Results = rawMetadata(result.TransformerMetadata, anthropicToolResultContentMetadataKey)
		if len(item.Results) == 0 && json.Valid([]byte(result.Output)) {
			item.Results = append(json.RawMessage(nil), result.Output...)
		}
		var failure struct {
			Type string `json:"type"`
			Code string `json:"error_code"`
		}
		if json.Unmarshal(item.Results, &failure) == nil && failure.Type == "web_search_tool_result_error" {
			item.Status = lo.ToPtr("failed")
			item.Error = &Error{Code: failure.Code}
		}
		break
	}

	return item, true
}

func replayableAnthropicWebSearchCall(toolCall llm.ToolCall, results []llm.InlineToolResult) (Item, bool) {
	if !strings.HasPrefix(toolCall.ID, "srvtoolu_oai_") {
		return Item{}, false
	}
	item, ok := anthropicWebSearchCallItem(toolCall, results)
	if !ok {
		return Item{}, false
	}
	if item.Error != nil {
		return item, true
	}
	var entries []struct {
		Encrypted string `json:"encrypted_content"`
	}
	if json.Unmarshal(item.Results, &entries) == nil {
		for _, entry := range entries {
			if entry.Encrypted != "" {
				return item, true
			}
		}
	}
	return Item{}, false
}

func isAnthropicWebSearchToolCall(toolCall llm.ToolCall) bool {
	return toolCall.Function.Name == webSearchFunctionName &&
		metadataString(toolCall.TransformerMetadata, anthropicTypeMetadataKey) == anthropicServerToolUseType
}

func responsesWebSearchCallID(toolUseID string) string {
	if encoded, ok := strings.CutPrefix(toolUseID, "srvtoolu_oai_"); ok {
		if decoded, err := hex.DecodeString(encoded); err == nil && len(decoded) > 0 {
			return string(decoded)
		}
	}
	if strings.HasPrefix(toolUseID, "ws_") {
		return toolUseID
	}
	return "ws_" + toolUseID
}

func webSearchQueryFromArguments(arguments string) string {
	var input struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal([]byte(arguments), &input); err != nil {
		return ""
	}
	return strings.TrimSpace(input.Query)
}

func webSearchQueryFromItem(item *Item) string {
	if item == nil || item.Action == nil || item.Action.WebSearch == nil {
		return ""
	}
	action := item.Action.WebSearch
	if query := strings.TrimSpace(action.Query); query != "" {
		return query
	}
	if len(action.Queries) > 0 {
		return strings.TrimSpace(action.Queries[0])
	}
	return strings.TrimSpace(action.URL)
}

func anthropicWebSearchMessage(item *Item) *llm.Message {
	toolUseID := anthropicServerToolUseID(item.ID)
	if toolUseID == "" {
		return nil
	}

	arguments := "{}"
	if query := webSearchQueryFromItem(item); query != "" {
		data, err := json.Marshal(map[string]string{"query": query})
		if err == nil {
			arguments = string(data)
		}
	}

	toolMetadata := map[string]any{
		anthropicTypeMetadataKey:       anthropicServerToolUseType,
		anthropicBlockIndexMetadataKey: 0,
	}
	resultContent := anthropicWebSearchResultContent(item.Results)
	resultMetadata := map[string]any{
		anthropicTypeMetadataKey:              anthropicWebSearchToolResultType,
		anthropicBlockIndexMetadataKey:        1,
		anthropicToolResultContentMetadataKey: resultContent,
	}

	return &llm.Message{
		Role: "assistant",
		ToolCalls: []llm.ToolCall{{
			ID:   toolUseID,
			Type: "function",
			Function: llm.FunctionCall{
				Name:      webSearchFunctionName,
				Arguments: arguments,
			},
			TransformerMetadata: toolMetadata,
		}},
		InlineToolResults: []llm.InlineToolResult{{
			ToolCallID:          toolUseID,
			Output:              string(resultContent),
			TransformerMetadata: resultMetadata,
		}},
	}
}

func anthropicServerToolUseID(itemID string) string {
	body := strings.TrimSpace(strings.TrimPrefix(itemID, "ws_"))
	body = strings.TrimPrefix(body, "srvtoolu_")
	if body == "" {
		return ""
	}

	var normalized strings.Builder
	for _, r := range body {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
			normalized.WriteRune(r)
		} else {
			normalized.WriteByte('_')
		}
	}
	return "srvtoolu_" + normalized.String()
}

func anthropicWebSearchResultContent(results json.RawMessage) json.RawMessage {
	empty := json.RawMessage("[]")
	trimmed := bytes.TrimSpace(results)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return empty
	}

	if trimmed[0] == '{' {
		if validAnthropicWebSearchResult(trimmed) {
			return append(json.RawMessage(nil), trimmed...)
		}
		return empty
	}

	var entries []json.RawMessage
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return empty
	}
	filtered := make([]json.RawMessage, 0, len(entries))
	for _, entry := range entries {
		if validAnthropicWebSearchResult(entry) {
			filtered = append(filtered, entry)
		}
	}
	data, err := json.Marshal(filtered)
	if err != nil {
		return empty
	}
	return data
}

func validAnthropicWebSearchResult(result json.RawMessage) bool {
	var fields struct {
		Type             string `json:"type"`
		EncryptedContent string `json:"encrypted_content"`
	}
	if err := json.Unmarshal(result, &fields); err != nil {
		return false
	}
	return strings.HasSuffix(fields.Type, "_error") || strings.TrimSpace(fields.EncryptedContent) != ""
}

func metadataString(metadata map[string]any, key string) string {
	value, _ := metadata[key].(string)
	return value
}

func rawMetadata(metadata map[string]any, key string) json.RawMessage {
	switch value := metadata[key].(type) {
	case json.RawMessage:
		return append(json.RawMessage(nil), value...)
	case []byte:
		return append(json.RawMessage(nil), value...)
	case string:
		if json.Valid([]byte(value)) {
			return append(json.RawMessage(nil), value...)
		}
	case nil:
		return nil
	default:
		data, err := json.Marshal(value)
		if err == nil {
			return data
		}
	}
	return nil
}

func getResponseWebSearchCallsFromMetadata(metadata map[string]any) []Item {
	if len(metadata) == 0 {
		return nil
	}

	raw, ok := metadata[responsesWebSearchCallsTransformerMetadataKey]
	if !ok || raw == nil {
		return nil
	}

	items, ok := raw.([]Item)
	if !ok {
		data, err := json.Marshal(raw)
		if err != nil {
			return nil
		}

		if err := json.Unmarshal(data, &items); err != nil {
			return nil
		}
	}

	result := make([]Item, 0, len(items))
	for _, item := range items {
		if item.Type != "web_search_call" {
			continue
		}

		call := Item{
			ID:      item.ID,
			Type:    item.Type,
			Status:  item.Status,
			Results: append(json.RawMessage(nil), item.Results...),
		}
		if item.Action != nil && item.Action.WebSearch != nil {
			src := item.Action.WebSearch
			call.Action = NewWebSearchAction(&WebSearchAction{
				Type:    src.Type,
				Query:   src.Query,
				Queries: append([]string(nil), src.Queries...),
				Sources: append([]WebSearchSource(nil), src.Sources...),
				URL:     src.URL,
				Pattern: src.Pattern,
			})
		}
		result = append(result, call)
	}

	return result
}

func attachAnnotationsToFirstTextItem(items []Item, annotations []llm.Annotation) ([]Item, bool) {
	if len(items) == 0 || len(annotations) == 0 {
		return items, false
	}

	firstTextItemIdx := -1
	for i := range items {
		switch items[i].Type {
		case "output_text", "input_text", "text":
			firstTextItemIdx = i
		}

		if firstTextItemIdx >= 0 {
			break
		}
	}

	if firstTextItemIdx < 0 {
		return items, false
	}

	items[firstTextItemIdx].Annotations = lo.Map(annotations, func(annotation llm.Annotation, _ int) Annotation {
		result := Annotation{
			Type:           annotation.Type,
			StartIndex:     annotation.StartIndex,
			EndIndex:       annotation.EndIndex,
			EncryptedIndex: annotation.EncryptedIndex,
			CitedText:      annotation.CitedText,
		}

		if annotation.URLCitation != nil {
			result.URLCitation = &URLCitation{
				URL:   annotation.URLCitation.URL,
				Title: annotation.URLCitation.Title,
			}
		}

		return result
	})

	return items, true
}

// Chat streams often tell us the purpose of the text only when it ends.
// Leave incomplete responses and provider-supplied phases untouched.
func chatMessagePhase(phase *string, hasTools bool, finish *string) *string {
	if phase != nil {
		return phase
	}
	if hasTools || lo.FromPtr(finish) == "tool_calls" {
		return lo.ToPtr("commentary")
	}
	if lo.FromPtr(finish) == "stop" {
		return lo.ToPtr("final_answer")
	}
	return nil
}

// Some Chat providers reuse a placeholder for every turn. Giving each
// translated response its own ID keeps continuation records distinct.
func translatedResponseID(resp *llm.Response) string {
	if resp.APIFormat == llm.APIFormatOpenAIChatCompletion && (resp.ID == "" || resp.ID == "chatcmpl" || resp.ID == "resp_chatcmpl") {
		return "resp_" + lo.RandomString(24, lo.AlphanumericCharset)
	}
	return resp.ID
}

// convertToResponsesAPIResponse converts llm.Response to Responses API Response.
func convertToResponsesAPIResponse(chatResp *llm.Response) *Response {
	resp := &Response{
		AccessPrograms:     cloneRaw(chatResp.ResponsesAccessPrograms),
		EndTurn:            chatResp.ResponsesEndTurn,
		Object:             "response",
		ID:                 translatedResponseID(chatResp),
		Model:              chatResp.Model,
		CreatedAt:          chatResp.Created,
		Output:             append([]Item(nil), getResponseWebSearchCallsFromMetadata(chatResp.TransformerMetadata)...),
		Status:             lo.ToPtr("completed"),
		PreviousResponseID: chatResp.PreviousResponseID,
	}

	// Convert usage
	resp.Usage = ConvertLLMUsageToResponsesUsage(chatResp.Usage)
	if chatResp.ServiceTier != "" {
		resp.ServiceTier = lo.ToPtr(chatResp.ServiceTier)
	}

	// Convert choices to output items
	for _, choice := range chatResp.Choices {
		var message *llm.Message
		if choice.Message != nil {
			message = choice.Message
		} else if choice.Delta != nil {
			message = choice.Delta
		}

		if message == nil {
			continue
		}

		if chatResp.APIFormat == llm.APIFormatOpenAIChatCompletion {
			messageCopy := *message
			messageCopy.Phase = chatMessagePhase(message.Phase, len(message.ToolCalls) > 0, choice.FinishReason)
			message = &messageCopy
		}
		messageItemID := message.ID
		if messageItemID == "" {
			messageItemID = generateItemID()
		}

		// Handle reasoning content. A message may carry multiple independently
		// signed reasoning items, each of which must remain a separate Responses
		// output item for a later tool-result request.
		resp.Output = append(resp.Output, buildReasoningItems(*message)...)

		// Handle tool calls (function calls and custom tool calls)
		if len(message.ToolCalls) > 0 {
			for _, toolCall := range message.ToolCalls {
				if item, ok := anthropicWebSearchCallItem(toolCall, message.InlineToolResults); ok {
					resp.Output = append(resp.Output, item)
				} else if toolCall.ResponseCustomToolCall != nil {
					resp.Output = append(resp.Output, Item{
						ID:     customToolItemID(toolCall),
						Type:   "custom_tool_call",
						CallID: toolCall.ResponseCustomToolCall.CallID,
						Name:   toolCall.ResponseCustomToolCall.Name,
						Input:  lo.ToPtr(toolCall.ResponseCustomToolCall.Input),
						Status: lo.ToPtr("completed"),
					})
				} else if validFunctionArguments(toolCall.Function.Arguments) {
					resp.Output = append(resp.Output, Item{
						ID:        toolCall.ID,
						Type:      "function_call",
						CallID:    toolCall.ID,
						Name:      toolCall.Function.Name,
						Namespace: toolCall.Function.Namespace,
						Arguments: toolCall.Function.Arguments,
						Status:    lo.ToPtr("completed"),
					})
				}
			}
		}

		// Handle text content
		if message.Content.Content != nil && *message.Content.Content != "" {
			text := *message.Content.Content
			contentItems, _ := attachAnnotationsToFirstTextItem([]Item{{
				Type:        "output_text",
				Text:        &text,
				Annotations: []Annotation{},
			}}, message.Annotations)
			resp.Output = append(resp.Output, Item{
				ID:    messageItemID,
				Type:  "message",
				Role:  "assistant",
				Phase: message.Phase,
				Content: &Input{
					Items: contentItems,
				},
				Status: lo.ToPtr("completed"),
			})
		} else if len(message.Content.MultipleContent) > 0 {
			contentItems := make([]Item, 0)

			for _, part := range message.Content.MultipleContent {
				switch part.Type {
				case "text":
					if part.Text != nil {
						text := *part.Text
						contentItems = append(contentItems, Item{
							Type:        "output_text",
							Text:        &text,
							Annotations: []Annotation{},
						})
					}
				case "image_url":
					// Handle image output
					if part.ImageURL != nil {
						imageItem := Item{
							ID:           generateItemID(),
							Type:         "image_generation_call",
							Role:         "assistant",
							Result:       lo.ToPtr(xurl.ExtractBase64FromDataURL(part.ImageURL.URL)),
							Status:       lo.ToPtr("completed"),
							Background:   xmap.GetStringPtr(part.TransformerMetadata, "background"),
							OutputFormat: xmap.GetStringPtr(part.TransformerMetadata, "output_format"),
							Quality:      xmap.GetStringPtr(part.TransformerMetadata, "quality"),
							Size:         xmap.GetStringPtr(part.TransformerMetadata, "size"),
						}
						resp.Output = append(resp.Output, imageItem)
					}
				case "compaction", "compaction_summary":
					if part.Compact != nil {
						resp.Output = append(resp.Output, compactionItemFromPart(part, part.Type))
					}
				}
			}

			if len(contentItems) > 0 {
				contentItems, _ = attachAnnotationsToFirstTextItem(contentItems, message.Annotations)
				resp.Output = append(resp.Output, Item{
					ID:      messageItemID,
					Type:    "message",
					Role:    "assistant",
					Phase:   message.Phase,
					Content: &Input{Items: contentItems},
					Status:  lo.ToPtr("completed"),
				})
			}
		}

		if message.Refusal != "" {
			refusalPart := Item{Type: "refusal", Refusal: lo.ToPtr(message.Refusal)}
			attached := false
			for i := len(resp.Output) - 1; i >= 0; i-- {
				if resp.Output[i].Type == "message" && resp.Output[i].ID == messageItemID && resp.Output[i].Content != nil {
					resp.Output[i].Content.Items = append(resp.Output[i].Content.Items, refusalPart)
					attached = true
					break
				}
			}
			if !attached {
				resp.Output = append(resp.Output, Item{ID: messageItemID, Type: "message", Role: "assistant", Phase: message.Phase, Status: lo.ToPtr("completed"), Content: &Input{Items: []Item{refusalPart}}})
			}
		}

		// Set status based on finish reason
		if choice.FinishReason != nil {
			switch *choice.FinishReason {
			case "stop":
				resp.Status = lo.ToPtr("completed")
			case "length":
				resp.Status = lo.ToPtr("incomplete")
				resp.IncompleteDetails = &ResponseIncompleteDetails{Reason: "max_output_tokens"}
			case "pause_turn":
				resp.Status = lo.ToPtr("incomplete")
			case "content_filter":
				resp.Status = lo.ToPtr("incomplete")
				resp.IncompleteDetails = &ResponseIncompleteDetails{Reason: "content_filter"}
			case "tool_calls":
				resp.Status = lo.ToPtr("completed")
			case "error":
				resp.Status = lo.ToPtr("failed")
			case "cancelled", "canceled":
				resp.Status = lo.ToPtr("cancelled")
			}
		}
	}

	if raw, ok := chatResp.TransformerMetadata[responsesTerminalDetailsTransformerMetadataKey]; ok {
		data, err := json.Marshal(raw)
		if err == nil {
			var details responsesTerminalDetails
			if json.Unmarshal(data, &details) == nil {
				resp.IncompleteDetails = details.IncompleteDetails
			}
		}
	}

	if calls, ok := chatResp.TransformerMetadata[videoCallsKey].([]indexedVideoCall); ok {
		resp.Output = insertVideoCalls(resp.Output, calls)
	}

	// If no output items were created, create an empty message
	if len(resp.Output) == 0 {
		// An explicit zero-output stop must not fabricate a completed assistant
		// item that the client could retain as generated conversation history.
		if chatResp.IntentionalStop {
			resp.Output = []Item{}
			return resp
		}
		emptyText := ""
		resp.Output = []Item{
			{
				ID:   generateItemID(),
				Type: "message",
				Role: "assistant",
				Content: &Input{
					Items: []Item{
						{
							Type:        "output_text",
							Text:        &emptyText,
							Annotations: []Annotation{},
						},
					},
				},
				Status: lo.ToPtr("completed"),
			},
		}
	}

	return resp
}

// generateItemID generates a unique item ID for output items.
func generateItemID() string {
	return fmt.Sprintf("item_%s", lo.RandomString(16, lo.AlphanumericCharset))
}

func generateReasoningItemID() string {
	return fmt.Sprintf("rs_%s", lo.RandomString(16, lo.AlphanumericCharset))
}

// buildReasoningItems creates reasoning Items from a message. ReasoningItems
// preserves the one-to-one association between a summary and its opaque
// encrypted content; the scalar fields are retained as a legacy fallback.
func buildReasoningItems(msg llm.Message) []Item {
	reasoningItems := msg.ReasoningItems
	if len(reasoningItems) == 0 {
		reasoningItems = []llm.ReasoningItem{{
			Content:   lo.FromPtr(msg.ReasoningContent),
			Signature: lo.FromPtr(msg.ReasoningSignature),
		}}
	}

	items := make([]Item, 0, len(reasoningItems))
	for _, reasoningItem := range reasoningItems {
		if reasoningItem.Content == "" && reasoningItem.Signature == "" {
			continue
		}

		summary := []ReasoningSummary{}
		if reasoningItem.Content != "" {
			summary = append(summary, ReasoningSummary{
				Type: "summary_text",
				Text: reasoningItem.Content,
			})
		}

		itemID := reasoningItem.ID
		if itemID == "" {
			itemID = generateReasoningItemID()
		}

		item := Item{
			ID:      itemID,
			Type:    "reasoning",
			Status:  lo.ToPtr("completed"),
			Summary: summary,
		}
		if reasoningItem.Signature != "" {
			item.EncryptedContent = lo.ToPtr(reasoningItem.Signature)
		}
		items = append(items, item)
	}

	return items
}

// incompleteToolOutput preserves unfinished tool output when translating to
// protocols such as Anthropic, whose equivalent signal is tool_result.is_error.
func incompleteToolOutput(status *string) *bool {
	if status != nil && strings.EqualFold(strings.TrimSpace(*status), "incomplete") {
		return lo.ToPtr(true)
	}
	return nil
}

package openai

import (
	"context"
	"fmt"
	"strings"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/internal/pkg/xurl"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// RequestFromLLM creates an OpenAI Request from unified llm.Request with reasoning
// field configuration. When the request has no explicit prompt cache key, ctx's
// session ID is used as a fallback when available.
func RequestFromLLM(ctx context.Context, r *llm.Request, reasoningField ReasoningField) *Request {
	if r == nil {
		return nil
	}

	req := &Request{
		Model:               r.Model,
		ImageConfig:         shared.ChatImageConfig(r.TransformerMetadata),
		FrequencyPenalty:    r.FrequencyPenalty,
		Logprobs:            r.Logprobs,
		MaxCompletionTokens: r.MaxCompletionTokens,
		MaxTokens:           r.MaxTokens,
		PresencePenalty:     r.PresencePenalty,
		Seed:                r.Seed,
		Store:               r.Store,
		Temperature:         r.Temperature,
		TopLogprobs:         r.TopLogprobs,
		TopP:                r.TopP,
		PromptCacheKey:      r.PromptCacheKey,
		PromptCacheOptions:  r.PromptCacheOptions,
		SafetyIdentifier:    r.SafetyIdentifier,
		User:                r.User,
		LogitBias:           r.LogitBias,
		Metadata:            r.Metadata,
		Modalities:          r.Modalities,
		ReasoningEffort:     r.ReasoningEffort,
		ServiceTier:         r.ServiceTier,
		Stream:              r.Stream,
		ParallelToolCalls:   r.ParallelToolCalls,
		Verbosity:           r.Verbosity,
	}

	if ctx != nil && req.PromptCacheKey == nil {
		if sessionID, ok := shared.GetSessionID(ctx); ok && sessionID != "" {
			req.PromptCacheKey = lo.ToPtr(shared.ClampGeneratedPromptCacheKey(sessionID))
		}
	}

	// Convert messages
	req.Messages = lo.Map(r.Messages, func(m llm.Message, _ int) Message {
		message := MessageFromLLMWithConfig(m, reasoningField)
		for i, call := range m.ToolCalls {
			_, encrypted := call.TransformerMetadata["openai.responses.encrypted_function_args"]
			if call.Type == "function" && !encrypted && strings.TrimSpace(call.Function.Arguments) == "" {
				message.ToolCalls[i].Function.Arguments = "{}"
			}
		}
		return message
	})
	if r.APIFormat == llm.APIFormatOpenAIResponse || r.APIFormat == llm.APIFormatOpenAIResponseWebSocket {
		// Apply Chat's adjacency requirement at this boundary. Reordering the
		// shared inbound would corrupt positional raw-item replay to Responses.
		req.Messages = adjacentToolResults(req.Messages)
	}

	// Some OpenAI-compatible upstreams reject multiple system messages. Retain
	// the existing Chat compatibility policy for Claude Code's system arrays.
	req.Messages = mergeSystemMessages(req.Messages)
	if r.APIFormat != llm.APIFormatOpenAIChatCompletion {
		req.Messages = relayToolResultMedia(req.Messages)
		// Anthropic and Responses identify results by call ID. Keep the matching
		// tool name for Chat providers that also require it on result messages.
		names := make(map[string]string)
		for i := range req.Messages {
			message := &req.Messages[i]
			if message.Role == "assistant" {
				for _, call := range message.ToolCalls {
					if call.ID != "" && call.Function.Name != "" {
						names[call.ID] = call.Function.Name
					}
				}
			}
			if message.Role == "tool" && message.Name == nil && message.ToolCallID != nil {
				if name := names[*message.ToolCallID]; name != "" {
					message.Name = lo.ToPtr(name)
				}
			}
		}
	}

	// Convert Stop
	if r.Stop != nil {
		req.Stop = &Stop{
			Stop:         r.Stop.Stop,
			MultipleStop: r.Stop.MultipleStop,
		}
	}

	// Convert StreamOptions
	if r.StreamOptions != nil {
		req.StreamOptions = &StreamOptions{
			IncludeUsage: r.StreamOptions.IncludeUsage,
		}
	} else if lo.FromPtr(r.Stream) {
		// These protocols report usage without Chat's stream_options. Ask for
		// it on the converted request, without changing the shared input or an
		// explicitly supplied option.
		//nolint:exhaustive // Only conversions from protocols with their own usage shape.
		switch r.APIFormat {
		case llm.APIFormatAnthropicMessage, llm.APIFormatGeminiContents,
			llm.APIFormatOpenAIResponse, llm.APIFormatOpenAIResponseWebSocket, llm.APIFormatOllamaChat:
			req.StreamOptions = &StreamOptions{IncludeUsage: true}
		}
	}

	// Preserve native Chat custom tools. Keep the compatibility filter for
	// Responses clients targeting function-only Chat providers.
	req.Tools = lo.FilterMap(r.Tools, func(t llm.Tool, _ int) (Tool, bool) {
		if r.APIFormat == llm.APIFormatOpenAIChatCompletion && t.Type == llm.ToolTypeResponsesCustomTool && t.ResponseCustomTool != nil {
			return customToolFromLLM(t.ResponseCustomTool), true
		}
		return ToolFromLLM(t), t.Type == llm.ToolTypeFunction
	})

	// Convert ToolChoice
	req.ToolChoice = ToolChoiceFromLLM(r.ToolChoice)
	if req.ToolChoice != nil && req.ToolChoice.NamedToolChoice != nil && req.ToolChoice.NamedToolChoice.Type == llm.ToolTypeFunction {
		req.ToolChoice.NamedToolChoice.Function.Name = chatNamedToolChoiceName(r)
	}

	// Convert ResponseFormat
	if r.ResponseFormat != nil {
		req.ResponseFormat = &ResponseFormat{
			Type:       r.ResponseFormat.Type,
			JSONSchema: r.ResponseFormat.JSONSchema,
		}
	}

	if len(req.Tools) == 0 {
		// Some upstreams reject parallel_tool_calls and tool_choice when no
		// tools are sent. Omitting tool_choice is equivalent to the default
		// "auto", so drop both.
		req.ParallelToolCalls = nil
		req.ToolChoice = nil
	}
	if r.APIFormat == llm.APIFormatOpenAIResponse || r.APIFormat == llm.APIFormatOpenAIResponseWebSocket {
		mapName := func(name string) string {
			return shared.MappedChatToolName(r.TransformerMetadata, shared.ChatToolAliasesMetadataKey, name)
		}
		for i := range req.Tools {
			req.Tools[i].Function.Name = mapName(req.Tools[i].Function.Name)
		}
		for i := range req.Messages {
			if req.Messages[i].Role == "tool" && req.Messages[i].Name != nil {
				req.Messages[i].Name = lo.ToPtr(mapName(*req.Messages[i].Name))
			}
			for j := range req.Messages[i].ToolCalls {
				call := &req.Messages[i].ToolCalls[j]
				call.Function.Name = mapName(call.Function.Name)
			}
		}
		if req.ToolChoice != nil && req.ToolChoice.NamedToolChoice != nil {
			choice := req.ToolChoice.NamedToolChoice
			choice.Function.Name = mapName(choice.Function.Name)
		}
	}

	return req
}

// mergeSystemMessages collapses all system-role messages into one at the
// beginning, dropping the rest. Some OpenAI-compatible upstreams reject
// additional or later system messages with "System message must be at the beginning".
func mergeSystemMessages(msgs []Message) []Message {
	var (
		systemCount int
		firstSystem = -1
		systemText  strings.Builder
	)

	for i, m := range msgs {
		if m.Role != "system" {
			continue
		}
		if firstSystem == -1 {
			firstSystem = i
		}
		systemCount++
		for _, text := range messageTextParts(m) {
			if systemText.Len() > 0 {
				systemText.WriteString("\n\n")
			}
			systemText.WriteString(text)
		}
	}

	if systemCount == 0 {
		return msgs
	}

	merged := make([]Message, 0, len(msgs)-systemCount+1)
	mergedSystem := msgs[firstSystem]
	if systemCount > 1 {
		mergedSystem.Content = MessageContent{Content: lo.ToPtr(systemText.String())}
	}
	merged = append(merged, mergedSystem)
	for _, m := range msgs {
		if m.Role != "system" {
			merged = append(merged, m)
		}
	}
	return merged
}

// messageTextParts extracts the text segments of a message. MultipleContent
// takes precedence over the scalar Content (matching MessageContent.MarshalJSON
// and the documented mutual-exclusivity rule); the scalar is read only when
// there are no parts, so a message carrying both representations is not
// double-counted.
func messageTextParts(m Message) []string {
	if len(m.Content.MultipleContent) > 0 {
		parts := make([]string, 0, len(m.Content.MultipleContent))
		for _, p := range m.Content.MultipleContent {
			if p.Type == "text" && p.Text != nil {
				parts = append(parts, *p.Text)
			}
		}
		return parts
	}
	if m.Content.Content != nil {
		return []string{*m.Content.Content}
	}
	return nil
}

// MessageFromLLM creates OpenAI Message from unified llm.Message.
// Defaults to ReasoningFieldAll to preserve both reasoning fields.
func MessageFromLLM(m llm.Message) Message {
	return MessageFromLLMWithConfig(m, ReasoningFieldAll)
}

// IsCodexBootstrapToolName reports whether name is a standalone tool-output
// notification emitted by Codex Desktop's turn/start, Goal, or companion-page flows.
func IsCodexBootstrapToolName(name string) bool {
	if strings.HasPrefix(name, "codex_apps_") {
		return true
	}

	switch name {
	case "automation_update", "create_thread", "goal_objective", "send_message_to_thread":
		return true
	default:
		return false
	}
}

// CodexBrowserTabsContext identifies standalone context provided by the client.
// A tool with the same name and a call ID is an ordinary paired result.
func CodexBrowserTabsContext(namespace, name, callID, output string) (string, bool) {
	if namespace != "agent" || name != "browser_tabs" || strings.TrimSpace(callID) != "" || strings.TrimSpace(output) == "" {
		return "", false
	}
	return "<external_browser_tabs>" + output + "</external_browser_tabs>", true
}

// MessageFromLLMWithConfig creates OpenAI Message from unified llm.Message with reasoning field configuration.
func MessageFromLLMWithConfig(m llm.Message, reasoningField ReasoningField) Message {
	var reasoningContent, reasoning *string

	// Apply reasoning field configuration
	switch reasoningField {
	case ReasoningFieldContent:
		// Only use reasoning_content field
		// Prefer ReasoningContent, fallback to Reasoning if ReasoningContent is nil
		reasoningContent = m.ReasoningContent
		if reasoningContent == nil && m.Reasoning != nil {
			reasoningContent = m.Reasoning
		}
		reasoning = nil
	case ReasoningFieldReasoning:
		// Only use reasoning field
		// Prefer Reasoning, fallback to ReasoningContent if Reasoning is nil
		reasoning = m.Reasoning
		if reasoning == nil && m.ReasoningContent != nil {
			reasoning = m.ReasoningContent
		}
		reasoningContent = nil
	case ReasoningFieldNone:
		// Strip all reasoning fields
		reasoningContent = nil
		reasoning = nil
	default: // ReasoningFieldAll
		// Preserve both reasoning fields with sync logic
		reasoningContent = m.ReasoningContent
		reasoning = m.Reasoning

		// Sync: if one field has value and the other is nil/empty, copy the value
		if reasoningContent == nil && reasoning != nil && *reasoning != "" {
			reasoningContent = reasoning
		}
		if reasoning == nil && reasoningContent != nil && *reasoningContent != "" {
			reasoning = reasoningContent
		}
	}

	// Build the Message with determined fields
	msg := Message{
		Role:             m.Role,
		Name:             m.Name,
		Refusal:          m.Refusal,
		ToolCallID:       m.ToolCallID,
		ReasoningContent: reasoningContent,
		Reasoning:        reasoning,
	}

	// Codex Desktop uses standalone named outputs as turn bootstrap messages.
	// Chat Completions cannot represent them as tool messages without a call ID.
	if msg.Role == "tool" && strings.TrimSpace(lo.FromPtr(msg.ToolCallID)) == "" &&
		IsCodexBootstrapToolName(lo.FromPtr(m.ToolCallName)) {
		msg.Role = "user"
		msg.ToolCallID = nil
	}

	if m.Audio != nil {
		msg.Audio = &OutputAudio{
			ID:         m.Audio.ID,
			Data:       m.Audio.Data,
			ExpiresAt:  m.Audio.ExpiresAt,
			Transcript: m.Audio.Transcript,
		}
	}

	// Convert Content
	msg.Content = MessageContentFromLLM(m.Content)
	if msg.Role == "tool" && msg.Content.Content != nil {
		if contextText, ok := CodexBrowserTabsContext(lo.FromPtr(m.ToolCallNamespace), lo.FromPtr(m.ToolCallName), lo.FromPtr(m.ToolCallID), *msg.Content.Content); ok {
			msg.Role = "user"
			msg.ToolCallID = nil
			msg.Content.Content = &contextText
		}
	}

	// Convert ToolCalls
	if m.ToolCalls != nil {
		msg.ToolCalls = lo.Map(m.ToolCalls, func(tc llm.ToolCall, _ int) ToolCall {
			return ToolCallFromLLM(tc)
		})
	}

	// An assistant turn may carry only reasoning (a thinking-only turn echoed back by
	// the client) or only tool calls, and a message whose parts were all filtered out
	// (e.g. compaction) is left with an empty part list. Each of those would reach the
	// wire as a missing or null content field. The OpenAI spec permits that, but
	// stricter OpenAI-compatible upstreams reject the message because their schema
	// requires 'content' or 'tool_calls' (llama.cpp/common_chat rejects an assistant
	// message that only has reasoning_content). Normalize to an empty string, which
	// every implementation accepts and OpenAI treats as no content.
	hasContent := msg.Content.Content != nil || len(msg.Content.MultipleContent) > 0
	if !hasContent && (msg.Role == "assistant" || len(msg.ToolCalls) > 0) {
		msg.Content = MessageContent{Content: lo.ToPtr("")}
	}

	// Convert Annotations
	if len(m.Annotations) > 0 {
		msg.Annotations = lo.Map(m.Annotations, func(a llm.Annotation, _ int) Annotation {
			return AnnotationFromLLM(a)
		})
	}

	return msg
}

// AnnotationFromLLM creates OpenAI Annotation from unified llm.Annotation.
func AnnotationFromLLM(a llm.Annotation) Annotation {
	annotation := Annotation{
		Type:       a.Type,
		StartIndex: a.StartIndex,
		EndIndex:   a.EndIndex,
	}

	if a.URLCitation != nil {
		annotation.URLCitation = &URLCitation{
			URL:   a.URLCitation.URL,
			Title: a.URLCitation.Title,
		}
	}

	return annotation
}

// MessageContentFromLLM creates OpenAI MessageContent from unified llm.MessageContent.
func MessageContentFromLLM(c llm.MessageContent) MessageContent {
	content := MessageContent{
		Content: c.Content,
	}

	if c.MultipleContent != nil {
		content.MultipleContent = lo.FilterMap(c.MultipleContent, func(p llm.MessageContentPart, _ int) (MessageContentPart, bool) {
			switch p.Type {
			case "compaction", "compaction_summary":
				return MessageContentPart{}, false
			default:
				return MessageContentPartFromLLM(p), true
			}
		})
	}

	return content
}

// MessageContentPartFromLLM creates OpenAI MessageContentPart from unified llm.MessageContentPart.
func MessageContentPartFromLLM(p llm.MessageContentPart) MessageContentPart {
	part := MessageContentPart{
		Type:                  normalizeContentPartType(p.Type),
		Text:                  p.Text,
		PromptCacheBreakpoint: p.PromptCacheBreakpoint,
	}

	if p.ImageURL != nil {
		part.ImageURL = &ImageURL{
			URL:    p.ImageURL.URL,
			Detail: chatImageDetail(p.ImageURL.Detail),
		}
	}

	if p.VideoURL != nil {
		part.VideoURL = &VideoURL{
			URL:        p.VideoURL.URL,
			Processing: p.VideoURL.Processing,
		}
	}

	if p.File != nil {
		part.File = &File{
			FileID:   lo.FromPtr(p.File.FileID),
			FileData: lo.FromPtr(p.File.FileData),
			Filename: lo.FromPtr(p.File.Filename),
		}
	}

	if p.InputAudio != nil {
		part.InputAudio = chatInputAudio(p.InputAudio)
	}

	if p.Document != nil {
		part.Type = "file"
		part.File = &File{
			FileID:   p.Document.FileID,
			Filename: p.Document.Filename,
		}
		if strings.HasPrefix(p.Document.URL, "data:") {
			part.File.FileData = p.Document.URL
		}
		if part.File.Filename == "" && p.Document.MIMEType == "application/pdf" {
			part.File.Filename = "document.pdf"
		}
	}

	return part
}

func chatInputAudio(audio *llm.InputAudio) *InputAudio {
	if audio.URL == "" {
		return &InputAudio{Format: audio.Format, Data: audio.Data}
	}
	parsed := xurl.ParseDataURL(audio.URL)
	if parsed == nil || !parsed.IsBase64 || parsed.Data == "" {
		return nil
	}
	switch strings.ToLower(parsed.MediaType) {
	case "audio/wav", "audio/x-wav", "audio/wave":
		return &InputAudio{Format: "wav", Data: parsed.Data}
	case "audio/mpeg", "audio/mp3":
		return &InputAudio{Format: "mp3", Data: parsed.Data}
	default:
		return nil
	}
}

func validateChatDocumentParts(messages []llm.Message) error {
	for _, message := range messages {
		for _, part := range message.Content.MultipleContent {
			if part.InputAudio != nil && part.InputAudio.FileID != "" {
				return fmt.Errorf("%w: Chat Completions cannot represent an audio file_id; use Responses", transformer.ErrInvalidRequest)
			}
			if part.InputAudio != nil && part.InputAudio.URL != "" && chatInputAudio(part.InputAudio) == nil {
				return fmt.Errorf("%w: Chat Completions cannot represent an audio URL; use Responses", transformer.ErrInvalidRequest)
			}
			if part.ImageURL != nil && part.ImageURL.FileID != "" {
				return fmt.Errorf("%w: Chat Completions cannot represent an image file_id; use Responses", transformer.ErrInvalidRequest)
			}
			if part.Type != "document" || part.Document == nil {
				continue
			}
			if part.Document.FileID == "" && part.Document.URL != "" && !strings.HasPrefix(part.Document.URL, "data:") {
				return fmt.Errorf("%w: OpenAI Chat file inputs require file_id or a data URL in file_data", transformer.ErrInvalidRequest)
			}
		}
	}

	return nil
}

// normalizeContentPartType maps Responses-only text part types onto the plain
// "text" type used by Chat Completions. The Responses API distinguishes input
// from output text, but Chat Completions has a single text part type, and strict
// OpenAI-compatible upstreams reject the ones they do not know. Types that Chat
// Completions does understand (image_url, video_url, input_audio, ...) pass through.
func normalizeContentPartType(partType string) string {
	switch partType {
	case "input_text", "output_text":
		return "text"
	case "input_file":
		return "file"
	default:
		return partType
	}
}

// ToolChoiceFromLLM creates OpenAI ToolChoice from unified llm.ToolChoice.
func ToolChoiceFromLLM(tc *llm.ToolChoice) *ToolChoice {
	if tc == nil {
		return nil
	}

	choice := &ToolChoice{ToolChoice: tc.ToolChoice}

	if tc.NamedToolChoice != nil {
		choice.NamedToolChoice = lo.ToPtr(namedChatChoice(tc.NamedToolChoice.Type, tc.NamedToolChoice.Function.Name))

		// An allowed_tools choice nests its mode and tool subset; the plain
		// named shape would emit an empty function name and silently lift the
		// caller's restriction.
		if tc.NamedToolChoice.Type == "allowed_tools" {
			choice.ToolChoice = nil
			choice.AllowedTools = &AllowedTools{
				Mode: tc.ToolChoice,
				Tools: lo.Map(tc.Tools, func(o llm.ToolOption, _ int) NamedToolChoice {
					return namedChatChoice(o.Type, o.Name)
				}),
			}
		}
	}

	return choice
}

// ToolFromLLM creates OpenAI Tool from unified llm.Tool.
func ToolFromLLM(t llm.Tool) Tool {
	return Tool{
		Type: t.Type,
		Function: Function{
			Name:        t.Function.Name,
			Description: t.Function.Description,
			Parameters:  t.Function.Parameters,
			Strict:      t.Function.Strict,
		},
	}
}

// ToolCallFromLLM creates OpenAI ToolCall from unified llm.ToolCall.
func ToolCallFromLLM(tc llm.ToolCall) ToolCall {
	toolCall := ToolCall{
		ID:   tc.ID,
		Type: tc.Type,
		Function: FunctionCall{
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		},
		Index: tc.Index,
	}

	if custom := tc.ResponseCustomToolCall; custom != nil {
		toolCall.Type = "custom"
		toolCall.Custom = &CustomCall{Input: custom.Input}
		// Responses carries the original name on every input delta. Chat
		// clients concatenate deltas, so send it only with the identity.
		if tc.ID != "" || custom.CallID == "" {
			toolCall.Custom.Name = custom.Name
		}
	}

	if raw, ok := tc.TransformerMetadata[TransformerMetadataKeyGoogleThoughtSignature].(string); ok && raw != "" {
		toolCall.ExtraContent = &ToolCallExtraContent{
			Google: &ToolCallGoogleExtraContent{
				ThoughtSignature: raw,
			},
		}
	}

	if drop, _ := tc.TransformerMetadata[TransformerMetadataKeyMistralDropIndex].(bool); drop {
		toolCall.DropIndex = true
	}

	return toolCall
}

// ToLLMResponse converts OpenAI Response to unified llm.Response.
func (r *Response) ToLLMResponse() *llm.Response {
	if r == nil {
		return nil
	}

	resp := &llm.Response{
		ID:                r.ID,
		Object:            r.Object,
		Created:           r.Created,
		Model:             r.Model,
		SystemFingerprint: r.SystemFingerprint,
		ServiceTier:       r.ServiceTier,
	}

	// Convert choices
	resp.Choices = lo.Map(r.Choices, func(c Choice, _ int) llm.Choice {
		return c.ToLLMChoice()
	})

	// Convert usage
	if r.Usage != nil {
		resp.Usage = r.Usage.ToLLMUsage()
	}

	// Convert error
	if r.Error != nil {
		resp.Error = &llm.ResponseError{
			StatusCode: r.Error.StatusCode,
			Detail:     r.Error.Detail,
		}
	}

	// Store citations in TransformerMetadata if present
	if len(r.Citations) > 0 {
		if resp.TransformerMetadata == nil {
			resp.TransformerMetadata = make(map[string]any)
		}

		resp.TransformerMetadata[TransformerMetadataKeyCitations] = r.Citations
	}

	return resp
}

// normalizeUpstreamFinishReason maps OpenAI-compatible provider aliases at the
// upstream decode boundary. Zai/Zhipu use the word "sensitive" for a moderation
// block; downstream code only knows the standard "content_filter" terminal.
func normalizeUpstreamFinishReason(reason *string) *string {
	if reason == nil || *reason != "sensitive" {
		return reason
	}

	normalized := "content_filter"

	return &normalized
}

// ToLLMChoice converts OpenAI Choice to unified llm.Choice.
func (c Choice) ToLLMChoice() llm.Choice {
	choice := llm.Choice{
		Index:        c.Index,
		FinishReason: normalizeUpstreamFinishReason(c.FinishReason),
	}

	if c.Message != nil {
		msg := c.Message.ToLLMMessage()
		choice.Message = &msg
	}

	if c.Delta != nil {
		delta := c.Delta.ToLLMMessage()
		choice.Delta = &delta
	}

	choice.Logprobs = toLLMLogprobs(c.Logprobs)

	return choice
}

// toLLMLogprobs converts OpenAI Logprobs to unified llm.LogprobsContent.
func toLLMLogprobs(lp *Logprobs) *llm.LogprobsContent {
	if lp == nil {
		return nil
	}

	return &llm.LogprobsContent{
		Content: lo.Map(lp.Content, func(t TokenLogprob, _ int) llm.TokenLogprob {
			return llm.TokenLogprob{
				Token:   t.Token,
				Logprob: t.Logprob,
				Bytes:   t.Bytes,
				TopLogprobs: lo.Map(t.TopLogprobs, func(tl TopLogprob, _ int) llm.TopLogprob {
					return llm.TopLogprob{
						Token:   tl.Token,
						Logprob: tl.Logprob,
						Bytes:   tl.Bytes,
					}
				}),
			}
		}),
	}
}

// Responses accepts original image detail; Chat Completions uses high as the
// closest supported value. Preserve omission and every other client value.
func chatImageDetail(detail *string) *string {
	if detail != nil && *detail == "original" {
		return lo.ToPtr("high")
	}
	return detail
}

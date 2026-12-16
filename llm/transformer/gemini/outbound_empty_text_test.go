package gemini

import (
	"encoding/json"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
)

func TestGeminiStripsLeadingAnthropicBillingLine(t *testing.T) {
	const metadata = "x-anthropic-billing-header: synthetic"
	request := &llm.Request{APIFormat: llm.APIFormatAnthropicMessage, Messages: []llm.Message{
		{Role: "system", Content: llm.MessageContent{MultipleContent: []llm.MessageContentPart{
			{Type: "text", Text: lo.ToPtr(metadata)},
			{Type: "text", Text: lo.ToPtr(metadata + "\r\nkeep instructions")},
			{Type: "text", Text: lo.ToPtr("example\n" + metadata)},
		}}},
		{Role: "user", Content: llm.MessageContent{Content: lo.ToPtr(metadata)}},
	}}
	got := convertLLMToGeminiRequest(request)
	require.Len(t, got.SystemInstruction.Parts, 2)
	require.Equal(t, "keep instructions", got.SystemInstruction.Parts[0].Text)
	require.Equal(t, "example\n"+metadata, got.SystemInstruction.Parts[1].Text)
	require.Equal(t, metadata, got.Contents[0].Parts[0].Text)
	request.APIFormat = llm.APIFormatOpenAIChatCompletion
	require.Equal(t, metadata, convertLLMToGeminiRequest(request).SystemInstruction.Parts[0].Text)
}

// OpenAI clients send text parts with an empty string next to an image or a
// real prompt. An empty text part is serialized as `{}`, which Gemini rejects
// because a part must carry one data field, so it must not reach the upstream.
func TestOutboundTransformer_EmptyTextPartsAreDropped(t *testing.T) {
	outbound, err := NewOutboundTransformer("https://generativelanguage.googleapis.com", "test-key")
	require.NoError(t, err)

	result, err := outbound.TransformRequest(t.Context(), &llm.Request{
		Model: "gemini-2.5-flash",
		Messages: []llm.Message{
			{
				Role: "user",
				Content: llm.MessageContent{MultipleContent: []llm.MessageContentPart{
					{Type: "text", Text: lo.ToPtr("")},
					{Type: "text", Text: lo.ToPtr("hi")},
				}},
			},
		},
	})
	require.NoError(t, err)

	var req GenerateContentRequest
	require.NoError(t, json.Unmarshal(result.Body, &req))
	require.Len(t, req.Contents, 1)
	require.Len(t, req.Contents[0].Parts, 1)
	require.Equal(t, "hi", req.Contents[0].Parts[0].Text)
}

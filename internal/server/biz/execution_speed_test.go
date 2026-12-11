package biz

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestExecutionSpeedEvidence(t *testing.T) {
	require.Equal(t, "fast", requestedSpeedTier(llm.APIFormatOpenAIResponse, []byte(`{"model":"gpt-6.3-astra-fast"}`)))
	require.Empty(t, requestedSpeedTier(llm.APIFormatOpenAIResponse, []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"ultra"}}`)))
	require.Equal(t, "fast", requestedSpeedTier(llm.APIFormatOpenAIResponse, []byte(`{"service_tier":"priority"}`)))
	require.Equal(t, "ultrafast", requestedSpeedTier(llm.APIFormatOpenAIResponse, []byte(`{"model":"gpt-6.2-sol-ultrafast"}`)))
	require.Equal(t, "standard", requestedSpeedTier(llm.APIFormatOpenAIChatCompletion, []byte(`{"model":"gpt-6.2-sol-fast","service_tier":"default"}`)))
	require.Empty(t, requestedSpeedTier(llm.APIFormatOpenAIChatCompletion, []byte(`{"model":"breakfast","reasoning_effort":"xhigh"}`)))
	require.Equal(t, "fast", requestedSpeedTier(llm.APIFormatAnthropicMessage, []byte(`{"speed":"fast"}`)))
	require.Empty(t, reportedSpeedTier(llm.APIFormatAnthropicMessage, []byte(`{"usage":{"service_tier":"priority"}}`), false))

	aggregate := []byte(`{"service_tier":"priority"}`)
	chunks := []*httpclient.StreamEvent{
		{Data: []byte(`{"type":"response.output_text.delta","delta":"fast"}`)},
	}
	require.Empty(t, executionResponseTier(llm.APIFormatOpenAIResponse, aggregate, chunks))
	chunks = append(chunks,
		&httpclient.StreamEvent{Data: []byte(`{"type":"response.created","response":{"service_tier":"auto"}}`)},
		&httpclient.StreamEvent{Data: []byte(`{"type":"response.completed","response":{"service_tier":"default"}}`)},
		&httpclient.StreamEvent{Data: []byte("[DONE]")},
	)
	require.Equal(t, "standard", executionResponseTier(llm.APIFormatOpenAIResponse, aggregate, chunks))
	require.Equal(t, "fast", executionResponseTier(llm.APIFormatOpenAIChatCompletion, aggregate, nil))
}

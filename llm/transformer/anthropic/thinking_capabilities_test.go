package anthropic

import (
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
)

func TestConvertedClaudeThinkingCapabilities(t *testing.T) {
	for _, tc := range []struct {
		model    string
		effort   string
		thinking string
		output   string
	}{
		{"claude-opus-4-5-20251101", "max", "enabled", "high"},
		{"claude-sonnet-4-5", "xhigh", "enabled", ""},
		{"claude-haiku-4-5", "high", "enabled", ""},
		{"claude-opus-4-6", "xhigh", "adaptive", "max"},
		{"claude-mythos-preview", "xhigh", "adaptive", "max"},
		{"claude-fable-5", "none", "adaptive", "low"},
		{"claude-fable-5-2", "none", "adaptive", "low"},
		{"claude-mythos-5-2", "none", "adaptive", "low"},
		{"us.anthropic.claude-fable-5-2-20261110", "high", "adaptive", "high"},
		{"claude-opus-5-6", "none", "adaptive", "low"},
		{"claude-sonnet-5-6", "none", "adaptive", "low"},
		{"anthropic/claude-sonnet-5-6", "xhigh", "adaptive", "xhigh"},
		{"global.anthropic.claude-opus-5-6", "max", "adaptive", "max"},
		{"claude-opus-5-5", "none", "adaptive", "low"},
		{"claude-sonnet-5-5", "none", "between_tools", "low"},
		{"claude-haiku-5-5", "max", "adaptive", "max"},
		{"claude-haiku-5-5", "none", "disabled", "low"},
	} {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			src := &llm.Request{
				APIFormat: llm.APIFormatOpenAIResponse, Model: tc.model, ReasoningEffort: tc.effort,
				MaxTokens: lo.ToPtr(int64(8192)), Temperature: lo.ToPtr(0.7), TopP: lo.ToPtr(0.9),
			}
			dst := convertToAnthropicRequestWithConfig(src, &Config{Type: PlatformDirect})
			require.Equal(t, tc.thinking, dst.Thinking.Type)
			if tc.output == "" {
				require.Nil(t, dst.OutputConfig)
			} else {
				require.Equal(t, tc.output, dst.OutputConfig.Effort)
			}
			if tc.thinking == "enabled" {
				require.Equal(t, int64(8191), dst.Thinking.BudgetTokens)
			}
			require.Nil(t, dst.Temperature)
			require.Nil(t, dst.TopP)
			require.Equal(t, 0.7, *src.Temperature)
			require.Equal(t, tc.effort, src.ReasoningEffort)
		})
	}
}

func TestConvertedClaudeThinkingKeepsNativeAndUnknownContracts(t *testing.T) {
	src := &llm.Request{
		Model: "claude-opus-4-5", ReasoningEffort: "max", Temperature: lo.ToPtr(0.7),
		TransformerMetadata: map[string]any{
			TransformerMetadataKeyThinkingType: "adaptive", TransformerMetadataKeyOutputConfigEffort: "max",
		},
	}
	dst := convertToAnthropicRequestWithConfig(src, &Config{Type: PlatformDirect})
	require.Equal(t, "adaptive", dst.Thinking.Type)
	require.Equal(t, "max", dst.OutputConfig.Effort)
	require.Equal(t, 0.7, *dst.Temperature)

	src.TransformerMetadata = nil
	src.APIFormat = llm.APIFormatOpenAIChatCompletion
	src.Model = "claude-opus-5-7"
	dst = convertToAnthropicRequestWithConfig(src, &Config{Type: PlatformDirect})
	require.Equal(t, "max", dst.OutputConfig.Effort)
	require.NotNil(t, dst.Temperature)

	src.Model = "claude-opus-4-5"
	dst = convertToAnthropicRequestWithConfig(src, &Config{Type: PlatformDeepSeek})
	require.Equal(t, "max", dst.OutputConfig.Effort)
	require.NotNil(t, dst.Temperature)
}

func TestConvertedClaudeBudgetAndSourceDefaults(t *testing.T) {
	src := &llm.Request{
		APIFormat: llm.APIFormatOpenAIChatCompletion, Model: "claude-haiku-5-5", ReasoningBudget: lo.ToPtr(int64(40000)),
	}
	dst := convertToAnthropicRequestWithConfig(src, &Config{Type: PlatformDirect})
	require.Equal(t, "adaptive", dst.Thinking.Type)
	require.Zero(t, dst.Thinking.BudgetTokens)
	require.Equal(t, "xhigh", dst.OutputConfig.Effort)
	require.Equal(t, int64(40000), *src.ReasoningBudget)
	for _, model := range []string{"claude-haiku-5-5", "claude-haiku-5-5-20261001", "claude-opus-5-5", "claude-opus-5-6", "claude-sonnet-5-6"} {
		require.Equal(t, "medium", defaultAnthropicReasoningEffort(model))
	}
	require.Equal(t, "high", defaultAnthropicReasoningEffort("claude-haiku-5-6"))
}

func TestHaiku55ConvertedForcedToolKeepsAdaptiveThinking(t *testing.T) {
	src := &llm.Request{APIFormat: llm.APIFormatOpenAIResponse, Model: "claude-haiku-5-5", ReasoningEffort: "max", ToolChoice: &llm.ToolChoice{ToolChoice: lo.ToPtr("required")}, Tools: []llm.Tool{{Type: "function", Function: llm.Function{Name: "calculate"}}}}
	dst := convertToAnthropicRequestWithConfig(src, &Config{Type: PlatformDirect})
	require.Equal(t, "adaptive", dst.Thinking.Type)
	require.Equal(t, "max", dst.OutputConfig.Effort)
	require.Equal(t, "any", dst.ToolChoice.Type)
}

func TestHaiku55NativeSamplingAndThinkingStayExplicit(t *testing.T) {
	src := &llm.Request{APIFormat: llm.APIFormatAnthropicMessage, Model: "claude-haiku-5-5", TopP: lo.ToPtr(0.99), TransformerMetadata: map[string]any{TransformerMetadataKeyThinkingType: "disabled", TransformerMetadataKeyOutputConfigEffort: "high"}}
	dst := convertToAnthropicRequestWithConfig(src, &Config{Type: PlatformDirect})
	require.Equal(t, "disabled", dst.Thinking.Type)
	require.Equal(t, "high", dst.OutputConfig.Effort)
	require.Equal(t, 0.99, *dst.TopP)
	require.Nil(t, dst.Temperature)
}

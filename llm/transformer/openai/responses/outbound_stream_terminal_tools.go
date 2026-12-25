package responses

import (
	"encoding/json"
	"strings"

	"github.com/looplj/axonhub/llm"
)

// Some relays provide their entire call list only on response.completed.
// Recover a complete, unambiguous batch before finish_reason. If the stream
// already started a call, its deltas own the call list.
func (s *responsesOutboundStream) recoverTerminalTools(base *llm.Response, response *Response) {
	if len(s.state.toolCalls) != 0 || response == nil || response.Error != nil || response.IncompleteDetails != nil ||
		(response.Status != nil && *response.Status != "completed") {
		return
	}
	seen := make(map[string]bool)
	var calls []llm.ToolCall
	for _, item := range response.Output {
		if item.Type != "function_call" && item.Type != "custom_tool_call" {
			continue
		}
		if strings.TrimSpace(item.CallID) == "" || strings.TrimSpace(item.Name) == "" || seen[item.CallID] ||
			(item.Status != nil && *item.Status != "completed") || len(item.EncryptedFunctionArgs) > 0 {
			return
		}
		seen[item.CallID] = true
		call := llm.ToolCall{ID: item.CallID, Index: len(calls), Async: item.Async}
		if item.Type == "function_call" {
			if !strings.HasPrefix(strings.TrimSpace(item.Arguments), "{") || !json.Valid([]byte(item.Arguments)) {
				return
			}
			call.Type = llm.ToolTypeFunction
			call.Function = llm.FunctionCall{Name: item.Name, Namespace: item.Namespace, Arguments: item.Arguments}
		} else {
			if item.Input == nil {
				return
			}
			call.Type = llm.ToolTypeResponsesCustomTool
			call.TransformerMetadata = customToolItemMetadata(item.ID)
			call.ResponseCustomToolCall = &llm.ResponseCustomToolCall{CallID: item.CallID, Name: item.Name, Input: *item.Input}
		}
		calls = append(calls, call)
	}
	if len(calls) == 0 {
		return
	}
	for i := range calls {
		s.state.toolCalls[calls[i].ID] = &calls[i]
		s.state.toolCallIndex[calls[i].ID] = i
	}
	recovered := *base
	recovered.Choices = []llm.Choice{{Index: 0, Delta: &llm.Message{ToolCalls: calls}}}
	s.enqueue(&recovered)
}

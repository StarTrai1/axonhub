package responses

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestResponsesTerminalOnlyTools(t *testing.T) {
	const function = `{"type":"function_call","id":"fc_1","namespace":"clock","name":"read","arguments":"{\"n\":9007199254740993}","call_id":"c1","status":"completed"}`
	const custom = `{"type":"custom_tool_call","id":"ct_1","name":"edit","input":"  hello\n","call_id":"c2"}`
	for _, tc := range []struct {
		name, status, output string
		started              bool
		count                int
	}{
		{"parallel calls", "completed", function + "," + custom, false, 2},
		{"already streamed", "completed", function, true, 1},
		{"duplicate", "completed", function + "," + function, false, 0},
		{"truncated", "incomplete", custom, false, 0},
		{"failed", "failed", function, false, 0},
		{"ambiguous", "completed", function + `,{"type":"custom_tool_call","name":"edit","input":"partial"}`, false, 0},
		{"broken arguments", "completed", `{"type":"function_call","name":"run","call_id":"c1","arguments":"{"}`, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []*httpclient.StreamEvent
			if tc.started {
				events = append(events, &httpclient.StreamEvent{Data: []byte(`{"type":"response.output_item.added","item":` + function + `}`)})
			}
			terminal := fmt.Sprintf(`{"type":"response.completed","response":{"id":"r","status":%q,"output":[%s],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}}`, tc.status, tc.output)
			events = append(events, &httpclient.StreamEvent{Data: []byte(terminal)})
			s := newResponsesOutboundStream(streams.SliceStream(events))
			defer s.Close()
			var calls []llm.ToolCall
			var finish string
			usage := 0
			for s.Next() {
				chunk := s.Current()
				if chunk.Usage != nil {
					usage++
				}
				for _, choice := range chunk.Choices {
					if choice.Delta != nil && len(choice.Delta.ToolCalls) > 0 {
						require.Empty(t, finish)
						calls = append(calls, choice.Delta.ToolCalls...)
					}
					if choice.FinishReason != nil {
						finish = *choice.FinishReason
					}
				}
			}
			require.NoError(t, s.Err())
			require.Len(t, calls, tc.count)
			require.Equal(t, 1, usage)
			if tc.count > 0 {
				require.Equal(t, "tool_calls", finish)
			}
			if tc.count == 2 {
				require.Equal(t, "clock", calls[0].Function.Namespace)
				require.Equal(t, `{"n":9007199254740993}`, calls[0].Function.Arguments)
				require.Equal(t, 1, calls[1].Index)
				require.Equal(t, "  hello\n", calls[1].ResponseCustomToolCall.Input)
			}
		})
	}
}

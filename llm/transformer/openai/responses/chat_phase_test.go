package responses

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

func TestChatAssistantPhase(t *testing.T) {
	chat, err := openai.NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	inbound := NewInboundTransformer()
	for _, tc := range []struct{ finish, fields, want string }{
		{"stop", "", "final_answer"},
		{"length", "", ""},
		{"stop", `,"phase":"commentary"`, "commentary"},
		{"tool_calls", `,"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]`, "commentary"},
	} {
		t.Run(tc.finish+"/"+tc.want, func(t *testing.T) {
			message := `{"role":"assistant","content":"hello"` + tc.fields + `}`
			body := `{"object":"chat.completion","choices":[{"message":` + message + `,"finish_reason":"` + tc.finish + `"}]}`
			resp, err := chat.TransformResponse(t.Context(), &httpclient.Response{Body: []byte(body)})
			require.NoError(t, err)
			result, err := inbound.TransformResponse(t.Context(), resp)
			require.NoError(t, err)
			item := gjson.GetBytes(result.Body, `output.#(type=="message")`)
			require.True(t, item.Exists())
			require.Equal(t, tc.want, item.Get("phase").String())

			finalDelta := "{}"
			if tc.finish == "tool_calls" {
				message = `{"role":"assistant","content":"hello"}`
				finalDelta = `{"role":"assistant"` + tc.fields + `}`
			}
			chunks := []*httpclient.StreamEvent{
				{Data: []byte(`{"object":"chat.completion.chunk","choices":[{"delta":` + message + `}]}`)},
				{Data: []byte(`{"object":"chat.completion.chunk","choices":[{"delta":` + finalDelta + `,"finish_reason":"` + tc.finish + `"}]}`)},
				{Data: []byte("[DONE]")},
			}
			stream, err := chat.TransformStream(t.Context(), nil, streams.SliceStream(chunks))
			require.NoError(t, err)
			wire, err := inbound.TransformStream(t.Context(), stream)
			require.NoError(t, err)
			events, err := streams.All(wire)
			require.NoError(t, err)
			var done, terminal bool
			for _, event := range events {
				data := gjson.ParseBytes(event.Data)
				switch data.Get("type").String() {
				case "response.output_item.done":
					if data.Get("item.type").String() == "message" {
						done = true
						require.Equal(t, tc.want, data.Get("item.phase").String())
					}
				case "response.completed", "response.incomplete":
					terminal = true
					require.Equal(t, tc.want, data.Get(`response.output.#(type=="message").phase`).String())
				}
			}
			require.True(t, done && terminal)
		})
	}
}

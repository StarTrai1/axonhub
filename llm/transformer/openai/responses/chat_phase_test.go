package responses

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

func TestChatFlatCustomToolToResponses(t *testing.T) {
	const declaration = `{"type":"custom","name":"edit","description":"Write a patch","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}}`
	const choice = `{"type":"custom","name":"edit"}`
	chat, err := openai.NewInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body:    []byte(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"edit"}],"tools":[` + declaration + `,{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}],"tool_choice":` + choice + `}`),
	})
	require.NoError(t, err)
	outbound, err := NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	wire, err := outbound.TransformRequest(t.Context(), chat)
	require.NoError(t, err)
	require.JSONEq(t, declaration, gjson.GetBytes(wire.Body, "tools.0").Raw)
	require.Equal(t, "read", gjson.GetBytes(wire.Body, "tools.1.name").String())
	require.JSONEq(t, choice, gjson.GetBytes(wire.Body, "tool_choice").Raw)
}

func TestChatPlaceholderResponseID(t *testing.T) {
	inbound := NewInboundTransformer()
	seen := map[string]bool{}
	for _, id := range []string{"", "chatcmpl", "resp_chatcmpl", "chatcmpl"} {
		response := &llm.Response{APIFormat: llm.APIFormatOpenAIChatCompletion, ID: id}
		got := convertToResponsesAPIResponse(response).ID
		require.NotEmpty(t, got)
		require.NotEqual(t, id, got)
		require.False(t, seen[got])
		seen[got] = true
		require.Equal(t, id, response.ID)
	}
	require.Equal(t, "chatcmpl-real", translatedResponseID(&llm.Response{APIFormat: llm.APIFormatOpenAIChatCompletion, ID: "chatcmpl-real"}))
	require.Equal(t, "chatcmpl", translatedResponseID(&llm.Response{APIFormat: llm.APIFormatOpenAIResponse, ID: "chatcmpl"}))

	chat, err := openai.NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	chunks := []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"chatcmpl","object":"chat.completion.chunk","choices":[{"delta":{"content":"ok"}}]}`)},
		{Data: []byte(`{"id":"chatcmpl","object":"chat.completion.chunk","choices":[{"delta":{},"finish_reason":"stop"}]}`)},
		{Data: []byte("[DONE]")},
	}
	stream, err := chat.TransformStream(t.Context(), nil, streams.SliceStream(chunks))
	require.NoError(t, err)
	wire, err := inbound.TransformStream(t.Context(), stream)
	require.NoError(t, err)
	events, err := streams.All(wire)
	require.NoError(t, err)
	var ids []string
	for _, event := range events {
		if id := gjson.GetBytes(event.Data, "response.id"); id.Exists() {
			ids = append(ids, id.String())
		}
	}
	require.Len(t, ids, 3)
	require.NotEmpty(t, ids[0])
	require.NotEqual(t, "chatcmpl", ids[0])
	require.Equal(t, []string{ids[0], ids[0], ids[0]}, ids)
}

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

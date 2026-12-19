package responses

import (
	"net/http"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

func TestChatNestedCustomToolReplay(t *testing.T) {
	const custom = `{"type":"custom","custom":{"name":"edit","description":"Patch","format":{"type":"grammar","grammar":{"syntax":"regex","definition":"[a-z]+"}}}}`
	const choice = `{"type":"custom","custom":{"name":"edit"}}`
	const call = `{"type":"custom","id":"call_1","index":0,"custom":{"name":"edit","input":"a\n+b"}}`
	body := []byte(`{"model":"example","messages":[{"role":"user","content":"change"},{"role":"assistant","content":null,"tool_calls":[` + call + `]},{"role":"tool","tool_call_id":"call_1","content":"ok"}],"tools":[` + custom + `],"tool_choice":` + choice + `}`)
	in := openai.NewInboundTransformer()
	request, err := in.TransformRequest(t.Context(), &httpclient.Request{Body: body, Headers: http.Header{"Content-Type": {"application/json"}}})
	require.NoError(t, err)
	chat, err := openai.NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	same, err := chat.TransformRequest(t.Context(), request)
	require.NoError(t, err)
	require.JSONEq(t, custom, gjson.GetBytes(same.Body, "tools.0").Raw)
	require.JSONEq(t, choice, gjson.GetBytes(same.Body, "tool_choice").Raw)
	require.JSONEq(t, call, gjson.GetBytes(same.Body, "messages.1.tool_calls.0").Raw)

	out, err := NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	wire, err := out.TransformRequest(t.Context(), request)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"custom","name":"edit","description":"Patch","format":{"type":"grammar","syntax":"regex","definition":"[a-z]+"}}`, gjson.GetBytes(wire.Body, "tools.0").Raw)
	require.JSONEq(t, `{"type":"custom","name":"edit"}`, gjson.GetBytes(wire.Body, "tool_choice").Raw)
	require.Equal(t, "a\n+b", gjson.GetBytes(wire.Body, `input.#(type=="custom_tool_call").input`).String())
	require.Equal(t, "call_1", gjson.GetBytes(wire.Body, `input.#(type=="custom_tool_call_output").call_id`).String())

	reply, err := out.TransformResponse(t.Context(), &httpclient.Response{StatusCode: 200, Body: []byte(`{"id":"resp_1","object":"response","model":"example","status":"completed","output":[{"type":"custom_tool_call","id":"ctc_1","call_id":"call_1","name":"edit","input":"a\n+b"}]}`)})
	require.NoError(t, err)
	result, err := in.TransformResponse(t.Context(), reply)
	require.NoError(t, err)
	require.JSONEq(t, call, gjson.GetBytes(result.Body, "choices.0.message.tool_calls.0").Raw)
}

func TestChatCustomToolStreamInput(t *testing.T) {
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"id":"chat_1","object":"chat.completion.chunk","model":"example","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":2,"type":"custom","id":"call_1","custom":{"name":"edit","input":"a\n"}}]}}]}`)},
		{Data: []byte(`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"custom":{"input":"+b"}}]}}]}`)},
		{Data: []byte(`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)},
		{Data: []byte("[DONE]")},
	}
	chat, err := openai.NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	converted, err := chat.TransformStream(t.Context(), nil, streams.SliceStream(events))
	require.NoError(t, err)
	chunks, err := streams.All(converted)
	require.NoError(t, err)
	first := chunks[0].Choices[0].Delta.ToolCalls[0].ResponseCustomToolCall
	require.NotNil(t, first)
	downstream, err := NewInboundTransformer().TransformStream(t.Context(), streams.SliceStream(chunks))
	require.NoError(t, err)
	frames, err := streams.All(downstream)
	require.NoError(t, err)
	var input, final string
	for _, frame := range frames {
		switch gjson.GetBytes(frame.Data, "type").Str {
		case "response.custom_tool_call_input.delta":
			input += gjson.GetBytes(frame.Data, "delta").Str
		case "response.output_item.done":
			require.Equal(t, "call_1", gjson.GetBytes(frame.Data, "item.call_id").Str)
			final = gjson.GetBytes(frame.Data, "item.input").Str
		}
	}
	require.Equal(t, "a\n+b", input)
	require.Equal(t, input, final)
	require.Equal(t, "a\n", first.Input)
	require.Equal(t, llm.ToolTypeResponsesCustomTool, chunks[0].Choices[0].Delta.ToolCalls[0].Type)
	body, meta, err := openai.AggregateStreamChunks(t.Context(), events, openai.DefaultTransformChunk)
	require.NoError(t, err)
	require.True(t, meta.Completed)
	require.JSONEq(t, `{"type":"custom","id":"call_1","index":0,"custom":{"name":"edit","input":"a\n+b"}}`, gjson.GetBytes(body, "choices.0.message.tool_calls.0").Raw)
}

func TestChatCustomToolLateIdentity(t *testing.T) {
	fragment := func(id, name, input string) *llm.Response {
		return &llm.Response{Choices: []llm.Choice{{Delta: &llm.Message{ToolCalls: []llm.ToolCall{{
			ID:                     id,
			Type:                   llm.ToolTypeResponsesCustomTool,
			ResponseCustomToolCall: &llm.ResponseCustomToolCall{Name: name, Input: input},
		}}}}}}
	}
	finish := &llm.Response{Choices: []llm.Choice{{FinishReason: lo.ToPtr("tool_calls")}}}
	for _, id := range []string{"", "call_2"} {
		chunks := []*llm.Response{fragment("", "", "a"), fragment(id, "edit", "b"), finish}
		downstream, err := NewInboundTransformer().TransformStream(t.Context(), streams.SliceStream(chunks))
		require.NoError(t, err)
		frames, err := streams.All(downstream)
		if id == "" {
			require.ErrorContains(t, err, "missing custom tool")
			continue
		}
		require.NoError(t, err)
		var input string
		for _, frame := range frames {
			if gjson.GetBytes(frame.Data, "type").Str == "response.custom_tool_call_input.delta" {
				input += gjson.GetBytes(frame.Data, "delta").Str
			}
		}
		require.Equal(t, "ab", input)
	}
}

func TestResponsesCustomStreamToChat(t *testing.T) {
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"type":"response.created","response":{"id":"resp_1","object":"response","model":"example","status":"in_progress","output":[]}}`)},
		{Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"ct_1","call_id":"call_1","name":"edit","input":""}}`)},
		{Data: []byte(`{"type":"response.custom_tool_call_input.delta","output_index":0,"item_id":"ct_1","delta":"a\n"}`)},
		{Data: []byte(`{"type":"response.custom_tool_call_input.done","output_index":0,"item_id":"ct_1","input":"a\n+b"}`)},
		{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"custom_tool_call","id":"ct_1","call_id":"call_1","name":"edit","input":"a\n+b","status":"completed"}}`)},
		{Data: []byte(`{"type":"response.completed","response":{"id":"resp_1","object":"response","model":"example","status":"completed","output":[]}}`)},
	}
	out, err := NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	unified, err := out.TransformStream(t.Context(), nil, streams.SliceStream(events))
	require.NoError(t, err)
	chat, err := openai.NewInboundTransformer().TransformStream(t.Context(), unified)
	require.NoError(t, err)
	frames, err := streams.All(chat)
	require.NoError(t, err)
	var id, name, input string
	for _, frame := range frames {
		call := gjson.GetBytes(frame.Data, "choices.0.delta.tool_calls.0")
		if !call.Exists() {
			continue
		}
		require.False(t, call.Get("function").Exists())
		id += call.Get("id").Str
		name += call.Get("custom.name").Str
		input += call.Get("custom.input").Str
	}
	require.Equal(t, "call_1", id)
	require.Equal(t, "edit", name)
	require.Equal(t, "a\n+b", input)
}

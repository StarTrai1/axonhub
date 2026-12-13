package responses

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

func TestAstra63MigratesOrderedSettings(t *testing.T) {
	const body = `{"model":"gpt-6.3-astra","service_tier":"ultrafast","reasoning":{"mode":"pro","effort":"max","summary":"auto"},
		"prompt_cache_retention":"24h","prompt_cache_options":{"ttl":"12h"},"input":[
		{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque"},
		{"type":"configuration_update","reasoning":{"mode":"pro","effort":"none"},"service_tier":"ultrafast","future":true},
		{"type":"message","role":"user","content":"continue"}]}`
	raw := &httpclient.Request{Body: []byte(body)}
	request, err := NewInboundTransformer().TransformRequest(t.Context(), raw)
	require.NoError(t, err)
	request.RawRequest = raw
	out, err := NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	wire, err := out.TransformRequest(t.Context(), request)
	require.NoError(t, err)
	require.False(t, out.AllowPassThroughBody(t.Context(), request, wire))
	result := gjson.ParseBytes(wire.Body)
	require.JSONEq(t, `{"effort":"max","summary":"auto"}`, result.Get("reasoning").Raw)
	require.Equal(t, "fast", result.Get("service_tier").String())
	require.Equal(t, "12h", result.Get("prompt_cache_options.ttl").String())
	require.False(t, result.Get("prompt_cache_retention").Exists())
	require.Equal(t, "opaque", result.Get("input.0.encrypted_content").String())
	require.JSONEq(t, `{"type":"configuration_update","reasoning":{"effort":"low"},"service_tier":"fast","future":true}`, result.Get("input.1").Raw)
	require.Equal(t, "user", result.Get("input.2.role").String())
	require.Equal(t, body, string(raw.Body))
	request.RawRequest = wire
	require.True(t, out.AllowPassThroughBody(t.Context(), request, wire))
}

func TestAstra63PersistentReasoningAndMedia(t *testing.T) {
	const body = `{"model":"gpt-6.3-astra","reasoning":{"effort":"high","experimental":{"persistent":{"deadline":"24h"}}},
		"tools":[{"type":"clock"},{"type":"video_read","execution":"client"}],
		"input":[{"role":"user","content":[
			{"type":"input_audio","file_id":"file_audio"},
			{"type":"input_audio","audio_url":"data:audio/mpeg;base64,AA=="},
			{"type":"input_video_reference","execution":"server","file_id":"file_video"},
			{"type":"input_video_reference","execution":"client","video_id":"local"},
			{"type":"input_text","text":"describe"}]},
			{"type":"video_metadata_call","id":"v_1","call_id":"c_1","execution":"client","video_id":"local"},
			{"type":"video_metadata_call_output","call_id":"c_1","execution":"client","output":{"duration_seconds":5}},
			{"type":"video_read_call","id":"v_2","call_id":"c_2","execution":"client","video_id":"local","start_seconds":1},
			{"type":"video_read_call_output","call_id":"c_2","execution":"client","output":{"frames":[]}}]}`
	raw := &httpclient.Request{Body: []byte(body)}
	request, err := NewInboundTransformer().TransformRequest(t.Context(), raw)
	require.NoError(t, err)
	request.RawRequest = raw
	request.ProviderExtensions = llm.CloneProviderExtensions(request.ProviderExtensions)
	out, err := NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	wire, err := out.TransformRequest(t.Context(), request)
	require.NoError(t, err)
	require.False(t, out.AllowPassThroughBody(t.Context(), request, wire))
	got := gjson.ParseBytes(wire.Body)
	want := gjson.Parse(body)
	require.False(t, got.Get("reasoning.effort").Exists())
	require.Equal(t, "24h", got.Get("reasoning.experimental.persistent.deadline").String())
	for _, path := range []string{"tools", "input.0.content", "input.1", "input.2", "input.3", "input.4"} {
		require.JSONEq(t, want.Get(path).Raw, got.Get(path).Raw, path)
	}
	require.Equal(t, body, string(raw.Body))
}

func TestAstra63VideoCallReturnAndAggregation(t *testing.T) {
	const call = `{"type":"video_read_call","id":"v_2","call_id":"c_2","execution":"client","video_id":"local","start_seconds":1,"frames":{"fps":2},"status":"completed"}`
	const reply = `{"id":"resp_video","model":"gpt-6.3-astra","object":"response","status":"completed","output":[` + call + `]}`
	out, err := NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	response, err := out.TransformResponse(t.Context(), &httpclient.Response{Body: []byte(reply)})
	require.NoError(t, err)
	wire, err := NewInboundTransformer().TransformResponse(t.Context(), response)
	require.NoError(t, err)
	require.JSONEq(t, call, gjson.GetBytes(wire.Body, "output.0").Raw)

	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":` + call + `}`)},
		{Data: []byte(`{"type":"response.completed","response":` + reply + `}`)},
	}
	stream, err := out.TransformStream(t.Context(), nil, streams.SliceStream(events))
	require.NoError(t, err)
	inbound, err := NewInboundTransformer().TransformStream(t.Context(), stream)
	require.NoError(t, err)
	chunks, err := streams.All(inbound)
	require.NoError(t, err)
	require.NotEmpty(t, chunks)
	require.JSONEq(t, call, gjson.GetBytes(chunks[0].Data, "item").Raw)
	aggregate, meta, err := AggregateStreamChunks(t.Context(), chunks)
	require.NoError(t, err)
	require.True(t, meta.Completed)
	require.JSONEq(t, "["+call+"]", gjson.GetBytes(aggregate, "output").Raw)
}

func TestAstra63CompactMigratesLegacySettings(t *testing.T) {
	body := []byte(`{"model":"gpt-6.3-astra","service_tier":"ultrafast","prompt_cache_retention":"24h","input":[{"role":"user","content":"start"},{"type":"configuration_update","reasoning":{"mode":"pro","effort":"minimal"}}]}`)
	request, err := NewCompactInboundTransformer().TransformRequest(t.Context(), &httpclient.Request{Body: body})
	require.NoError(t, err)
	out, err := NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	wire, err := out.TransformRequest(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "fast", gjson.GetBytes(wire.Body, "service_tier").String())
	require.Equal(t, "30m", gjson.GetBytes(wire.Body, "prompt_cache_options.ttl").String())
	require.JSONEq(t, `{"effort":"low"}`, gjson.GetBytes(wire.Body, "input.1.reasoning").Raw)
}

func TestAstra63SnapshotPreservesIDAndInlineAudio(t *testing.T) {
	const model = "gpt-6.3-astra-2026-12-11"
	body := []byte(`{"model":"` + model + `","temperature":0.7,"top_p":0.2,"reasoning":{"effort":"minimal"},"input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"format":"mp3","data":"AA=="}}]}]}`)
	raw := &httpclient.Request{Body: body}
	req, err := NewInboundTransformer().TransformRequest(t.Context(), raw)
	require.NoError(t, err)
	req.RawRequest = raw
	out, err := NewOutboundTransformer("https://example.test/v1", "synthetic")
	require.NoError(t, err)
	wire, err := out.TransformRequest(t.Context(), req)
	require.NoError(t, err)
	require.False(t, out.AllowPassThroughBody(t.Context(), req, wire))
	got := gjson.ParseBytes(wire.Body)
	require.Equal(t, model, got.Get("model").String())
	require.Equal(t, "low", got.Get("reasoning.effort").String())
	require.False(t, got.Get("temperature").Exists())
	require.False(t, got.Get("top_p").Exists())
	require.Equal(t, "data:audio/mpeg;base64,AA==", got.Get("input.0.content.0.audio_url").String())
}

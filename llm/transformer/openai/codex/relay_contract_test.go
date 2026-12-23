package codex

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestRelayResponsesContractLiftsLiteToolsWithoutChangingHistory(t *testing.T) {
	body := []byte(`{"model":"gpt-6.1-sol","input":[{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{"offset":{"minimum":9007199254740993}}}}]},{"type":"namespace","name":"clock","tools":[{"type":"function","name":"sleep"}]}]},{"type":"message","role":"developer","content":"keep this instruction"},{"type":"function_call","namespace":"functions","name":"read","call_id":"call_1","arguments":"{\"offset\":9007199254740993}"},{"type":"function_call_output","call_id":"call_1","output":"original result"},{"type":"compaction","id":"cmp_native","encrypted_content":"opaque-state"}],"reasoning":{"effort":"high","context":"all_turns"},"parallel_tool_calls":false}`)
	original := string(body)
	request := &httpclient.Request{Body: body, JSONBody: body, Headers: http.Header{responses.ResponsesLiteHeader: {"true"}}}
	relay := &OutboundTransformer{}
	result := relay.normalizeResponsesContract(request)
	require.Equal(t, original, string(request.Body))
	require.Equal(t, result.Body, result.JSONBody)
	require.Equal(t, "read", gjson.GetBytes(result.Body, "tools.0.name").String())
	require.Equal(t, "clock", gjson.GetBytes(result.Body, "tools.1.name").String())
	require.Equal(t, "9007199254740993", gjson.GetBytes(result.Body, "tools.0.parameters.properties.offset.minimum").Raw)
	require.Equal(t, "keep this instruction", gjson.GetBytes(result.Body, "input.0.content").String())
	require.False(t, gjson.GetBytes(result.Body, "input.1.namespace").Exists())
	require.Equal(t, "original result", gjson.GetBytes(result.Body, "input.2.output").String())
	require.Equal(t, "opaque-state", gjson.GetBytes(result.Body, "input.3.encrypted_content").String())
	require.False(t, gjson.GetBytes(result.Body, "reasoning.context").Exists())
	require.Equal(t, "high", gjson.GetBytes(result.Body, "reasoning.effort").String())
	require.Equal(t, gjson.False, gjson.GetBytes(result.Body, "parallel_tool_calls").Type)
	require.Equal(t, result.Body, relay.normalizeResponsesContract(result).Body)
	official := &OutboundTransformer{official: true}
	require.Same(t, request, official.normalizeResponsesContract(request))
}

func TestRelayResponsesContractUserOnlyProbe(t *testing.T) {
	request := &httpclient.Request{Body: []byte(`{"model":"future-codex","input":[{"role":"user","content":"hello"}],"tool_choice":"auto"}`)}
	result := (&OutboundTransformer{}).normalizeResponsesContract(request)
	require.Equal(t, gjson.String, gjson.GetBytes(result.Body, "instructions").Type)
	require.Equal(t, "[]", gjson.GetBytes(result.Body, "tools").Raw)
	require.True(t, gjson.GetBytes(result.Body, "parallel_tool_calls").Bool())
	require.Equal(t, "auto", gjson.GetBytes(result.Body, "tool_choice").String())
}

func TestRelayResponsesContractKeepsOtherEndpoints(t *testing.T) {
	for _, kind := range []llm.RequestType{llm.RequestTypeAlphaSearch, llm.RequestTypeCompact} {
		request := &httpclient.Request{RequestType: string(kind), Body: []byte(`{"model":"gpt-6-astra","input":[]}`)}
		require.Same(t, request, (&OutboundTransformer{}).normalizeResponsesContract(request))
	}
}

func TestRelayToolDeclarationsMergeNamespaceUpdates(t *testing.T) {
	body := []byte(`{"tools":[{"type":"namespace","name":"clock","tools":[{"type":"function","name":"read"}]}],"input":[{"type":"additional_tools","tools":[{"type":"namespace","name":"clock","tools":[{"type":"function","name":"sleep"}]}]},{"type":"message","role":"user","content":"continue"}]}`)
	result := liftRelayToolDeclarations(body)
	require.Equal(t, "read", gjson.GetBytes(result, "tools.0.tools.0.name").String())
	require.Equal(t, "sleep", gjson.GetBytes(result, "tools.0.tools.1.name").String())
	require.Equal(t, "continue", gjson.GetBytes(result, "input.0.content").String())
	malformed := []byte(`{"input":[{"type":"additional_tools","tools":["invalid"]}]}`)
	require.Equal(t, malformed, liftRelayToolDeclarations(malformed))
}

func TestThirdPartyModelCatalogDetectsPublicList(t *testing.T) {
	models, err := ParseThirdPartyModelCatalog([]byte(`{"success":true,"data":[{"id":"gpt-6.1-sol","object":"model"},{"id":"custom-model"},{"id":"gpt-6.1-sol"}]}`))
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-6.1-sol", "custom-model"}, models)
	for _, body := range []string{`{"data":null}`, `{"data":[]}`, `{"data":[{}]}`, `{"data":[{"id":12}]}`, `{"data":{},"models":[{"slug":"do-not-mask-invalid-data"}]}`} {
		_, err := ParseThirdPartyModelCatalog([]byte(body))
		require.Error(t, err)
	}
}

func TestOfficialCodexInlineAudio(t *testing.T) {
	const raw = `{"model":"gpt-6.3-astra","input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"format":"wav","data":"AQ=="},"future":1},{"type":"input_audio","file_id":"file_a"}]},{"type":"function_call_output","output":{"input_audio":{"format":"wav","data":"Ag=="}}}]}`
	body := []byte(raw)
	request := &httpclient.Request{Body: body, JSONBody: body, Headers: http.Header{responses.ResponsesLiteHeader: {"true"}}}
	official := &OutboundTransformer{official: true}
	wire := official.normalizeResponsesContract(request)
	require.Equal(t, raw, string(request.Body))
	require.Equal(t, wire.Body, wire.JSONBody)
	require.JSONEq(t, `{"type":"input_audio","audio_url":"data:audio/wav;base64,AQ==","future":1}`, gjson.GetBytes(wire.Body, "input.0.content.0").Raw)
	for _, path := range []string{"input.0.content.1", "input.1"} {
		require.JSONEq(t, gjson.Get(raw, path).Raw, gjson.GetBytes(wire.Body, path).Raw)
	}
	require.Equal(t, wire.Body, official.normalizeResponsesContract(wire).Body)
	relay := (&OutboundTransformer{}).normalizeResponsesContract(request)
	require.JSONEq(t, gjson.Get(raw, "input").Raw, gjson.GetBytes(relay.Body, "input").Raw)
}

func TestOfficialCodexRejectsChatVideoURL(t *testing.T) {
	request := &llm.Request{Model: "gpt-6.3-astra", APIFormat: llm.APIFormatOpenAIChatCompletion, Messages: []llm.Message{{
		Role: "user", Content: llm.MessageContent{MultipleContent: []llm.MessageContentPart{{Type: "video_url", VideoURL: &llm.VideoURL{URL: "https://example.test/video.mp4"}}}},
	}}}
	_, err := (&OutboundTransformer{official: true}).TransformRequest(t.Context(), request)
	require.ErrorIs(t, err, transformer.ErrUnsupportedConversion)
}

func TestCodexExplicitCacheBreakpoints(t *testing.T) {
	const original = `{"model":"gpt-6.3-astra","prompt_cache_key":"key","input":[{"role":"user","content":[{"type":"input_text","text":"keep","prompt_cache_breakpoint":{"mode":"explicit"}}]},{"type":"input_image","file_id":"file_1","prompt_cache_breakpoint":{}},{"type":"function_call_output","output":{"prompt_cache_breakpoint":"untouched"}}]}`
	for _, kind := range []string{"", string(llm.RequestTypeCompact)} {
		request := &httpclient.Request{Body: []byte(original), JSONBody: []byte(original), RequestType: kind}
		wire := (&OutboundTransformer{official: true}).normalizeResponsesContract(request)
		require.Equal(t, wire.Body, wire.JSONBody)
		require.False(t, gjson.GetBytes(wire.Body, "input.0.content.0.prompt_cache_breakpoint").Exists())
		require.False(t, gjson.GetBytes(wire.Body, "input.1.prompt_cache_breakpoint").Exists())
		require.Equal(t, "untouched", gjson.GetBytes(wire.Body, "input.2.output.prompt_cache_breakpoint").String())
		require.Equal(t, "key", gjson.GetBytes(wire.Body, "prompt_cache_key").String())
		require.Equal(t, original, string(request.Body))
		relay := (&OutboundTransformer{}).normalizeResponsesContract(request)
		require.True(t, gjson.GetBytes(relay.Body, "input.0.content.0.prompt_cache_breakpoint").Exists())
	}
}

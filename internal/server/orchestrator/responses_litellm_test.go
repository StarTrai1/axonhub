package orchestrator

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/oauth"
	"github.com/looplj/axonhub/llm/transformer/openai/codex"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

func TestLiteLLMToolContinuationFromAcceptedWindow(t *testing.T) {
	ctx, _, state, adapter := unifiedHistoryFixture(t)
	state.SystemService, state.RequestService = adapter.systemService, adapter.requestService
	const format = string(llm.APIFormatOpenAIResponseWebSocket)
	const endpoint = "https://relay.example/v1/responses"
	provider, err := codex.NewOutboundTransformer(codex.Params{BaseURL: "https://relay.example/v1", Transport: responses.TransportWebSocket, TokenProvider: oauth.NewStaticTokenProvider(&oauth.OAuthCredentials{AccessToken: "synthetic"})})
	require.NoError(t, err)
	t.Cleanup(provider.Stop)
	state.CurrentCandidate.Channel.Outbound = provider
	state.CurrentCandidate.APIFormat = format
	state.CurrentCandidate.modelAPIFormats = []string{format}
	state.PassThroughApplied = true
	p := &PersistentOutboundTransformer{state: state, wrapped: provider}
	store := newResponsesSessionStore()
	store.loadWindow = adapter.loadHistoryWindow
	lane := shared.NewResponsesLane("synthetic", shared.NewResponsesBudget(1024))
	t.Cleanup(lane.Close)
	ctx = shared.WithResponsesLane(shared.WithResponsesWebSocket(ctx), lane)
	id := "resp_" + base64.StdEncoding.EncodeToString([]byte("litellm:custom_llm_provider:synthetic"))
	origin := shared.ResponsesOrigin{Model: "gpt-6-astra", Format: format, Endpoint: endpoint, ChannelID: state.CurrentCandidate.Channel.ID, Auth: responses.ContinuationAuthIdentity(&httpclient.Request{}), Generation: 17}
	lane.Remember(shared.ResponsesRecord{ID: id, Origin: origin})
	require.True(t, lane.RegisterLease(origin, func() {}))
	ctx = shared.WithResponsesAttempt(ctx, &shared.ResponsesAttempt{})
	shared.GetResponsesAttempt(ctx).SetOrigin(origin)
	const meta = `"client_metadata":{"thread_id":"thread","x-codex-window-id":"thread:1","turn_id":"turn","ws_request_header_x_openai_internal_codex_responses_lite":"true"}`
	const base = `{"model":"gpt-6-astra","store":false,` + meta
	const initial = base + `,"input":[{"role":"user","content":"inspect"},{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"},{"type":"function","name":"read","parameters":{"type":"object","properties":{}}}]}]}]}`
	first := provider.FinalizeTransportRequest(&httpclient.Request{Body: []byte(initial), APIFormat: format})
	require.Equal(t, "exec", gjson.GetBytes(first.Body, "tools.0.name").String())
	completed := []byte(`{"id":"` + id + `","status":"completed","output":[{"type":"custom_tool_call","id":"ctc_test","call_id":"call_1","name":"exec","input":"inspect()"}]}`)
	require.NoError(t, adapter.archiveHistoryResponse(ctx, first.Body, completed))
	delta := base + `,"reasoning":{"effort":"high","context":"all_turns"},"previous_response_id":"` + id + `","input":[{"type":"custom_tool_call_output","call_id":"call_1","output":"observed"},{"type":"message","role":"developer","content":"keep"}]}`
	raw := &httpclient.Request{Body: []byte(delta), APIFormat: format}
	request, err := responses.NewInboundTransformer().TransformRequest(ctx, raw)
	require.NoError(t, err)
	request.RawRequest, request.APIFormat = raw, llm.APIFormatOpenAIResponseWebSocket
	state.RawRequest, state.LlmRequest = raw, request
	state.ResponsesContinuation = newResponsesContinuation(store, raw.Body)
	prepared, err := prepareResponsesAttempt(ctx, p, request)
	require.NoError(t, err)
	require.Len(t, prepared.Tools, 2)
	wire, err := applyResponsesContinuationBody(p).OnOutboundRawRequest(ctx, &httpclient.Request{URL: endpoint, Body: []byte(delta), APIFormat: format})
	require.NoError(t, err)
	wire, err = verifyResponsesAttempt(p).OnOutboundRawRequest(ctx, wire)
	require.NoError(t, err)
	wire = provider.FinalizeTransportRequest(wire)
	require.False(t, gjson.GetBytes(wire.Body, "previous_response_id").Exists())
	require.False(t, gjson.GetBytes(wire.Body, "reasoning.context").Exists())
	require.Equal(t, "high", gjson.GetBytes(wire.Body, "reasoning.effort").String())
	require.JSONEq(t, gjson.GetBytes(first.Body, "tools").Raw, gjson.GetBytes(wire.Body, "tools").Raw)
	require.Len(t, gjson.GetBytes(wire.Body, "input").Array(), 4)
	require.Equal(t, "inspect()", gjson.GetBytes(wire.Body, "input.1.input").String())
	require.Equal(t, "observed", gjson.GetBytes(wire.Body, "input.2.output").String())
	require.Equal(t, "keep", gjson.GetBytes(wire.Body, "input.3.content").String())
	require.Equal(t, delta, string(raw.Body))
	wire.URL = "https://another.example/v1/responses"
	_, err = verifyResponsesAttempt(p).OnOutboundRawRequest(ctx, wire)
	require.Error(t, err)

	target := responsesAttemptTarget{origin: origin, forwardsID: true}
	for _, tc := range []struct{ name, before, after string }{
		{"different turn", `"turn"`, `"sibling"`},
		{"explicit tools", `"store":false`, `"store":false,"tools":[]`},
		{"not lite", `"true"`, `"false"`},
		{"different call", "call_1", "call_2"},
		{"different kind", "custom_tool_call_output", "function_call_output"},
		{"assistant message", "developer", "assistant"},
		{"duplicate", `"input":[`, `"input":[{"type":"custom_tool_call_output","call_id":"call_1","output":"duplicate"},`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(strings.Replace(delta, tc.before, tc.after, 1))
			state.ResponsesContinuation = newResponsesContinuation(store, body)
			actual, err := prepareResponsesAttemptBody(ctx, p, target)
			require.NoError(t, err)
			require.JSONEq(t, string(body), string(actual))
		})
	}
	foreign := contexts.WithAPIKey(contexts.CloneRequestContext(ctx), &ent.APIKey{ID: state.APIKey.ID + 1, ProjectID: state.APIKey.ProjectID})
	state.ResponsesContinuation = newResponsesContinuation(store, raw.Body)
	actual, err := prepareResponsesAttemptBody(foreign, p, target)
	require.NoError(t, err)
	require.JSONEq(t, delta, string(actual))

	// A previous successful replay may have an empty tool list. Keep it
	// empty, but still send the prior call before the new result and user text.
	secondID := id + "_second"
	lane.Remember(shared.ResponsesRecord{ID: secondID, Origin: origin})
	shared.GetResponsesAttempt(ctx).SetOrigin(origin)
	prior := []byte(base + `,"tools":[],"input":[{"role":"user","content":"inspect"}]}`)
	require.NoError(t, adapter.archiveHistoryResponse(ctx, prior, []byte(strings.Replace(string(completed), id, secondID, 1))))
	followup := strings.Replace(strings.Replace(delta, id, secondID, 1), "developer", "user", 1)
	state.ResponsesContinuation = newResponsesContinuation(store, []byte(followup))
	actual, err = prepareResponsesAttemptBody(ctx, p, target)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(actual, "previous_response_id").Exists())
	require.Equal(t, "[]", gjson.GetBytes(actual, "tools").Raw)
	require.Equal(t, "custom_tool_call", gjson.GetBytes(actual, "input.1.type").String())
	require.Equal(t, "user", gjson.GetBytes(actual, "input.3.role").String())
	require.Nil(t, liteToolResults([]byte(`[{"type":"function_call_output","call_id":"c","output":"result"}]`)))
}

func TestResponsesRetryRetiredLeaseBeforeDispatch(t *testing.T) {
	lane := shared.NewResponsesLane("native", shared.NewResponsesBudget(1024))
	t.Cleanup(lane.Close)
	ctx := shared.WithSessionScope(shared.WithResponsesLane(shared.WithResponsesWebSocket(t.Context()), lane), "owner")
	origin := shared.ResponsesOrigin{Model: "test", Format: string(llm.APIFormatOpenAIResponseWebSocket), ChannelID: 1, Generation: 12}
	lane.Remember(shared.ResponsesRecord{ID: "resp_old", Origin: origin})
	require.True(t, lane.RegisterLease(origin, func() {}))
	c := newResponsesContinuation(nil, []byte(`{"previous_response_id":"resp_old","input":"delta"}`))
	c.firstOrigin = &origin
	p := &PersistentOutboundTransformer{state: &PersistenceState{ResponsesContinuation: c}}
	target := responsesAttemptTarget{origin: origin, forwardsID: true}
	got, err := prepareResponsesAttemptBody(ctx, p, target)
	require.NoError(t, err)
	require.Equal(t, c.original, got)
	lane.ForgetLease(origin)
	_, err = prepareResponsesAttemptBody(ctx, p, target)
	require.ErrorIs(t, err, shared.ErrResponsesContinuationUnavailable)
}

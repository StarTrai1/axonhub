package codex

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestCodexFastAliasKeepsGPT6PassThroughConstraints(t *testing.T) {
	outbound := &OutboundTransformer{}
	for _, model := range []string{"gpt-6-sol-fast", "gpt-6-luna-fast", "gpt-6.1-sol-fast", "gpt-6.2-sol-fast", "gpt-6.2-astra-fast", "gpt-6.3-astra-fast"} {
		for _, effort := range []string{"none", "high", "minimal"} {
			request := &llm.Request{
				Model:     model,
				APIFormat: llm.APIFormatOpenAIResponse,
				RawRequest: &httpclient.Request{
					Body: []byte(fmt.Sprintf(`{"model":%q,"reasoning":{"effort":%q},"temperature":0.5}`, model, effort)),
				},
			}
			wantPassThrough := effort == "none" && (model == "gpt-6-sol-fast" || model == "gpt-6-luna-fast")
			require.Equal(t, wantPassThrough, outbound.AllowPassThroughBody(t.Context(), request, nil), model+"/"+effort)
		}
	}
}

func TestCodexFastAliasAfterPassThrough(t *testing.T) {
	for _, model := range []string{"gpt-6-sol", "gpt-6-luna", "gpt-6.1-sol", "gpt-6.3-astra"} {
		for _, transport := range []string{responses.TransportHTTP, responses.TransportWebSocket} {
			for _, tier := range []string{"", "flex"} {
				t.Run(model+"/"+transport+"/"+tier, func(t *testing.T) {
					outbound := &OutboundTransformer{official: true, transport: transport}
					body := []byte(fmt.Sprintf(`{"model":%q,"service_tier":%q,"input":[{"type":"configuration_update","reasoning":{"effort":"high"}}],"client_metadata":{"custom":"kept"},"unknown_extension":{"enabled":true}}`, model+"-fast", tier))
					request := &httpclient.Request{Body: body, Headers: http.Header{"X-Codex-Routing-Hint": {"model=old"}}}
					result := outbound.FinalizeTransportRequest(request)
					wantTier := tier
					if wantTier == "" {
						wantTier = "priority"
					}
					require.Equal(t, model, gjson.GetBytes(result.Body, "model").String())
					require.Equal(t, wantTier, gjson.GetBytes(result.Body, "service_tier").String())
					require.Equal(t, "model="+model+";tier="+wantTier, result.Headers.Get(RoutingHintHeader))
					require.Equal(t, "high", gjson.GetBytes(result.Body, "input.0.reasoning.effort").String())
					require.Equal(t, "kept", gjson.GetBytes(result.Body, "client_metadata.custom").String())
					require.True(t, gjson.GetBytes(result.Body, "unknown_extension.enabled").Bool())
					require.Equal(t, body, request.Body)
					require.Equal(t, "model=old", request.Headers.Get(RoutingHintHeader))
					require.Equal(t, result, outbound.FinalizeTransportRequest(result))
				})
			}
		}
	}
}

func TestCodexFastAliasPreservesRelayHeadersAndUnknownModels(t *testing.T) {
	outbound := &OutboundTransformer{}
	request := &httpclient.Request{Body: []byte(`{"model":"gpt-6-sol-fast"}`), Headers: http.Header{"X-Request-Id": {"test"}}}
	result := outbound.FinalizeTransportRequest(request)
	require.Equal(t, "gpt-6-sol", gjson.GetBytes(result.Body, "model").String())
	require.Equal(t, "priority", gjson.GetBytes(result.Body, "service_tier").String())
	require.Empty(t, result.Headers.Get(RoutingHintHeader))
	require.Equal(t, "test", result.Headers.Get("X-Request-Id"))
	for _, model := range []string{"gpt-6-sol", "custom-fast", "codex-auto-review-fast"} {
		request := &httpclient.Request{Body: []byte(fmt.Sprintf(`{"model":%q}`, model))}
		require.Same(t, request, outbound.normalizeFastModelRequest(request))
		wire := outbound.FinalizeTransportRequest(request)
		require.Equal(t, model, gjson.GetBytes(wire.Body, "model").String())
		require.False(t, gjson.GetBytes(wire.Body, "service_tier").Exists())
	}
}

func TestCodexGPT62KeepsPrivateCacheContract(t *testing.T) {
	for _, model := range []string{"gpt-6.3-astra-fast", "gpt-6.2-astra-fast", "gpt-6.2-sol-ultrafast"} {
		for _, official := range []bool{true, false} {
			outbound := &OutboundTransformer{official: official, transport: responses.TransportWebSocket}
			body := []byte(fmt.Sprintf(`{"model":%q,"prompt_cache_retention":"24h","prompt_cache_options":{"ttl":"12h"},"input":[{"type":"reasoning","id":"rs_native","encrypted_content":"opaque"}]}`, model))
			request := &httpclient.Request{Body: body, Headers: http.Header{responses.ResponsesLiteHeader: {"true"}}}
			wire := outbound.FinalizeTransportRequest(request)
			require.Equal(t, !official, gjson.GetBytes(wire.Body, "prompt_cache_options").Exists())
			require.Equal(t, !official, gjson.GetBytes(wire.Body, "prompt_cache_retention").Exists())
			require.Equal(t, "opaque", gjson.GetBytes(wire.Body, "input.0.encrypted_content").String())
			require.Equal(t, body, request.Body)
		}
	}
}

func TestCodexGPT62RetainedSpeedAliasStillUsesBaseContract(t *testing.T) {
	for _, alias := range []string{"gpt-6.3-astra-fast", "gpt-6.2-astra-fast", "gpt-6.2-sol-ultrafast"} {
		outbound := newTestCodexOutbound(t)
		outbound.official = false
		outbound.preserveSpeedModel = true
		request := &llm.Request{
			Model:              alias,
			Messages:           []llm.Message{{Role: "user", Content: llm.MessageContent{Content: lo.ToPtr("hello")}}},
			ReasoningEffort:    llm.ReasoningEffortMinimal,
			Temperature:        lo.ToPtr(0.5),
			PromptCacheOptions: &llm.PromptCacheOptions{Mode: "implicit"},
			RawRequest:         &httpclient.Request{Body: []byte(`{"prompt_cache_retention":"24h"}`)},
		}
		wire, err := outbound.TransformRequest(t.Context(), request)
		require.NoError(t, err)
		result := gjson.ParseBytes(outbound.FinalizeTransportRequest(wire).Body)
		require.Equal(t, alias, result.Get("model").String())
		require.Equal(t, "low", result.Get("reasoning.effort").String())
		require.False(t, result.Get("temperature").Exists())
		require.Equal(t, "30m", result.Get("prompt_cache_options.ttl").String())
		require.Equal(t, "implicit", result.Get("prompt_cache_options.mode").String())
		require.Empty(t, request.PromptCacheOptions.TTL)
	}
}

func TestCodexUltrafastAndRelayModelNames(t *testing.T) {
	for _, model := range []string{"gpt-6-astra", "gpt-6.1-sol", "gpt-6.2-sol", "gpt-6.2-astra"} {
		for _, speed := range []string{"fast", "ultrafast"} {
			alias := model + "-" + speed
			for _, preserve := range []bool{false, true} {
				outbound := newTestCodexOutbound(t)
				outbound.official = false
				outbound.preserveSpeedModel = preserve
				request := &llm.Request{Model: alias, Messages: []llm.Message{{Role: "user", Content: llm.MessageContent{Content: lo.ToPtr("synthetic")}}}}
				wire, err := outbound.TransformRequest(t.Context(), request)
				require.NoError(t, err)
				wire = outbound.FinalizeTransportRequest(wire)
				wantModel, wantTier := model, "priority"
				if speed == "ultrafast" {
					wantTier = "ultrafast"
				}
				if preserve {
					wantModel, wantTier = alias, ""
				}
				require.Equal(t, wantModel, gjson.GetBytes(wire.Body, "model").String())
				require.Equal(t, wantTier, gjson.GetBytes(wire.Body, "service_tier").String())
				// WebSocket finalization keeps native continuation; the existing HTTP
				// contract deliberately strips previous_response_id.
				outbound.transport = responses.TransportWebSocket
				raw := &httpclient.Request{Body: []byte(fmt.Sprintf(`{"model":%q,"service_tier":"default","previous_response_id":"resp_keep","input":[{"type":"compaction","encrypted_content":"ciphertext"}]}`, alias))}
				got := outbound.FinalizeTransportRequest(raw)
				require.Equal(t, model, gjson.GetBytes(got.Body, "model").String())
				require.Equal(t, "default", gjson.GetBytes(got.Body, "service_tier").String())
				require.Equal(t, "resp_keep", gjson.GetBytes(got.Body, "previous_response_id").String())
				require.Equal(t, "ciphertext", gjson.GetBytes(got.Body, "input.0.encrypted_content").String())
			}
		}
	}
}

func TestAstra63UsesFastForLegacyUltrafast(t *testing.T) {
	for _, transport := range []string{responses.TransportHTTP, responses.TransportWebSocket} {
		outbound := &OutboundTransformer{official: true, transport: transport, defaultServiceTier: "ultrafast"}
		for _, tier := range []string{"", "ultrafast", "default"} {
			body := []byte(fmt.Sprintf(`{"model":"gpt-6.3-astra","service_tier":%q,"input":[],"client_metadata":{"custom":1}}`, tier))
			request := &httpclient.Request{Body: body, JSONBody: body}
			wire := outbound.FinalizeTransportRequest(request)
			want := "priority"
			if tier == "default" {
				want = tier
			}
			require.Equal(t, want, gjson.GetBytes(wire.Body, "service_tier").String())
			if tier != "default" {
				require.Equal(t, "model=gpt-6.3-astra;tier=priority", wire.Headers.Get(RoutingHintHeader))
			}
			require.Equal(t, body, request.Body)
			require.Equal(t, wire, outbound.FinalizeTransportRequest(wire))
		}
	}
	relay := &OutboundTransformer{speedModels: map[string]bool{"gpt-6.3-astra-fast": true}}
	model, tier := relay.resolveSpeed("gpt-6.3-astra", lo.ToPtr("ultrafast"))
	require.Equal(t, "gpt-6.3-astra-fast", model)
	require.Nil(t, tier)
	_, _, known := SpeedModel("gpt-6.3-astra-ultrafast")
	require.False(t, known)
}

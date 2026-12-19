package orchestrator

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/singleflight"

	lru "github.com/hashicorp/golang-lru/v2"
	gocache "github.com/patrickmn/go-cache"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/modelname"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

const (
	remoteCompactionHistoryLookupLimit = 1024
	remoteCompactionMaxSourceDepth     = 16
	remoteCompactionCacheHeader        = "X-Axonhub-Remote-Compaction-Cache"
	remoteCompactionCacheExpiration    = 24 * time.Hour
	remoteCompactionCacheCleanup       = time.Hour
	localCompactionReferencePrefix     = "axonhub-local-v1."

	localCompactionPrompt = `You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary for another LLM that will resume the task.

Include:
- Current progress and key decisions made
- Important context, constraints, or user preferences
- What remains to be done (clear next steps)
- Any critical data, examples, or references needed to continue

Be concise, structured, and focused on helping the next LLM seamlessly continue the work. Target at most 4096 tokens. Preserve the active task, decisions, corrections, pending work and exact references; summarize completed tool output instead of copying the transcript.`

	localCompactionSummaryPrefix = "Another language model started to solve this problem and produced a summary of its thinking process. You also have access to the state of the tools that were used by that language model. Use this to build on the work that has already been done and avoid duplicating work. Here is the summary produced by the other language model, use the information in this summary to assist with your own analysis:"
)

type remoteCompactionAdapter struct {
	requestService           *biz.RequestService
	usageLogService          *biz.UsageLogService
	systemService            *biz.SystemService
	summaries                *gocache.Cache
	summaryGenerator         singleflight.Group
	recoveries               *lru.Cache[responsesCompactionRecoveryKey, time.Time]
	recoveryMisses           *lru.Cache[responsesCompactionRecoveryKey, time.Time]
	checkpointRejections     *lru.Cache[[sha256.Size]byte, time.Time]
	nativeMigrations         *lru.Cache[responsesCompactionRecoveryKey, nativeCompactionMigrationCacheEntry]
	nativeMigrationGenerator singleflight.Group
}

type remoteCompactionReference struct {
	ID               string
	EncryptedContent string
	Index            int
	requestBody      []byte
}

type remoteCompactionSource struct {
	body    []byte
	headers http.Header
}

type localCompactionGeneration struct {
	ref            *remoteCompactionReference
	cacheKey       string
	ownerKey       string
	model          string
	instructions   string
	standalone     bool
	summaryCipher  cipher.AEAD
	associatedData []byte
	retainSource   func(*remoteCompactionReference) error
	retainResponse func(string) error
}

type remoteCompactionMiddleware struct {
	pipeline.DummyMiddleware

	inbound       *PersistentInboundTransformer
	adapter       *remoteCompactionAdapter
	executor      pipeline.Executor
	generation    *localCompactionGeneration
	historySource *remoteCompactionSource
}

func newRemoteCompactionAdapter(
	requestService *biz.RequestService,
	usageLogService *biz.UsageLogService,
	systemService *biz.SystemService,
) *remoteCompactionAdapter {
	return &remoteCompactionAdapter{
		requestService:       requestService,
		usageLogService:      usageLogService,
		systemService:        systemService,
		summaries:            gocache.New(remoteCompactionCacheExpiration, remoteCompactionCacheCleanup),
		recoveries:           lo.Must(lru.New[responsesCompactionRecoveryKey, time.Time](responsesReasoningRecoveryMaxScopes)),
		recoveryMisses:       lo.Must(lru.New[responsesCompactionRecoveryKey, time.Time](responsesReasoningRecoveryMaxScopes)),
		checkpointRejections: lo.Must(lru.New[[sha256.Size]byte, time.Time](responsesReasoningRecoveryMaxScopes)),
		nativeMigrations:     lo.Must(lru.New[responsesCompactionRecoveryKey, nativeCompactionMigrationCacheEntry](64)),
	}
}

func adaptRemoteCompactionForUnsupportedChannels(
	inbound *PersistentInboundTransformer,
	adapter *remoteCompactionAdapter,
	executor pipeline.Executor,
) pipeline.Middleware {
	return &remoteCompactionMiddleware{
		inbound:  inbound,
		adapter:  adapter,
		executor: executor,
	}
}

func (m *remoteCompactionMiddleware) Name() string {
	return "adapt-remote-compaction"
}

func (m *remoteCompactionMiddleware) OnInboundLlmRequest(ctx context.Context, req *llm.Request) (adapted *llm.Request, err error) {
	defer func() {
		if err != nil {
			err = &remoteCompactionPreparationError{cause: err}
		}
	}()
	if m.adapter == nil || m.inbound == nil || req == nil || m.executor == nil {
		return req, nil
	}
	if req.RawRequest != nil && req.RawRequest.Metadata[channelTestRemoteCompactionProbeMetadataKey] == "true" {
		return req, nil
	}

	candidates := m.inbound.state.ChannelModelsCandidates
	localBridge := hasLocalBridgeCodexCandidate(candidates)
	if len(candidates) > 0 {
		portable, lookupErr := m.adapter.usesPortableCheckpoint(ctx, m.inbound.state, candidates[0])
		if lookupErr != nil {
			return nil, lookupErr
		}
		localBridge = localBridge || portable
	}
	if m.adapter.unifiedHistoryEnabled() && req.RawRequest != nil &&
		(req.RequestType == llm.RequestTypeCompact || bytes.Contains(rawRequestPayload(req.RawRequest), []byte(`"compaction_trigger"`))) {
		body := append([]byte(nil), rawRequestPayload(req.RawRequest)...)
		if req.RequestType == llm.RequestTypeCompact {
			envelope, input, decodeErr := decodeResponsesInput(body)
			if decodeErr != nil {
				return nil, decodeErr
			}
			input = append(input, json.RawMessage(`{"type":"compaction_trigger"}`))
			if err := setResponseEnvelopeInput(envelope, input); err != nil {
				return nil, err
			}
			body, err = json.Marshal(envelope)
			if err != nil {
				return nil, err
			}
		}
		m.historySource, err = m.adapter.resolveRetainedContinuation(ctx, &remoteCompactionSource{body: body, headers: req.RawRequest.Headers}, m.inbound.state, true)
		if missingHistoryPredecessor(err) && !localBridge {
			// Standalone compact has no live Responses lane. Preserve the HTTP
			// fallback for external IDs only when there is no completed origin.
			if req.RequestType == llm.RequestTypeCompact {
				previous := gjson.GetBytes(body, "previous_response_id").String()
				if m.adapter.requestService == nil {
					return nil, compactionSourceContinuationUnavailable("cannot verify the previous response")
				}
				known, lookupErr := m.adapter.requestService.HasCompletedResponsesOrigin(ctx, previous)
				if lookupErr != nil || known {
					return nil, compactionSourceContinuationUnavailable("cannot verify the previous response")
				}
			}
			// A live native connection may still own this delta. Its accepted output
			// must not depend on the gateway's older plaintext coverage.
			m.historySource = &remoteCompactionSource{body: body, headers: req.RawRequest.Headers}
			err = nil
		}
		if err != nil {
			return nil, err
		}
		m.inbound.state.unifiedHistorySource = m.historySource
	}
	if req.RawRequest != nil && len(rawRequestPayload(req.RawRequest)) > 0 &&
		(responses.IsResponsesFormat(req.APIFormat) || req.RequestType == llm.RequestTypeCompact) {
		ref, threadID, rawModel, err := parseRemoteCompactionRequest(rawRequestPayload(req.RawRequest))
		if err != nil {
			return nil, err
		}
		adapt := shouldAdaptRemoteCompactionReference(ref, candidates)
		if adapt && !isLocalCompactionReference(ref) && !isRemoteCompactionGenerationRequest(req) && len(candidates) > 0 {
			reader, lookupErr := m.adapter.loadNativeHistoryReader(ctx, ref, candidates[0])
			if lookupErr != nil {
				return nil, lookupErr
			}
			// Defer a proven native read to the outbound identity check. Compression
			// generation policy does not itself invalidate readable existing state.
			if reader != nil {
				adapt = false
			}
		}
		if adapt && (!isRemoteCompactionGenerationRequest(req) || !localBridge) {
			req, err = m.adaptRemoteCompactionHistory(ctx, req, ref, threadID, rawModel)
			if err != nil {
				return nil, err
			}
		}
	}

	// Existing compaction state must be made compatible with the selected route
	// before a local bridge builds the next compaction generation request.
	if isRemoteCompactionGenerationRequest(req) && localBridge {
		return m.adaptLocalCompactionGeneration(ctx, req)
	}

	return req, nil
}

func (m *remoteCompactionMiddleware) adaptRemoteCompactionHistory(
	ctx context.Context,
	req *llm.Request,
	ref *remoteCompactionReference,
	threadID string,
	rawModel string,
) (*llm.Request, error) {
	if ref == nil || ref.ID == "" || threadID == "" && !isSealedLocalCompactionReference(ref) {
		return nil, errors.New("remote compaction local fallback requires a compaction id and Codex thread id")
	}

	cacheKey := remoteCompactionCacheKey(ref)
	summary, err := m.adapter.summaryForCompaction(ctx, cacheKey, ref, threadID, rawModel, m.inbound.state, m.executor)
	if err != nil {
		return nil, fmt.Errorf("adapt checkpoint for selected Codex channel: %w", err)
	}
	adaptedBody, err := replaceRemoteCompactionWithLocalSummary(rawRequestPayload(req.RawRequest), summary)
	if err != nil {
		return nil, err
	}
	adaptedRawRequest := cloneRawRequest(req.RawRequest)
	adaptedRawRequest.Body = adaptedBody
	if len(adaptedRawRequest.JSONBody) > 0 {
		adaptedRawRequest.JSONBody = adaptedBody
	}

	var adapted *llm.Request
	if req.RequestType == llm.RequestTypeCompact {
		adaptedRequest := *req
		adaptedRequest.RawRequest = adaptedRawRequest
		adapted = &adaptedRequest
	} else {
		adapted, err = responses.NewInboundTransformer().TransformRequest(ctx, adaptedRawRequest)
		if err != nil {
			return nil, fmt.Errorf("parse locally compacted Responses request: %w", err)
		}
		adapted.Model = req.Model
		adapted.ReasoningEffort = req.ReasoningEffort
		adapted.RawRequest = adaptedRawRequest
	}

	m.inbound.state.RawRequest = adaptedRawRequest
	m.inbound.state.LlmRequest = adapted

	log.Info(ctx, "adapted compaction history for selected Codex channel",
		log.String("compaction_id", ref.ID),
		log.String("thread_id", threadID),
		log.Bool("local_reference", isLocalCompactionReference(ref)),
		log.Int("candidate_count", len(m.inbound.state.ChannelModelsCandidates)),
	)

	return adapted, nil
}

func (m *remoteCompactionMiddleware) adaptLocalCompactionGeneration(ctx context.Context, req *llm.Request) (*llm.Request, error) {
	if req.RawRequest == nil || len(rawRequestPayload(req.RawRequest)) == 0 {
		return nil, errors.New("local compaction bridge requires the original Responses request")
	}

	ref, err := newLocalCompactionReference()
	if err != nil {
		return nil, fmt.Errorf("create local compaction reference: %w", err)
	}
	summaryCipher, err := m.adapter.localCompactionCipher(ctx)
	if err != nil {
		return nil, err
	}
	associatedData, err := localCompactionAssociatedData(ref, m.inbound.state)
	if err != nil {
		return nil, err
	}
	source := rawRequestPayload(req.RawRequest)
	if m.historySource != nil {
		source = m.historySource.body
	}
	// A new checkpoint needs one generation over the current window. Resolve
	// legacy source records without first generating an intermediate summary.
	restored, err := m.adapter.restoreCheckpointWindow(ctx, &remoteCompactionSource{body: source, headers: req.RawRequest.Headers}, m.inbound.state)
	if err != nil {
		return nil, err
	}
	source = restored.body
	prepared, err := prepareCheckpointSummarySource(ctx, &remoteCompactionSource{body: source, headers: req.RawRequest.Headers}, m.inbound.state)
	if err != nil {
		return nil, err
	}
	source = prepared.body
	requestType := req.RequestType
	if m.historySource != nil {
		requestType = llm.RequestTypeChat // The canonical window has a V2 trigger.
	}
	body, err := buildLocalCompactionGenerationRequest(source, requestType)
	if err != nil {
		return nil, err
	}
	if req.RequestType == llm.RequestTypeCompact {
		envelope, _, err := decodeResponsesInput(body)
		if err != nil {
			return nil, err
		}
		setResponseEnvelopeBool(envelope, "stream", false)
		body, err = json.Marshal(envelope)
		if err != nil {
			return nil, err
		}
	}

	adaptedRawRequest := cloneRawRequest(req.RawRequest)
	adaptedRawRequest.Body = body
	if len(adaptedRawRequest.JSONBody) > 0 {
		adaptedRawRequest.JSONBody = body
	}
	if adaptedRawRequest.Headers == nil {
		adaptedRawRequest.Headers = make(http.Header)
	}
	cacheKey := remoteCompactionCacheKey(ref)
	adaptedRawRequest.Headers.Set(remoteCompactionCacheHeader, cacheKey)
	updateCompactionImplementationHeader(adaptedRawRequest.Headers)
	adaptedRawRequest.RequestType = string(llm.RequestTypeChat)
	adaptedRawRequest.APIFormat = string(llm.APIFormatOpenAIResponse)

	adapted, err := responses.NewInboundTransformer().TransformRequest(ctx, adaptedRawRequest)
	if err != nil {
		return nil, fmt.Errorf("parse local compaction generation request: %w", err)
	}
	adapted.Model = req.Model
	adapted.ReasoningEffort = req.ReasoningEffort
	adapted.RawRequest = adaptedRawRequest

	instructions := ""
	standalone := req.RequestType == llm.RequestTypeCompact
	if standalone && req.Compact != nil {
		instructions = req.Compact.Instructions
	}
	if standalone {
		for _, candidate := range m.inbound.state.ChannelModelsCandidates {
			if candidate != nil && candidate.Channel != nil && candidate.Channel.Type == channel.TypeCodex {
				candidate.APIFormat = llm.APIFormatOpenAIResponse.String()
			}
		}
	}
	m.generation = &localCompactionGeneration{
		ref:            ref,
		cacheKey:       cacheKey,
		ownerKey:       remoteCompactionOwnerCacheKey(m.inbound.state, cacheKey),
		model:          req.Model,
		instructions:   instructions,
		standalone:     standalone,
		summaryCipher:  summaryCipher,
		associatedData: associatedData,
	}
	if m.historySource != nil {
		source := m.historySource
		m.generation.retainSource = func(ref *remoteCompactionReference) error {
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			return m.adapter.retainNativeCompactionSource(persistCtx, ref, m.inbound.state, source)
		}
		m.generation.retainResponse = func(responseID string) error {
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			response, err := json.Marshal(map[string]any{"id": responseID, "status": "completed", "output": []map[string]string{{"type": remoteCompactionItemType, "id": ref.ID, "encrypted_content": ref.EncryptedContent}}})
			if err != nil {
				return err
			}
			return m.adapter.archiveHistoryResponse(persistCtx, source.body, response)
		}
	}

	m.inbound.state.RawRequest = adaptedRawRequest
	m.inbound.state.LlmRequest = adapted
	m.inbound.state.DisableResponsePassThrough = true
	m.inbound.state.DisableStreamForcing = standalone

	threadID := adaptedRawRequest.Headers.Get("Thread-Id")
	log.Info(ctx, "bridging remote compaction generation through regular Responses",
		log.String("compaction_id", ref.ID),
		log.String("thread_id", threadID),
		log.Bool("standalone", standalone),
		log.Int("candidate_count", len(m.inbound.state.ChannelModelsCandidates)),
	)

	return adapted, nil
}

func useResponsesEndpointForLocalCompaction(candidates []*ChannelModelsCandidate) {
	for _, candidate := range candidates {
		if candidate == nil || candidate.Channel == nil ||
			candidate.Channel.Type != channel.TypeCodex ||
			!candidate.Channel.Policies.UsesLocalRemoteCompactionBridge() {
			continue
		}

		candidate.APIFormat = llm.APIFormatOpenAIResponse.String()
	}
}

func (m *remoteCompactionMiddleware) OnOutboundRawRequest(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	if m.generation != nil && request != nil {
		if request.Headers != nil {
			request.Headers.Del(remoteCompactionCacheHeader)
		}
	}

	return request, nil
}

func (m *remoteCompactionMiddleware) OnOutboundLlmResponse(ctx context.Context, response *llm.Response) (*llm.Response, error) {
	if m.generation == nil || !m.generation.standalone {
		return response, nil
	}

	summary := strings.TrimSpace(extractAssistantResponseText(response))
	if summary == "" {
		return nil, errors.New("local compaction provider returned no assistant summary")
	}
	if err := m.generation.sealSummary(summary); err != nil {
		return nil, err
	}
	if m.generation.ownerKey != "" {
		m.adapter.summaries.SetDefault(m.generation.ownerKey, summary)
	}

	result := localStandaloneCompactionResponse(response, m.generation)
	if m.generation.retainResponse != nil {
		if err := m.generation.retainResponse(result.ID); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (m *remoteCompactionMiddleware) OnOutboundLlmStream(
	ctx context.Context,
	stream streams.Stream[*llm.Response],
) (streams.Stream[*llm.Response], error) {
	if m.generation == nil || m.generation.standalone {
		return stream, nil
	}

	return newLocalCompactionBridgeStream(stream, m.adapter, m.generation), nil
}

func hasLocalBridgeCodexCandidate(candidates []*ChannelModelsCandidate) bool {
	for _, candidate := range candidates {
		if candidate != nil && candidate.Channel != nil {
			return candidate.Channel.Type == channel.TypeCodex &&
				candidate.Channel.Policies.UsesLocalRemoteCompactionBridge()
		}
	}

	return false
}

func newLocalCompactionReference() (*remoteCompactionReference, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}

	return &remoteCompactionReference{
		ID:               "cmp_axonhub_" + hex.EncodeToString(random[:12]),
		EncryptedContent: localCompactionSealedReferencePrefix,
	}, nil
}

func shouldAdaptRemoteCompactionReference(
	ref *remoteCompactionReference,
	candidates []*ChannelModelsCandidate,
) bool {
	if ref == nil || !hasCodexCandidate(candidates) {
		return false
	}
	if isLocalCompactionReference(ref) {
		return true
	}

	// Auto is not evidence that a checkpoint is unsupported. Preserve the
	// native prefix until this destination actually rejects it. A later local
	// candidate must not rewrite the request selected for a native/auto route.
	return hasLocalBridgeCodexCandidate(candidates)
}

func isLocalCompactionReference(ref *remoteCompactionReference) bool {
	return ref != nil && (isLegacyLocalCompactionReference(ref) || isSealedLocalCompactionReference(ref) ||
		strings.HasPrefix(ref.ID, "cmp_axonhub_"))
}

func hasCodexCandidate(candidates []*ChannelModelsCandidate) bool {
	for _, candidate := range candidates {
		if candidate != nil && candidate.Channel != nil && candidate.Channel.Type == channel.TypeCodex {
			return true
		}
	}

	return false
}

func localCompactionMessagePart(ref *remoteCompactionReference) llm.MessageContentPart {
	createdBy := "model"

	return llm.MessageContentPart{
		ID:   ref.ID,
		Type: remoteCompactionItemType,
		Compact: &llm.CompactContent{
			ID:               ref.ID,
			EncryptedContent: ref.EncryptedContent,
			CreatedBy:        &createdBy,
		},
	}
}

func localStandaloneCompactionResponse(source *llm.Response, generation *localCompactionGeneration) *llm.Response {
	createdAt := time.Now().Unix()
	responseID := "resp_" + strings.TrimPrefix(generation.ref.ID, "cmp_")
	model := generation.model
	var usage *llm.Usage
	if source != nil {
		if source.Created > 0 {
			createdAt = source.Created
		}
		if source.ID != "" {
			responseID = source.ID
		}
		if source.Model != "" {
			model = source.Model
		}
		usage = source.Usage
	}

	output := []llm.Message{{
		Role: "assistant",
		Content: llm.MessageContent{MultipleContent: []llm.MessageContentPart{
			localCompactionMessagePart(generation.ref),
		}},
	}}

	return &llm.Response{
		ID:          responseID,
		Object:      "response.compaction",
		Created:     createdAt,
		Model:       model,
		Usage:       usage,
		RequestType: llm.RequestTypeCompact,
		APIFormat:   llm.APIFormatOpenAIResponseCompact,
		Compact: &llm.CompactResponse{
			ID:           responseID,
			CreatedAt:    createdAt,
			Object:       "response.compaction",
			Instructions: generation.instructions,
			Output:       output,
		},
	}
}

type localCompactionBridgeStream struct {
	stream     streams.Stream[*llm.Response]
	adapter    *remoteCompactionAdapter
	generation *localCompactionGeneration

	current   *llm.Response
	err       error
	stage     int
	response  llm.Response
	summary   strings.Builder
	sawSource bool
}

func newLocalCompactionBridgeStream(
	stream streams.Stream[*llm.Response],
	adapter *remoteCompactionAdapter,
	generation *localCompactionGeneration,
) streams.Stream[*llm.Response] {
	return &localCompactionBridgeStream{
		stream:     stream,
		adapter:    adapter,
		generation: generation,
	}
}

func (s *localCompactionBridgeStream) Next() bool {
	switch s.stage {
	case 0:
		if !s.stream.Next() {
			return s.finishSource()
		}
		s.consume(s.stream.Current())
		s.current = &llm.Response{
			ID:      s.response.ID,
			Object:  s.response.Object,
			Created: s.response.Created,
			Model:   s.response.Model,
		}
		s.stage = 1

		return true
	case 1:
		for s.stream.Next() {
			s.consume(s.stream.Current())
		}

		return s.finishSource()
	case 2:
		s.current = llm.DoneResponse
		s.stage = 3

		return true
	default:
		return false
	}
}

func (s *localCompactionBridgeStream) consume(response *llm.Response) {
	if response == nil || response == llm.DoneResponse || response.Object == "[DONE]" {
		return
	}
	s.sawSource = true
	if response.ID != "" {
		s.response.ID = response.ID
	}
	if response.Object != "" {
		s.response.Object = response.Object
	}
	if response.Created > 0 {
		s.response.Created = response.Created
	}
	if response.Model != "" {
		s.response.Model = response.Model
	}
	if response.Usage != nil {
		s.response.Usage = response.Usage
	}
	s.summary.WriteString(extractAssistantResponseText(response))
}

func (s *localCompactionBridgeStream) finishSource() bool {
	if err := s.stream.Err(); err != nil {
		s.err = err

		return false
	}
	summary := strings.TrimSpace(s.summary.String())
	if !s.sawSource || summary == "" {
		s.err = errors.New("local compaction provider returned no assistant summary")

		return false
	}
	if err := s.generation.sealSummary(summary); err != nil {
		s.err = err
		return false
	}
	if s.generation.ownerKey != "" {
		s.adapter.summaries.SetDefault(s.generation.ownerKey, summary)
	}

	createdAt := s.response.Created
	if createdAt == 0 {
		createdAt = time.Now().Unix()
	}
	responseID := s.response.ID
	if responseID == "" {
		responseID = "resp_" + strings.TrimPrefix(s.generation.ref.ID, "cmp_")
	}
	if s.generation.retainResponse != nil {
		if err := s.generation.retainResponse(responseID); err != nil {
			s.err = err
			return false
		}
	}
	model := s.response.Model
	if model == "" {
		model = s.generation.model
	}
	finishReason := "stop"
	s.current = &llm.Response{
		ID:      responseID,
		Object:  "response.compaction",
		Created: createdAt,
		Model:   model,
		Usage:   s.response.Usage,
		Choices: []llm.Choice{{
			Index:        0,
			FinishReason: &finishReason,
			Delta: &llm.Message{
				Role: "assistant",
				Content: llm.MessageContent{MultipleContent: []llm.MessageContentPart{
					localCompactionMessagePart(s.generation.ref),
				}},
			},
		}},
		RequestType: llm.RequestTypeChat,
		APIFormat:   llm.APIFormatOpenAIResponse,
	}
	s.stage = 2

	return true
}

func (s *localCompactionBridgeStream) Current() *llm.Response {
	return s.current
}

func (s *localCompactionBridgeStream) Err() error {
	if s.err != nil {
		return s.err
	}

	return s.stream.Err()
}

func (s *localCompactionBridgeStream) Close() error {
	return s.stream.Close()
}

func extractAssistantResponseText(response *llm.Response) string {
	if response == nil {
		return ""
	}

	var text strings.Builder
	for _, choice := range response.Choices {
		for _, message := range []*llm.Message{choice.Message, choice.Delta} {
			if message == nil || (message.Role != "" && message.Role != "assistant") {
				continue
			}
			if message.Content.Content != nil {
				text.WriteString(*message.Content.Content)
			}
			for _, part := range message.Content.MultipleContent {
				if part.Type == "text" && part.Text != nil {
					text.WriteString(*part.Text)
				}
			}
		}
	}

	return text.String()
}

func (a *remoteCompactionAdapter) summaryForCompaction(
	ctx context.Context,
	cacheKey string,
	ref *remoteCompactionReference,
	threadID string,
	model string,
	state *PersistenceState,
	executor pipeline.Executor,
) (string, error) {
	if state != nil && state.compactionRecovery == nil {
		state.compactionRecovery = &compactionRecoveryEvidence{}
	}
	return a.summaryForCompactionChain(ctx, cacheKey, ref, threadID, model, state, executor, make(map[string]struct{}))
}

func (a *remoteCompactionAdapter) summaryForCompactionChain(
	ctx context.Context,
	cacheKey string,
	ref *remoteCompactionReference,
	threadID string,
	model string,
	state *PersistenceState,
	executor pipeline.Executor,
	ancestors map[string]struct{},
) (string, error) {
	if ref == nil || ref.ID == "" || threadID == "" && !isSealedLocalCompactionReference(ref) {
		return "", errors.New("remote compaction local fallback requires a compaction id and Codex thread id")
	}
	if isSealedLocalCompactionReference(ref) {
		// Authenticate every capsule before consulting caches. The client carries
		// everything needed to resume after a restart or request-log cleanup.
		return a.openCompactionCheckpoint(ctx, ref, state, ref.EncryptedContent)
	}
	if _, seen := ancestors[cacheKey]; seen {
		return "", fmt.Errorf("remote compaction history contains a cycle at %q", ref.ID)
	}
	if len(ancestors) >= remoteCompactionMaxSourceDepth {
		return "", fmt.Errorf("remote compaction history exceeds %d generations", remoteCompactionMaxSourceDepth)
	}
	ownerKey := remoteCompactionOwnerCacheKey(state, cacheKey)
	if ownerKey == "" {
		return "", errors.New("request history is unavailable without an authenticated API key and project")
	}
	if cached, ok := a.summaries.Get(ownerKey); ok {
		if summary, valid := cached.(string); valid && summary != "" {
			return summary, nil
		}
	}
	if a.systemService != nil {
		sealed, err := a.systemService.LoadLocalCompactionCheckpoint(ctx, state.APIKey.ProjectID, state.APIKey.ID, cacheKey)
		if err != nil {
			return "", err
		}
		if sealed != "" {
			summary, err := a.openCompactionCheckpoint(ctx, ref, state, sealed)
			if err != nil {
				return "", err
			}
			a.summaries.SetDefault(ownerKey, summary)
			return summary, nil
		}
	}

	ancestors[cacheKey] = struct{}{}
	defer delete(ancestors, cacheKey)

	summary, source, err := a.findStoredSummaryOrSource(ctx, cacheKey, ref, threadID, state)
	if err != nil {
		return "", err
	}
	if summary == "" {
		if source == nil {
			return "", &llm.ResponseError{
				StatusCode: http.StatusBadRequest,
				Detail: llm.ErrorDetail{
					Code:    "compaction_history_unavailable",
					Type:    "invalid_request_error",
					Param:   "input",
					Message: fmt.Sprintf("Retained history for compaction %q is unavailable; restore its source history or start a new conversation with an explicit summary", ref.ID),
				},
			}
		}
		source, err = a.prepareCheckpointMigrationWindow(ctx, source, state)
		if err != nil {
			return "", err
		}
	}

	sourceDepth := len(ancestors)
	generate := func() (any, error) {
		if cached, ok := a.summaries.Get(ownerKey); ok {
			if summary, valid := cached.(string); valid && summary != "" {
				return summary, nil
			}
		}

		generated := summary
		if generated == "" {
			log.Warn(ctx, "generating text compaction fallback from authenticated history",
				log.String("compaction_id", ref.ID),
				log.Int("source_depth", sourceDepth),
				log.String("recovery_kind", "text_summary"))
			var generateErr error
			generated, generateErr = a.generateLocalSummary(ctx, cacheKey, source, state, executor)
			if generateErr != nil {
				return "", generateErr
			}
		}
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := a.retainCompactionSummary(persistCtx, cacheKey, ref, state, generated); err != nil {
			return "", fmt.Errorf("retain compaction checkpoint: %w", err)
		}

		a.summaries.SetDefault(ownerKey, generated)
		return generated, nil
	}
	var value any
	seen := map[string]bool{cacheKey: true}
	for {
		var previous *remoteCompactionReference
		if source != nil {
			previous, _, _, err = parseRemoteCompactionRequest(source.body)
			if err != nil {
				return "", err
			}
			if previous != nil {
				key := remoteCompactionCacheKey(previous)
				if seen[key] || len(seen) >= remoteCompactionMaxSourceDepth {
					return "", checkpointSummaryError("compaction_source_invalid", "Checkpoint source is cyclic or exceeds the migration limit")
				}
				seen[key] = true
			}
		}
		if previous != nil && a.checkpointSourceWasRejected(ctx, state, previous) {
			log.Info(ctx, "restoring previously rejected checkpoint source",
				log.String("compaction_id", previous.ID))
			source, err = a.expandRejectedCheckpointWindow(ctx, source, previous, state)
			if err != nil {
				return "", err
			}
			continue
		}
		value, err = waitForCompactionFlight(ctx, &a.summaryGenerator, ownerKey, generate)
		rejected, ok := errors.AsType[*compactionSourceRejectedError](err)
		if !ok || source == nil || previous == nil || ctx.Err() != nil || remoteCompactionCacheKey(previous) != rejected.cacheKey {
			break
		}
		a.rememberCheckpointSourceRejection(ctx, state, previous, rejected)
		// No intermediate summary, and no recursive expansion of an ancestor the
		// provider has not rejected. Leave the parent's flight before restoration.
		source, err = a.expandRejectedCheckpointWindow(ctx, source, previous, state)
		if err != nil {
			return "", err
		}
	}
	if err != nil {
		return "", err
	}

	summary, ok := value.(string)
	if !ok || summary == "" {
		return "", errors.New("local compaction summary is empty")
	}

	return summary, nil
}

func remoteCompactionOwnerCacheKey(state *PersistenceState, cacheKey string) string {
	if state == nil || state.APIKey == nil {
		return ""
	}
	return fmt.Sprintf("v2:%d:%d:%s", state.APIKey.ProjectID, state.APIKey.ID, cacheKey)
}

func (a *remoteCompactionAdapter) adaptStoredCompactionSource(
	ctx context.Context,
	source *remoteCompactionSource,
	state *PersistenceState,
	executor pipeline.Executor,
	ancestors map[string]struct{},
) (*remoteCompactionSource, error) {
	ref, threadID, model, err := parseRemoteCompactionRequest(source.body)
	if err != nil {
		return nil, err
	}
	if ref == nil {
		return source, nil
	}
	summary, err := a.summaryForCompactionChain(ctx, remoteCompactionCacheKey(ref), ref, threadID, model, state, executor, ancestors)
	if err != nil {
		return nil, fmt.Errorf("restore earlier compaction %q: %w", ref.ID, err)
	}
	body, err := replaceRemoteCompactionWithLocalSummary(source.body, summary)
	if err != nil {
		return nil, err
	}
	return &remoteCompactionSource{body: body, headers: source.headers}, nil
}

func (a *remoteCompactionAdapter) findStoredSummaryOrSource(
	ctx context.Context,
	cacheKey string,
	ref *remoteCompactionReference,
	threadID string,
	state *PersistenceState,
) (string, *remoteCompactionSource, error) {
	if source, err := a.loadNativeCompactionSource(ctx, ref, state); err != nil || source != nil {
		return "", source, err
	}
	if a.requestService == nil || state == nil || state.APIKey == nil {
		return "", nil, errors.New("request history is unavailable")
	}
	stored, err := a.requestService.FindCompletedResponsesRequestByCompactionKey(ctx, state.APIKey.ID, state.APIKey.ProjectID, cacheKey)
	if err != nil {
		return "", nil, err
	}
	if stored != nil {
		summary, loadErr := a.loadStoredCompactionSummary(ctx, stored)
		if loadErr != nil || summary != "" {
			return summary, nil, loadErr
		}
	}

	recent, err := a.requestService.FindRecentCompletedRequestMetadata(
		ctx,
		state.APIKey.ID,
		state.APIKey.ProjectID,
		"",
		llm.APIFormatOpenAIResponse,
		remoteCompactionHistoryLookupLimit,
	)
	if err != nil {
		return "", nil, err
	}

	var source *remoteCompactionSource
	replay := newLocalCompactionReplay(ref)
	for _, metadata := range recent {
		storedCacheKey := storedRemoteCompactionCacheKey(metadata.RequestHeaders)
		if source != nil && storedCacheKey != cacheKey {
			continue
		}

		storedThreadID := storedRemoteCompactionThreadID(metadata.RequestHeaders)
		// Skip unrelated Codex threads before loading request bodies, which may each
		// contain an entire long-running conversation. Missing legacy headers still
		// fall through to the body-level compatibility check below.
		if storedCacheKey != cacheKey && storedThreadID != "" && storedThreadID != threadID {
			continue
		}

		prior, loadErr := a.requestService.GetRequestByID(ctx, metadata.ID)
		if loadErr != nil {
			return "", nil, loadErr
		}

		var executions []*ent.RequestExecution
		if storedCacheKey == cacheKey {
			summary, summaryErr := a.loadStoredCompactionSummary(ctx, prior)
			if summaryErr != nil || summary != "" {
				return summary, nil, summaryErr
			}
		}

		if source != nil {
			continue
		}

		body, loadErr := a.requestService.LoadRequestBody(ctx, prior)
		if loadErr != nil {
			return "", nil, loadErr
		}
		if summary := replay.summaryFromBody(body); summary != "" {
			return summary, nil, nil
		}
		if !isMatchingCompactionSource(body, threadID) {
			continue
		}

		if executions == nil {
			executions, loadErr = prior.QueryExecutions().All(ctx)
			if loadErr != nil {
				return "", nil, fmt.Errorf("query compaction source executions: %w", loadErr)
			}
		}
		for _, execution := range executions {
			if execution.Status != requestexecution.StatusCompleted {
				continue
			}
			responseBody, loadErr := a.requestService.LoadRequestExecutionResponseBody(ctx, execution)
			if loadErr != nil {
				return "", nil, loadErr
			}
			if responseContainsCompactionReference(responseBody, ref) {
				source = &remoteCompactionSource{
					body:    append([]byte(nil), body...),
					headers: decodeStoredHeaders(prior.RequestHeaders),
				}
				break
			}
		}
	}

	if source != nil {
		source, err = a.resolveCompactionSourceContinuation(ctx, source, state)
		if err != nil {
			return "", nil, err
		}
	}
	if source != nil && a.systemService != nil && !isLocalCompactionReference(ref) {
		if err := a.retainNativeCompactionSource(ctx, ref, state, source); err != nil {
			return "", nil, fmt.Errorf("retain recovered native compaction source: %w", err)
		}
	}
	return "", source, nil
}

func (a *remoteCompactionAdapter) loadStoredCompactionSummary(ctx context.Context, prior *ent.Request) (string, error) {
	responseBody, err := a.requestService.LoadResponseBody(ctx, prior)
	if err != nil {
		return "", err
	}
	if summary := extractAssistantOutputText(responseBody); summary != "" {
		return summary, nil
	}
	executions, err := prior.QueryExecutions().Where(requestexecution.StatusEQ(requestexecution.StatusCompleted)).Order(ent.Desc(requestexecution.FieldID)).All(ctx)
	if err != nil {
		return "", fmt.Errorf("query local compaction bridge executions: %w", err)
	}
	for _, execution := range executions {
		executionBody, responseErr := a.requestService.LoadRequestExecutionResponseBody(ctx, execution)
		if responseErr != nil {
			return "", responseErr
		}
		if summary := extractAssistantOutputText(executionBody); summary != "" {
			return summary, nil
		}
	}
	return "", nil
}

func (a *remoteCompactionAdapter) generateLocalSummary(
	ctx context.Context,
	cacheKey string,
	source *remoteCompactionSource,
	state *PersistenceState,
	executor pipeline.Executor,
) (string, error) {
	return a.generateCompaction(ctx, cacheKey, source, state, executor, false)
}

func (a *remoteCompactionAdapter) generateCompaction(
	ctx context.Context,
	cacheKey string,
	source *remoteCompactionSource,
	state *PersistenceState,
	executor pipeline.Executor,
	native bool,
) (string, error) {
	var err error
	source, err = a.resolveCompactionSourceContinuation(ctx, source, state)
	if err != nil {
		return "", err
	}
	if !native {
		source, err = prepareCheckpointSummarySource(ctx, source, state)
		if err != nil {
			return "", err
		}
	}
	body, err := buildLocalCompactionRequest(source.body)
	if err != nil {
		return "", err
	}

	headers := source.headers.Clone()
	headers.Del("Authorization")
	headers.Del("Content-Length")
	if native {
		body, err = buildNativeCompactionMigrationRequest(source.body)
		if err != nil {
			return "", err
		}
		headers.Set(nativeCompactionMigrationHeader, cacheKey)
	} else {
		headers.Set(remoteCompactionCacheHeader, cacheKey)
		updateCompactionImplementationHeader(headers)
	}

	logRequest := &httpclient.Request{
		Method:      http.MethodPost,
		Headers:     headers.Clone(),
		ContentType: "application/json",
		Body:        body,
		RequestType: string(llm.RequestTypeChat),
		APIFormat:   string(llm.APIFormatOpenAIResponse),
	}
	bridgeRequest, err := responses.NewInboundTransformer().TransformRequest(ctx, logRequest)
	if err != nil {
		return "", fmt.Errorf("parse local compaction bridge request: %w", err)
	}
	bridgeRequest.RawRequest = logRequest

	var bridgeRecord *ent.Request
	if a.requestService != nil {
		bridgeRecord, err = a.requestService.CreateRequest(ctx, bridgeRequest, logRequest, llm.APIFormatOpenAIResponse)
		if err != nil {
			return "", fmt.Errorf("persist local compaction bridge request: %w", err)
		}
	}

	var attemptErrors []error
	for _, candidate := range state.ChannelModelsCandidates {
		if candidate == nil || candidate.Channel == nil || candidate.Channel.Type != channel.TypeCodex || len(candidate.Models) == 0 {
			continue
		}

		summary, attemptErr := a.generateCompactionWithCandidate(
			ctx,
			body,
			headers,
			bridgeRecord,
			candidate,
			state,
			executor,
			native,
		)
		if attemptErr == nil {
			if !native {
				if err := validateCheckpointSummary(summary); err != nil {
					return "", err
				}
			}
			return summary, nil
		}
		attemptErrors = append(attemptErrors, attemptErr)
		if ctx.Err() != nil {
			break
		}
	}

	err = errors.Join(attemptErrors...)
	if err == nil {
		err = errors.New("no unsupported Codex candidate was available for local compaction")
	}
	if bridgeRecord != nil {
		status := request.StatusFailed
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			status = request.StatusCanceled
		}
		failure := responses.NewInboundTransformer().TransformError(ctx, err)
		if updateErr := a.requestService.UpdateRequestStatusExternalIDAndResponseBody(
			context.WithoutCancel(ctx), bridgeRecord, status, "", objects.JSONRawMessage(failure.Body), nil,
		); updateErr != nil {
			log.Warn(ctx, "failed to persist local compaction bridge request error", log.Cause(updateErr))
		}
	}

	return "", err
}

func (a *remoteCompactionAdapter) generateCompactionWithCandidate(
	ctx context.Context,
	body []byte,
	headers http.Header,
	bridgeRecord *ent.Request,
	candidate *ChannelModelsCandidate,
	parentState *PersistenceState,
	executor pipeline.Executor,
	native bool,
) (string, error) {
	rawRequest := &httpclient.Request{
		Method:      http.MethodPost,
		Headers:     headers.Clone(),
		ContentType: "application/json",
		Body:        append([]byte(nil), body...),
		RequestType: string(llm.RequestTypeChat),
		APIFormat:   string(llm.APIFormatOpenAIResponse),
	}
	rawRequest.Headers.Del(remoteCompactionCacheHeader)
	rawRequest.Headers.Del(nativeCompactionMigrationHeader)
	rawRequest.Headers.Del("X-Axonhub-Unified-History-Segment")
	// Local bridge generation is a gateway-authored summary turn rather than a
	// continuation of the client's upstream turn. Never replay an opaque state
	// token minted by the channel that handled the preceding client request.
	rawRequest.Headers.Del(codexTurnStateHeader)

	bridgeRequest, err := responses.NewInboundTransformer().TransformRequest(ctx, rawRequest)
	if err != nil {
		return "", err
	}
	bridgeRequest.RawRequest = rawRequest

	attemptState := &PersistenceState{
		responsesRejectedStatusRules: parentState.responsesRejectedStatusRules,
		compactionRecovery:           parentState.compactionRecovery,
		APIKey:                       parentState.APIKey,
		RequestService:               a.requestService,
		UsageLogService:              a.usageLogService,
		SystemService:                a.systemService,
		ChannelService:               parentState.ChannelService,
		Settings:                     parentState.Settings,
		Proxy:                        parentState.Proxy,
		OriginalModel:                bridgeRequest.Model,
		RawRequest:                   rawRequest,
		LlmRequest:                   bridgeRequest,
		OriginalRequestStream:        bridgeRequest.Stream,
		Request:                      bridgeRecord,
		ChannelModelsCandidates:      []*ChannelModelsCandidate{candidate},
	}
	_, outbound := NewPersistentTransformers(attemptState, responses.NewInboundTransformer())
	providerRequest, err := outbound.TransformRequest(ctx, bridgeRequest)
	if err != nil {
		return "", err
	}
	providerRequest = httpclient.MergeInboundRequest(providerRequest, bridgeRequest.RawRequest)
	providerRequest, err = httpclient.FinalizeAuthHeaders(providerRequest)
	if err != nil {
		return "", fmt.Errorf("finalize local compaction bridge authentication: %w", err)
	}

	compatibility := applyResponsesRejectedStatusCompatibility(outbound)
	azureHistory := applyAzureResponsesHistoryCompatibility(outbound)
	requestMiddlewares := []pipeline.Middleware{
		applyPassThroughRequestBody(outbound, nil),
		applyOverrideRequestBody(outbound),
		applyUserAgentPassThrough(outbound),
		applyOverrideRequestHeaders(outbound),
		applyCodexIdentityPolicy(outbound),
		recoverResponsesAgentMessages(outbound, a.systemService),
		compatibility,
		azureHistory,
		finalizeTransportRequest(outbound),
	}
	if native && parentState.RawProviderRequest != nil {
		// Both the retained content and destination headers are already effective
		// wire values. Reapplying overrides or identity hashing would change them.
		providerRequest.Body = append([]byte(nil), body...)
		providerRequest.JSONBody = nil
		providerRequest.Headers = headers.Clone()
		providerRequest.Headers.Set("Authorization", parentState.RawProviderRequest.Headers.Get("Authorization"))
		providerRequest.Auth = parentState.RawProviderRequest.Auth
		providerRequest.Headers.Del(nativeCompactionMigrationHeader)
		providerRequest.Headers.Del(codexTurnStateHeader)
		requestMiddlewares = []pipeline.Middleware{
			recoverResponsesAgentMessages(outbound, a.systemService), compatibility, azureHistory, finalizeTransportRequest(outbound),
		}
	}
	for _, middleware := range requestMiddlewares {
		providerRequest, err = middleware.OnOutboundRawRequest(ctx, providerRequest)
		if err != nil {
			return "", err
		}
	}
	providerRequest.Headers.Del(remoteCompactionCacheHeader)

	customizedExecutor := outbound.CustomizeExecutor(executor)
	perf := &biz.PerformanceRecord{
		ChannelID: candidate.Channel.ID,
		StartTime: time.Now(),
		Stream:    true,
	}
	attemptState.Perf = perf
	stream, executionRecord, err := a.startLocalCompactionStream(ctx, outbound, providerRequest, customizedExecutor, compatibility, azureHistory)
	if err != nil {
		err = rejectedCompactionSourceError(attemptState.RawProviderRequest, err)
		if rejected, ok := errors.AsType[*compactionSourceRejectedError](err); ok && ctx.Err() == nil {
			provider := responsesMetadataKey(candidate.Channel.ID, attemptState.RawProviderRequest)
			parentState.compactionRecovery.rejectSource(provider, rejected.cacheKey)
			return "", &compactionSourceRejectedError{cause: rejected.cause, cacheKey: rejected.cacheKey, provider: provider}
		}
		return "", err
	}
	stream = maybeRepairDelayedCodexResponsesTerminal(
		ctx,
		outbound,
		stream,
		delayedCodexResponsesTerminalGracePeriod,
		newDelayedCodexResponsesUsageRecorder(ctx, attemptState, candidate.Channel.Name),
	)
	defer func() {
		_ = stream.Close()
	}()

	chunks, err := collectLocalCompactionBridgeStream(stream, perf)
	if err != nil {
		err = normalizeLocalCompactionError(ctx, outbound, err)
		a.markBridgeStreamFailed(ctx, executionRecord, err)
		return "", err
	}

	responseBody, meta, err := outbound.AggregateStreamChunks(ctx, providerRequest, chunks)
	if err != nil {
		err = normalizeLocalCompactionError(ctx, outbound, err)
		a.markBridgeExecutionFailed(ctx, executionRecord, err)
		return "", err
	}
	summary := extractAssistantOutputText(responseBody)
	if native {
		summary, err = extractNativeCompactionMigration(responseBody)
		if err != nil {
			a.markBridgeExecutionFailed(ctx, executionRecord, err)
			return "", err
		}
		ref, parseErr := nativeMigrationReference(summary)
		if parseErr != nil {
			return "", parseErr
		}
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := a.retainNativeCompactionSource(persistCtx, ref, parentState, &remoteCompactionSource{body: providerRequest.Body}); err != nil {
			return "", err
		}
	}
	if summary == "" {
		err = errors.New("local compaction provider returned no assistant summary")
		a.markBridgeExecutionFailed(ctx, executionRecord, err)
		// Keep the provider's final response for diagnosis. Without it a tool-only
		// answer, refusal and empty completion all look like the same local error.
		if executionRecord != nil && a.requestService != nil {
			if persistErr := a.requestService.UpdateRequestExecutionFinalized(context.WithoutCancel(ctx), executionRecord, requestexecution.StatusFailed, err.Error(), meta.ID, responseBody, nil, "", nil); persistErr != nil {
				log.Warn(ctx, "failed to persist empty local compaction response", log.Cause(persistErr))
			}
		}
		return "", err
	}
	a.finalizeCompactionGeneration(ctx, attemptState, executionRecord, providerRequest, responseBody, meta)
	return summary, nil
}

func (a *remoteCompactionAdapter) finalizeCompactionGeneration(
	ctx context.Context,
	attemptState *PersistenceState,
	executionRecord *ent.RequestExecution,
	providerRequest *httpclient.Request,
	responseBody []byte,
	meta llm.ResponseMeta,
) {
	perf := attemptState.Perf
	bridgeRecord := attemptState.Request
	if meta.Usage != nil {
		if tokenCount := meta.Usage.GetCompletionTokens(); tokenCount != nil {
			perf.CompletionTokens = *tokenCount
		}
	}
	if !perf.RequestCompleted {
		perf.MarkSuccess()
	}
	if attemptState.ChannelService != nil {
		attemptState.ChannelService.AsyncRecordPerformance(ctx, perf)
	}
	firstTokenLatencyMs, requestLatencyMs, _ := perf.Calculate()
	metrics := &biz.LatencyMetrics{LatencyMs: &requestLatencyMs}
	if perf.FirstTokenTime != nil {
		metrics.FirstTokenLatencyMs = &firstTokenLatencyMs
	}

	if bridgeRecord != nil && a.requestService != nil {
		persistCtx := context.WithoutCancel(ctx)
		if executionRecord != nil {
			if persistErr := a.requestService.UpdateRequestExecutionFinalized(persistCtx, executionRecord, requestexecution.StatusCompleted, "", meta.ID, responseBody, metrics, modelname.FromResponse(&httpclient.Response{Body: responseBody}, llm.APIFormat(providerRequest.APIFormat)), nil); persistErr != nil {
				log.Warn(persistCtx, "failed to persist local compaction bridge execution", log.Cause(persistErr))
			}
			if meta.Usage != nil && a.usageLogService != nil {
				if _, usageErr := a.usageLogService.CreateUsageLogFromRequest(persistCtx, bridgeRecord, executionRecord, meta.Usage); usageErr != nil {
					log.Warn(persistCtx, "failed to persist local compaction bridge usage", log.Cause(usageErr))
				}
			}
		}
		a.requestService.AssignRequestChannel(persistCtx, bridgeRecord, perf.ChannelID)
		if persistErr := a.requestService.UpdateRequestFinalized(persistCtx, bridgeRecord, request.StatusCompleted, meta.ID, responseBody, metrics); persistErr != nil {
			log.Warn(persistCtx, "failed to persist local compaction bridge response", log.Cause(persistErr))
		}
	}
}

func collectLocalCompactionBridgeStream(
	stream streams.Stream[*httpclient.StreamEvent],
	perf *biz.PerformanceRecord,
) ([]*httpclient.StreamEvent, error) {
	chunks := make([]*httpclient.StreamEvent, 0, 32)
	completed := false
	for stream.Next() {
		event := stream.Current()
		if event == nil {
			continue
		}
		if perf != nil && perf.FirstTokenTime == nil {
			perf.MarkFirstToken()
		}
		chunks = append(chunks, event)
		if IsTerminalStreamEvent(event) {
			if bytes.Equal(event.Data, llm.DoneStreamEvent.Data) {
				return nil, llm.ErrStreamIncomplete
			}
			if err := responses.StreamEventError(event); err != nil {
				return nil, err
			}
			outcome := classifyAcceptedTerminalEvent(event)
			if outcome != streamTerminalCompleted {
				return nil, &llm.ResponseError{StatusCode: http.StatusBadGateway, Detail: llm.ErrorDetail{
					Type: "upstream_error", Code: "compaction_summary_incomplete", Message: "Compaction summary did not complete: " + streamTerminalErrorMessage(event, outcome),
				}}
			}
			// [DONE] and a clean EOF cannot certify a durable summary. Require
			// the Responses completed event before publishing any generated text.
			completed = event.Type == "response.completed" || gjson.GetBytes(event.Data, "type").String() == "response.completed"
			if status := gjson.GetBytes(event.Data, "response.status").String(); status != "" && status != "completed" {
				completed = false
			}
			if !completed {
				return nil, llm.ErrStreamIncomplete
			}
			if perf != nil && !perf.RequestCompleted {
				perf.MarkSuccess()
			}
			break
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	if !completed {
		return nil, llm.ErrStreamIncomplete
	}

	return chunks, nil
}

func (a *remoteCompactionAdapter) markBridgeExecutionFailed(ctx context.Context, execution *ent.RequestExecution, err error) {
	if execution == nil || a.requestService == nil || err == nil {
		return
	}
	if updateErr := persistRequestExecutionFailure(context.WithoutCancel(ctx), a.requestService, execution, err, nil, "", nil); updateErr != nil {
		log.Warn(ctx, "failed to persist local compaction bridge error", log.Cause(updateErr))
	}
}

func (a *remoteCompactionAdapter) markBridgeStreamFailed(ctx context.Context, execution *ent.RequestExecution, err error) {
	a.markBridgeExecutionFailed(ctx, execution, err)
	if execution == nil || a.requestService == nil {
		return
	}
	// Preserve the same structured diagnostic for opening and partial-stream
	// failures, including attempts that will be followed by a safe retry.
	failure := responses.NewInboundTransformer().TransformError(ctx, err)
	status := requestexecution.StatusFailed
	if errors.Is(err, context.Canceled) {
		status = requestexecution.StatusCanceled
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if persistErr := a.requestService.UpdateRequestExecutionFinalized(persistCtx, execution, status, ExtractErrorMessage(err), "", failure.Body, nil, "", failure.Headers); persistErr != nil {
		log.Warn(persistCtx, "failed to persist local compaction stream failure", log.Cause(persistErr))
	}
}

func parseRemoteCompactionRequest(body []byte) (*remoteCompactionReference, string, string, error) {
	envelope, input, err := decodeResponsesInput(body)
	if err != nil {
		return nil, "", "", err
	}

	var ref *remoteCompactionReference
	for index, raw := range input {
		var item struct {
			Type             string `json:"type"`
			ID               string `json:"id"`
			EncryptedContent string `json:"encrypted_content"`
		}
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		if item.Type == remoteCompactionItemType || item.Type == legacyRemoteCompactionSummaryType {
			ref = &remoteCompactionReference{
				ID:               item.ID,
				EncryptedContent: item.EncryptedContent,
				Index:            index,
				requestBody:      body,
			}
		}
	}

	return ref, responseEnvelopeThreadID(envelope), responseEnvelopeModel(envelope), nil
}

func buildLocalCompactionGenerationRequest(body []byte, requestType llm.RequestType) ([]byte, error) {
	if requestType != llm.RequestTypeCompact {
		return buildLocalCompactionRequest(body)
	}

	envelope, input, err := decodeResponsesInput(body)
	if err != nil {
		return nil, err
	}
	input = prepareCompactionSummaryInput(envelope, input)
	input = append(input, localCompactionMessage(localCompactionPrompt))
	if err := setResponseEnvelopeInput(envelope, input); err != nil {
		return nil, err
	}
	setResponseEnvelopeBool(envelope, "stream", false)
	setResponseEnvelopeBool(envelope, "store", false)
	// A bridge cannot execute tools. Lite histories may carry additional_tools
	// even without a top-level tools field, so explicitly request a text turn.
	envelope["tool_choice"] = json.RawMessage(`"none"`)
	updateCompactionImplementationMetadata(envelope)

	return json.Marshal(envelope)
}

func buildLocalCompactionRequest(body []byte) ([]byte, error) {
	envelope, input, err := decodeResponsesInput(body)
	if err != nil {
		return nil, err
	}

	triggerIndex := -1
	for index, raw := range input {
		if rawInputItemType(raw) == remoteCompactionTriggerType {
			triggerIndex = index
		}
	}
	if triggerIndex < 0 {
		return nil, errors.New("stored compaction source has no compaction_trigger item")
	}

	input[triggerIndex] = localCompactionMessage(localCompactionPrompt)
	input = input[:triggerIndex+1]
	input = prepareCompactionSummaryInput(envelope, input)
	if err := setResponseEnvelopeInput(envelope, input); err != nil {
		return nil, err
	}
	setResponseEnvelopeBool(envelope, "stream", true)
	envelope["tool_choice"] = json.RawMessage(`"none"`)
	updateCompactionImplementationMetadata(envelope)

	return json.Marshal(envelope)
}

// A generated handoff has its own text contract. Prior output schemas and
// configuration updates must not constrain the summary or re-enable tools.
// Preserve the conversation and provider-owned state for native replay.
func prepareCompactionSummaryInput(envelope map[string]json.RawMessage, input []json.RawMessage) []json.RawMessage {
	delete(envelope, "text")
	kept := make([]json.RawMessage, 0, len(input))
	for _, item := range input {
		if rawInputItemType(item) != "configuration_update" {
			kept = append(kept, item)
		}
	}
	return kept
}

func replaceRemoteCompactionWithLocalSummary(body []byte, summary string) ([]byte, error) {
	if strings.TrimSpace(summary) == "" {
		return nil, errors.New("local compaction summary is empty")
	}
	envelope, input, err := decodeResponsesInput(body)
	if err != nil {
		return nil, err
	}

	lastCompaction := -1
	for index, raw := range input {
		switch rawInputItemType(raw) {
		case remoteCompactionItemType, legacyRemoteCompactionSummaryType:
			lastCompaction = index
		}
	}
	if lastCompaction < 0 {
		return nil, errors.New("Responses request has no remote compaction item")
	}

	adapted := make([]json.RawMessage, 0, len(input))
	for index, raw := range input {
		switch rawInputItemType(raw) {
		case remoteCompactionItemType, legacyRemoteCompactionSummaryType:
			if index == lastCompaction {
				adapted = append(adapted, localCompactionMessage(localCompactionSummaryPrefix+"\n"+summary))
			}
		default:
			adapted = append(adapted, raw)
		}
	}
	if err := setResponseEnvelopeInput(envelope, adapted); err != nil {
		return nil, err
	}

	return json.Marshal(envelope)
}

func decodeResponsesInput(body []byte) (map[string]json.RawMessage, []json.RawMessage, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, nil, fmt.Errorf("decode Responses request: %w", err)
	}
	var input []json.RawMessage
	if raw := envelope["input"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &input); err != nil {
			var text string
			if json.Unmarshal(raw, &text) != nil {
				return nil, nil, fmt.Errorf("decode Responses input: %w", err)
			}
			input = responseSessionInputItems(raw)
		}
	}

	return envelope, input, nil
}

func setResponseEnvelopeInput(envelope map[string]json.RawMessage, input []json.RawMessage) error {
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	envelope["input"] = raw

	return nil
}

func setResponseEnvelopeBool(envelope map[string]json.RawMessage, key string, value bool) {
	if value {
		envelope[key] = json.RawMessage("true")
	} else {
		envelope[key] = json.RawMessage("false")
	}
}

func responseEnvelopeThreadID(envelope map[string]json.RawMessage) string {
	var metadata map[string]json.RawMessage
	if json.Unmarshal(envelope["client_metadata"], &metadata) != nil {
		return ""
	}
	var threadID string
	_ = json.Unmarshal(metadata["thread_id"], &threadID)

	return threadID
}

func responseEnvelopeModel(envelope map[string]json.RawMessage) string {
	var model string
	_ = json.Unmarshal(envelope["model"], &model)

	return model
}

func rawInputItemType(raw json.RawMessage) string {
	var item struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &item)

	return item.Type
}

func localCompactionMessage(text string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{
		"type": "message",
		"role": "user",
		"content": []map[string]string{{
			"type": "input_text",
			"text": text,
		}},
	})

	return raw
}

func updateCompactionImplementationMetadata(envelope map[string]json.RawMessage) {
	var metadata map[string]json.RawMessage
	if json.Unmarshal(envelope["client_metadata"], &metadata) != nil {
		return
	}
	var turnMetadata string
	if json.Unmarshal(metadata["x-codex-turn-metadata"], &turnMetadata) != nil || turnMetadata == "" {
		return
	}
	updated := updateCompactionImplementationJSON(turnMetadata)
	raw, err := json.Marshal(updated)
	if err != nil {
		return
	}
	metadata["x-codex-turn-metadata"] = raw
	raw, err = json.Marshal(metadata)
	if err == nil {
		envelope["client_metadata"] = raw
	}
}

func updateCompactionImplementationHeader(headers http.Header) {
	value := headers.Get("X-Codex-Turn-Metadata")
	if value != "" {
		headers.Set("X-Codex-Turn-Metadata", updateCompactionImplementationJSON(value))
	}
}

func updateCompactionImplementationJSON(value string) string {
	var metadata map[string]any
	if json.Unmarshal([]byte(value), &metadata) != nil {
		return value
	}
	compaction, ok := metadata["compaction"].(map[string]any)
	if !ok {
		return value
	}
	compaction["implementation"] = "responses"
	raw, err := json.Marshal(metadata)
	if err != nil {
		return value
	}

	return string(raw)
}

func isMatchingCompactionSource(body []byte, threadID string) bool {
	envelope, input, err := decodeResponsesInput(body)
	if err != nil || responseEnvelopeThreadID(envelope) != threadID {
		return false
	}
	for _, raw := range input {
		if rawInputItemType(raw) == remoteCompactionTriggerType {
			return true
		}
	}

	return false
}

func responseContainsCompactionReference(body []byte, ref *remoteCompactionReference) bool {
	if ref == nil || ref.ID == "" || ref.EncryptedContent == "" || len(body) == 0 {
		return false
	}
	var envelope struct {
		Output []struct {
			Type             string `json:"type"`
			ID               string `json:"id"`
			EncryptedContent string `json:"encrypted_content"`
		} `json:"output"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return false
	}
	for _, item := range envelope.Output {
		if (item.Type == remoteCompactionItemType || item.Type == legacyRemoteCompactionSummaryType) &&
			item.ID == ref.ID && item.EncryptedContent == ref.EncryptedContent {
			return true
		}
	}

	return false
}

func extractAssistantOutputText(body []byte) string {
	var envelope struct {
		Output []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	var pieces []string
	for _, item := range envelope.Output {
		if item.Type != "message" || item.Role != "assistant" {
			continue
		}
		for _, part := range item.Content {
			if part.Type == "output_text" && part.Text != "" {
				pieces = append(pieces, part.Text)
			}
		}
	}

	return strings.Join(pieces, "\n")
}

func remoteCompactionCacheKey(ref *remoteCompactionReference) string {
	content := ref.EncryptedContent
	if isSealedLocalCompactionReference(ref) {
		// The generation's persisted identity is allocated before its summary is
		// available. V2 contents are authenticated separately on every restore.
		content = localCompactionSealedReferencePrefix
	}
	hash := sha256.Sum256([]byte(ref.ID + "\x00" + content))

	return hex.EncodeToString(hash[:])
}

func storedRemoteCompactionCacheKey(rawHeaders []byte) string {
	return storedHeaderValue(rawHeaders, remoteCompactionCacheHeader)
}

func storedRemoteCompactionThreadID(rawHeaders []byte) string {
	return storedHeaderValue(rawHeaders, "Thread-Id")
}

func storedHeaderValue(rawHeaders []byte, name string) string {
	headers := decodeStoredHeaders(rawHeaders)
	if value := headers.Get(name); value != "" {
		return value
	}
	for key, values := range headers {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0]
		}
	}

	return ""
}

func decodeStoredHeaders(raw []byte) http.Header {
	headers := make(http.Header)
	_ = json.Unmarshal(raw, &headers)

	return headers
}

func cloneRawRequest(source *httpclient.Request) *httpclient.Request {
	if source == nil {
		return nil
	}
	cloned := *source
	cloned.Headers = source.Headers.Clone()
	cloned.Body = append([]byte(nil), source.Body...)
	cloned.JSONBody = append([]byte(nil), source.JSONBody...)

	return &cloned
}

func rawRequestPayload(request *httpclient.Request) []byte {
	if request == nil {
		return nil
	}
	if len(request.Body) > 0 {
		return request.Body
	}

	return request.JSONBody
}

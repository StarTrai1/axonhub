package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
)

// TransformStream transforms the unified llm.Response stream to OpenAI Responses API SSE events.
func (t *InboundTransformer) TransformStream(
	ctx context.Context,
	stream streams.Stream[*llm.Response],
) (streams.Stream[*httpclient.StreamEvent], error) {
	stream = streams.MapErr(stream, func(resp *llm.Response) (*llm.Response, error) {
		return mapResponseFunctionNames(resp, false), nil
	})
	return &responsesInboundStream{
		source:              stream,
		ctx:                 ctx,
		toolCalls:           make(map[int]*llm.ToolCall),
		transformerMetadata: make(map[string]any),
		pendingReasoning:    make(map[string][]string),
	}, nil
}

// responsesInboundStream implements the stateful stream transformation.
//
//nolint:containedctx // Checked.
type responsesInboundStream struct {
	source streams.Stream[*llm.Response]
	ctx    context.Context

	// State tracking
	hasStarted              bool
	hasResponseCreated      bool
	hasMessageItemStarted   bool
	hasReasoningItemStarted bool
	hasReasoningSummaryPart bool
	hasContentPartStarted   bool
	hasFinished             bool
	responseCompleted       bool
	pendingAnnotations      []llm.Annotation

	// Response metadata
	responseID string
	model      string
	createdAt  int64

	// Content tracking
	outputIndex           int
	contentIndex          int
	sequenceNumber        int
	currentItemID         string
	currentMessagePhase   *string
	currentContentRefusal bool

	// Content accumulation for items (used for emitting done events)
	accumulatedText               strings.Builder
	accumulatedReasoning          strings.Builder
	accumulatedReasoningSignature strings.Builder
	currentReasoningSourceID      string
	pendingReasoning              map[string][]string
	pendingReasoningOrder         []string

	// Tool call tracking
	toolCalls           map[int]*llm.ToolCall
	currentToolCallIdx  int
	toolCallItemStarted map[int]bool
	toolCallOutputIndex map[int]int // Maps tool call index to output index

	// Response accumulation using streamAggregator
	usage               *llm.Usage
	aggregator          *streamAggregator
	transformerMetadata map[string]any
	searchIndexes       map[string]int
	responseHeaders     http.Header
	responseHeadersSent bool

	// Event queue
	eventQueue []*httpclient.StreamEvent
	queueIndex int
	err        error

	// Error event tracking - when true, we've already emitted an error event
	// to the client so Err() should return nil to avoid double error emission
	errorEventEmitted bool
}

func (s *responsesInboundStream) enqueueEvent(ev *StreamEvent) error {
	ev.SequenceNumber = s.sequenceNumber
	s.sequenceNumber++

	eventData, err := json.Marshal(ev)
	if err != nil {
		return err
	}

	streamEvent := &httpclient.StreamEvent{
		Type: string(ev.Type),
		Data: eventData,
	}
	s.attachResponseHeaders(streamEvent)

	s.eventQueue = append(s.eventQueue, streamEvent)

	// Use aggregator to accumulate state for response.completed
	if s.aggregator == nil {
		s.aggregator = newStreamAggregator()
	}

	s.aggregator.processEvent(ev)

	return nil
}

//nolint:maintidx,gocognit // It is complex and hard to split.
func (s *responsesInboundStream) Next() bool {
	// If we have events in the queue, return them first
	if s.queueIndex < len(s.eventQueue) {
		return true
	}

	// Once a terminal outcome is emitted, do not convert a later source error
	// into a second terminal event.
	if s.responseCompleted {
		return false
	}

	// Clear the queue and reset index for new events
	s.eventQueue = nil
	s.queueIndex = 0

	// Try to get the next chunk from source
	if !s.source.Next() {
		if s.err == nil && !s.errorEventEmitted && s.source.Err() == nil && s.hasFinished {
			if err := s.enqueueTerminalResponse(); err != nil {
				s.err = err
				return false
			}
			return s.Next()
		}

		// Source stream ended - check if we need to emit an error event
		if s.err == nil && !s.errorEventEmitted && s.source.Err() != nil {
			sourceErr := s.source.Err()
			// Don't emit error event for client cancellation
			if errors.Is(sourceErr, context.Canceled) {
				slog.DebugContext(s.ctx, "stream canceled by client")
				return false
			}
			if errors.Is(sourceErr, context.DeadlineExceeded) {
				slog.DebugContext(s.ctx, "stream deadline exceeded")
				return false
			}
			// Emit an error event for upstream failures
			if err := s.emitStreamErrorEvent(sourceErr); err != nil {
				s.err = fmt.Errorf("failed to enqueue stream error event: %w", err)
				return false
			}

			return s.Next()
		}

		return false
	}

	chunk := s.source.Current()
	if chunk == nil {
		return s.Next() // Try next chunk
	}

	// GPT-6 Astra steering acknowledgements are protocol events without a
	// unified chat-completion representation. Preserve them verbatim so the
	// downstream Responses WebSocket client can observe accepted/pending/failed
	// steering and make the required follow-up decision.
	if len(chunk.RawResponsesEvent) > 0 {
		var event map[string]json.RawMessage
		if err := json.Unmarshal(chunk.RawResponsesEvent, &event); err != nil {
			s.err = fmt.Errorf("failed to decode Responses protocol event: %w", err)
			return false
		}
		if event == nil {
			s.err = fmt.Errorf("responses protocol event must be an object")
			return false
		}
		var eventType string
		if err := json.Unmarshal(event["type"], &eventType); err != nil || eventType == "" {
			s.err = fmt.Errorf("responses protocol event is missing type")
			return false
		}
		sequenceNumber, err := json.Marshal(s.sequenceNumber)
		if err != nil {
			s.err = fmt.Errorf("failed to encode Responses protocol sequence number: %w", err)
			return false
		}
		s.sequenceNumber++
		event["sequence_number"] = sequenceNumber
		data, err := json.Marshal(event)
		if err != nil {
			s.err = fmt.Errorf("failed to encode Responses protocol event: %w", err)
			return false
		}
		s.eventQueue = append(s.eventQueue, &httpclient.StreamEvent{
			Type: eventType,
			Data: data,
		})
		return s.Next()
	}

	// Handle [DONE] marker
	if chunk.Object == "[DONE]" {
		return s.Next() // Try next chunk
	}

	if headers, ok := responseTransportHeaders(chunk.TransformerMetadata); ok {
		s.responseHeaders = headers
	}
	if raw, ok := rawResponseMetadataEvent(chunk.TransformerMetadata); ok {
		event := &httpclient.StreamEvent{
			Type: string(StreamEventTypeResponseMetadata),
			Data: raw,
		}
		s.attachResponseHeaders(event)
		s.eventQueue = append(s.eventQueue, event)
		return s.Next()
	}

	// Initialize response metadata from first chunk
	if s.responseID == "" {
		s.responseID = translatedResponseID(chunk)
	}

	if s.model == "" && chunk.Model != "" {
		s.model = chunk.Model
	}

	// Track createdAt
	if s.createdAt == 0 && chunk.Created != 0 {
		s.createdAt = chunk.Created
	}

	// Track usage
	if chunk.Usage != nil {
		s.usage = chunk.Usage
	}
	if s.aggregator == nil {
		s.aggregator = newStreamAggregator()
	}
	if chunk.ServiceTier != "" {
		s.aggregator.serviceTier = lo.ToPtr(chunk.ServiceTier)
	}
	if len(chunk.ResponsesAccessPrograms) > 0 {
		s.aggregator.accessPrograms = cloneRaw(chunk.ResponsesAccessPrograms)
	}
	if chunk.ResponsesEndTurn != nil {
		s.aggregator.endTurn = chunk.ResponsesEndTurn
	}

	if len(chunk.TransformerMetadata) > 0 {
		s.mergeTransformerMetadata(chunk.TransformerMetadata)
	}

	// Generate response.created event if this is the first chunk
	if !s.hasResponseCreated {
		s.hasResponseCreated = true

		response := &Response{
			AccessPrograms: cloneRaw(s.aggregator.accessPrograms),
			Object:         "response",
			ID:             s.responseID,
			Model:          s.model,
			ServiceTier:    s.aggregator.serviceTier,
			CreatedAt:      s.createdAt,
			Status:         lo.ToPtr("in_progress"),
			Output:         []Item{},
		}

		if s.usage != nil {
			response.Usage = ConvertLLMUsageToResponsesUsage(s.usage)
		}
		err := s.enqueueEvent(&StreamEvent{
			Type:     StreamEventTypeResponseCreated,
			Response: response,
		})
		if err != nil {
			s.err = fmt.Errorf("failed to enqueue response.created event: %w", err)
			return false
		}

		// Also emit response.in_progress
		err = s.enqueueEvent(&StreamEvent{
			Type:     StreamEventTypeResponseInProgress,
			Response: response,
		})
		if err != nil {
			s.err = fmt.Errorf("failed to enqueue response.in_progress event: %w", err)
			return false
		}
	}

	// Process choices
	if _, ok := chunk.TransformerMetadata[responsesWebSearchCallsTransformerMetadataKey]; ok {
		if err := s.emitWebSearchItems(false); err != nil {
			s.err = err
			return false
		}
	}
	if len(chunk.Choices) > 0 {
		choice := chunk.Choices[0]

		// Handle reasoning content (thinking) delta
		if choice.Delta != nil && choice.Delta.ReasoningContent != nil && *choice.Delta.ReasoningContent != "" {
			if err := s.handleReasoningContent(choice.Delta.ReasoningContent, chunk.TransformerMetadata); err != nil {
				s.err = err
				return false
			}
		}

		// Handle encrypted reasoning content delta (stored in ReasoningSignature)
		if choice.Delta != nil && choice.Delta.ReasoningSignature != nil && *choice.Delta.ReasoningSignature != "" {
			if err := s.handleReasoningSignature(choice.Delta, chunk.TransformerMetadata); err != nil {
				s.err = err
				return false
			}
		}

		if choice.Message != nil && len(choice.Message.Annotations) > 0 {
			s.pendingAnnotations = append(s.pendingAnnotations, choice.Message.Annotations...)
		}
		if choice.Delta != nil && len(choice.Delta.Annotations) > 0 {
			s.pendingAnnotations = append(s.pendingAnnotations, choice.Delta.Annotations...)
		}

		// Handle text content delta
		if choice.Delta != nil && choice.Delta.Content.Content != nil && *choice.Delta.Content.Content != "" {
			if err := s.handleTextContent(choice.Delta); err != nil {
				s.err = err
				return false
			}
		}
		if choice.Delta != nil && choice.Delta.Refusal != "" {
			if err := s.handleMessageContent(choice.Delta, &choice.Delta.Refusal, true); err != nil {
				s.err = err
				return false
			}
		}
		if choice.Delta != nil && len(choice.Delta.Content.MultipleContent) > 0 {
			if err := s.handleCompactionContent(choice.Delta.Content.MultipleContent); err != nil {
				s.err = err
				return false
			}
		}

		// Handle tool calls
		if s.hasMessageItemStarted && chunk.APIFormat == llm.APIFormatOpenAIChatCompletion {
			hasTools := choice.Delta != nil && len(choice.Delta.ToolCalls) > 0
			s.currentMessagePhase = chatMessagePhase(s.currentMessagePhase, hasTools, choice.FinishReason)
		}
		if choice.Delta != nil && len(choice.Delta.ToolCalls) > 0 {
			if err := s.handleToolCalls(choice.Delta.ToolCalls); err != nil {
				s.err = err
				return false
			}
		}
		if choice.Delta != nil && len(choice.Delta.InlineToolResults) > 0 {
			if err := s.handleInlineToolResults(choice.Delta.InlineToolResults); err != nil {
				s.err = err
				return false
			}
		}

		// Handle finish reason
		if choice.FinishReason != nil && !s.hasFinished {
			s.hasFinished = true

			// Map the finish_reason to the final Responses status and event type.
			switch *choice.FinishReason {
			case "length":
				s.aggregator.status = "incomplete"
				s.aggregator.incompleteDetails = &ResponseIncompleteDetails{Reason: "max_output_tokens"}
			case "content_filter":
				s.aggregator.status = "incomplete"
				s.aggregator.incompleteDetails = &ResponseIncompleteDetails{Reason: "content_filter"}
			case "pause_turn":
				s.aggregator.status = "incomplete"
			case "error":
				s.aggregator.status = "failed"
			case "cancelled", "canceled":
				s.aggregator.status = "cancelled"
			}

			if err := s.flushPendingReasoning(); err != nil {
				s.err = err
				return false
			}

			// Close any open content parts
			if err := s.closeCurrentContentPart(); err != nil {
				s.err = err
				return false
			}

			// Close any open output items
			if err := s.closeCurrentOutputItem(); err != nil {
				s.err = err
				return false
			}
		}
	}

	// Usage follows the finish_reason; emit the final outcome once both arrive.
	// The terminal event must carry the real counts, so it is emitted as soon as a
	// post-finish chunk supplies them. The discriminator is the content of `usage`,
	// not the shape of `choices`: providers that pad every chunk with a zeroed usage
	// object (ModelScope, see #2615) keep waiting, while providers that put the real
	// counts on the finish_reason chunk itself finalize right here instead of at
	// stream end.
	if chunk.Usage.HasRealCounts() && s.hasFinished && !s.responseCompleted {
		if err := s.enqueueTerminalResponse(); err != nil {
			s.err = err
			return false
		}
	}

	// Continue to the next event
	return s.Next()
}

// enqueueTerminalResponse serves both the final usage chunk and clean stream end.
func (s *responsesInboundStream) enqueueTerminalResponse() error {
	if s.aggregator.status == "" || s.aggregator.status == "in_progress" {
		s.aggregator.status = "completed"
	}
	if err := s.emitWebSearchItems(true); err != nil {
		return err
	}
	response := s.aggregator.buildResponse()
	if s.usage != nil {
		response.Usage = ConvertLLMUsageToResponsesUsage(s.usage)
	}

	if raw, ok := s.transformerMetadata[responsesTerminalDetailsTransformerMetadataKey]; ok {
		// Metadata may have crossed a JSON serialization boundary.
		data, err := json.Marshal(raw)
		if err != nil {
			return fmt.Errorf("failed to encode terminal details: %w", err)
		}
		var details responsesTerminalDetails
		if err := json.Unmarshal(data, &details); err != nil {
			return fmt.Errorf("failed to decode terminal details: %w", err)
		}
		if details.Error != nil {
			response.Error = details.Error
		}
		if details.IncompleteDetails != nil {
			response.IncompleteDetails = details.IncompleteDetails
		}
	}

	eventType := StreamEventTypeResponseCompleted
	switch s.aggregator.status {
	case "failed":
		eventType = StreamEventTypeResponseFailed
	case "incomplete":
		eventType = StreamEventTypeResponseIncomplete
	}
	// Cancellation keeps the existing response.completed compatibility format.
	if err := s.enqueueEvent(&StreamEvent{Type: eventType, Response: response}); err != nil {
		return fmt.Errorf("failed to enqueue terminal response: %w", err)
	}
	s.responseCompleted = true
	return nil
}

// Assign an output slot when a search first becomes visible, even if the
// provider only reports it in the terminal snapshot. Published indexes cannot move.
func (s *responsesInboundStream) emitWebSearchItems(final bool) error {
	for _, call := range getResponseWebSearchCallsFromMetadata(s.transformerMetadata) {
		if call.ID == "" {
			continue
		}
		index, seen := s.searchIndexes[call.ID]
		if !seen {
			if err := s.closeContentBeforeTool(); err != nil {
				return err
			}
			index = s.outputIndex
			s.outputIndex++
			if s.searchIndexes == nil {
				s.searchIndexes = make(map[string]int)
			}
			s.searchIndexes[call.ID] = index
			added := call
			added.Status = lo.ToPtr("in_progress")
			if err := s.enqueueEvent(&StreamEvent{Type: StreamEventTypeOutputItemAdded, OutputIndex: index, Item: &added}); err != nil {
				return err
			}
		}
		item := s.aggregator.outputItemsByID[call.ID]
		// A terminal snapshot can enrich an already completed search.
		item.Action = call.Action
		if call.Results != nil {
			item.Results = append(item.Results[:0], call.Results...)
		}
		if item.Status != "in_progress" {
			continue
		}
		status := lo.FromPtr(call.Status)
		switch status {
		case "completed", "failed", "incomplete":
		default:
			if !final {
				continue
			}
			status = s.aggregator.status
			if status == "cancelled" || status == "canceled" {
				status = "incomplete"
			}
			call.Status = &status
		}
		if err := s.enqueueEvent(&StreamEvent{Type: StreamEventTypeOutputItemDone, OutputIndex: index, Item: &call}); err != nil {
			return err
		}
	}
	return nil
}

func (s *responsesInboundStream) mergeTransformerMetadata(metadata map[string]any) {
	if len(metadata) == 0 {
		return
	}

	if details, ok := metadata[responsesTerminalDetailsTransformerMetadataKey]; ok {
		s.transformerMetadata[responsesTerminalDetailsTransformerMetadataKey] = details
	}

	if calls := getResponseWebSearchCallsFromMetadata(metadata); len(calls) > 0 {
		for _, call := range calls {
			appendResponseWebSearchCallMetadata(s.transformerMetadata, call)
		}
	}
}

func rawResponseMetadataEvent(metadata map[string]any) ([]byte, bool) {
	if len(metadata) == 0 {
		return nil, false
	}

	value := metadata[responseMetadataTransformerMetadataKey]
	switch raw := value.(type) {
	case json.RawMessage:
		return append([]byte(nil), raw...), len(raw) > 0
	case []byte:
		return append([]byte(nil), raw...), len(raw) > 0
	default:
		return nil, false
	}
}

func responseTransportHeaders(metadata map[string]any) (http.Header, bool) {
	if len(metadata) == 0 {
		return nil, false
	}

	headers, ok := metadata[responseHeadersTransformerMetadataKey].(http.Header)
	if !ok || len(headers) == 0 {
		return nil, false
	}

	return headers.Clone(), true
}

func (s *responsesInboundStream) attachResponseHeaders(event *httpclient.StreamEvent) {
	if event == nil || s.responseHeadersSent || len(s.responseHeaders) == 0 {
		return
	}

	event.Headers = s.responseHeaders.Clone()
	s.responseHeadersSent = true
}

func getResponsesReasoningItemMetadata(metadata map[string]any) (responsesReasoningItemMetadata, bool) {
	if len(metadata) == 0 {
		return responsesReasoningItemMetadata{}, false
	}

	raw, ok := metadata[responsesReasoningItemTransformerMetadataKey]
	if !ok || raw == nil {
		return responsesReasoningItemMetadata{}, false
	}

	if item, ok := raw.(responsesReasoningItemMetadata); ok {
		return item, item.ID != ""
	}

	data, err := json.Marshal(raw)
	if err != nil {
		return responsesReasoningItemMetadata{}, false
	}

	var item responsesReasoningItemMetadata
	if err := json.Unmarshal(data, &item); err != nil {
		return responsesReasoningItemMetadata{}, false
	}

	return item, item.ID != ""
}

func (s *responsesInboundStream) handleReasoningContent(content *string, metadata map[string]any) error {
	sourceID := ""
	if item, ok := getResponsesReasoningItemMetadata(metadata); ok {
		sourceID = item.ID
	}
	if sourceID != "" {
		if _, exists := s.pendingReasoning[sourceID]; !exists {
			s.pendingReasoningOrder = append(s.pendingReasoningOrder, sourceID)
		}
		s.pendingReasoning[sourceID] = append(s.pendingReasoning[sourceID], *content)
		return nil
	}

	return s.emitReasoningContent(content, sourceID)
}

func (s *responsesInboundStream) emitReasoningContent(content *string, sourceID string) error {
	if err := s.ensureReasoningItemStarted(sourceID); err != nil {
		return err
	}

	// Start reasoning summary part only when we actually have summary text.
	if !s.hasReasoningSummaryPart {
		s.hasReasoningSummaryPart = true

		err := s.enqueueEvent(&StreamEvent{
			Type:         StreamEventTypeReasoningSummaryPartAdded,
			ItemID:       &s.currentItemID,
			OutputIndex:  s.outputIndex,
			SummaryIndex: lo.ToPtr(0),
			Part:         &StreamEventContentPart{Type: "summary_text"},
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue reasoning_summary_part.added event: %w", err)
		}
	}

	// Accumulate reasoning content
	s.accumulatedReasoning.WriteString(*content)

	// Emit reasoning_summary_text.delta
	err := s.enqueueEvent(&StreamEvent{
		Type:         StreamEventTypeReasoningSummaryTextDelta,
		ItemID:       &s.currentItemID,
		OutputIndex:  s.outputIndex,
		SummaryIndex: lo.ToPtr(0),
		Delta:        *content,
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue reasoning_summary_text.delta event: %w", err)
	}

	return nil
}

func (s *responsesInboundStream) handleReasoningSignature(delta *llm.Message, metadata map[string]any) error {
	sourceID := delta.ID
	itemMetadata, itemScoped := getResponsesReasoningItemMetadata(metadata)
	if itemScoped {
		sourceID = itemMetadata.ID
	}
	if sourceID != "" {
		if contents, ok := s.pendingReasoning[sourceID]; ok {
			for _, content := range contents {
				if err := s.emitReasoningContent(lo.ToPtr(content), sourceID); err != nil {
					return err
				}
			}
			delete(s.pendingReasoning, sourceID)
			s.removePendingReasoningID(sourceID)
		}
	}

	if err := s.ensureReasoningItemStarted(sourceID); err != nil {
		return err
	}

	if itemScoped {
		// Responses encrypted_content is an opaque item-level value. Repeated
		// values for the same item are provisional/final replacements, not deltas.
		s.accumulatedReasoningSignature.Reset()
	}
	s.accumulatedReasoningSignature.WriteString(*delta.ReasoningSignature)

	if itemScoped && itemMetadata.Done {
		return s.closeReasoningItem()
	}

	// OpenAI Responses encrypted_content is emitted as an opaque item-level blob,
	// not as a text-style delta. Close the item immediately so consecutive
	// reasoning blobs from separate upstream items are not concatenated.
	if sourceID == "" && delta.ReasoningContent == nil {
		return s.closeReasoningItem()
	}

	return nil
}

func (s *responsesInboundStream) removePendingReasoningID(sourceID string) {
	for i, id := range s.pendingReasoningOrder {
		if id == sourceID {
			s.pendingReasoningOrder = append(s.pendingReasoningOrder[:i], s.pendingReasoningOrder[i+1:]...)
			return
		}
	}
}

func (s *responsesInboundStream) flushPendingReasoning() error {
	for len(s.pendingReasoningOrder) > 0 {
		sourceID := s.pendingReasoningOrder[0]
		contents, ok := s.pendingReasoning[sourceID]
		if !ok {
			s.removePendingReasoningID(sourceID)
			continue
		}
		for _, content := range contents {
			if err := s.emitReasoningContent(lo.ToPtr(content), sourceID); err != nil {
				return err
			}
		}
		delete(s.pendingReasoning, sourceID)
		s.removePendingReasoningID(sourceID)
		if err := s.closeReasoningItem(); err != nil {
			return err
		}
	}
	return nil
}

func (s *responsesInboundStream) ensureReasoningItemStarted(sourceID string) error {
	// Start reasoning output item if not started.
	if s.hasReasoningItemStarted {
		if sourceID == "" || s.currentReasoningSourceID == "" || s.currentReasoningSourceID == sourceID {
			return nil
		}

		if err := s.closeReasoningItem(); err != nil {
			return err
		}
	}

	// Close any previous output item.
	if err := s.closeCurrentOutputItem(); err != nil {
		return err
	}

	s.hasReasoningItemStarted = true
	s.hasReasoningSummaryPart = false
	s.currentReasoningSourceID = sourceID

	s.currentItemID = sourceID
	if s.currentItemID == "" {
		s.currentItemID = generateReasoningItemID()
	}
	item := &Item{
		ID:      s.currentItemID,
		Type:    "reasoning",
		Status:  lo.ToPtr("in_progress"),
		Summary: []ReasoningSummary{},
	}

	err := s.enqueueEvent(&StreamEvent{
		Type:        StreamEventTypeOutputItemAdded,
		OutputIndex: s.outputIndex,
		Item:        item,
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue output_item.added event: %w", err)
	}

	return nil
}

func (s *responsesInboundStream) handleTextContent(message *llm.Message) error {
	return s.handleMessageContent(message, message.Content.Content, false)
}

func (s *responsesInboundStream) handleMessageContent(message *llm.Message, content *string, refusal bool) error {
	if content == nil {
		return nil
	}

	if err := s.flushPendingReasoning(); err != nil {
		return err
	}

	// Close reasoning item if it was started
	if s.hasReasoningItemStarted {
		if err := s.closeReasoningItem(); err != nil {
			return err
		}
	}

	// A phase or item ID change marks a new assistant output item.
	if s.hasMessageItemStarted {
		phaseChanged := message.Phase != nil && s.currentMessagePhase != nil && *message.Phase != *s.currentMessagePhase
		idChanged := message.ID != "" && s.currentItemID != "" && message.ID != s.currentItemID
		if s.currentContentRefusal != refusal {
			messageCopy := *message
			messageCopy.ID = ""
			message = &messageCopy
		}
		if phaseChanged || idChanged || s.currentContentRefusal != refusal {
			if err := s.closeMessageItem(); err != nil {
				return err
			}
		}
	}

	// Start message output item if not started.
	if !s.hasMessageItemStarted {
		s.hasMessageItemStarted = true
		s.currentContentRefusal = refusal
		s.currentMessagePhase = message.Phase
		s.currentItemID = message.ID
		if s.currentItemID == "" {
			s.currentItemID = generateItemID()
		}

		err := s.enqueueEvent(&StreamEvent{
			Type:        StreamEventTypeOutputItemAdded,
			OutputIndex: s.outputIndex,
			Item: &Item{
				ID:      s.currentItemID,
				Type:    "message",
				Status:  lo.ToPtr("in_progress"),
				Role:    "assistant",
				Phase:   s.currentMessagePhase,
				Content: &Input{Items: []Item{}},
			},
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue output_item.added event: %w", err)
		}
	}

	// Start content part if not started
	if !s.hasContentPartStarted {
		s.hasContentPartStarted = true

		textPartItems, _ := attachAnnotationsToFirstTextItem([]Item{{
			Type:        "output_text",
			Annotations: []Annotation{},
		}}, s.pendingAnnotations)
		part := &StreamEventContentPart{Type: "output_text", Text: "", Annotations: textPartItems[0].Annotations}
		if refusal {
			part = &StreamEventContentPart{Type: "refusal", Refusal: lo.ToPtr("")}
		}

		err := s.enqueueEvent(&StreamEvent{
			Type:         StreamEventTypeContentPartAdded,
			ItemID:       &s.currentItemID,
			OutputIndex:  s.outputIndex,
			ContentIndex: &s.contentIndex,
			Part:         part,
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue content_part.added event: %w", err)
		}
		// Keep pendingAnnotations until output_item.done so the final message item preserves them.
	}

	// Accumulate text content
	s.accumulatedText.WriteString(*content)

	// Emit output_text.delta
	deltaType := StreamEventTypeOutputTextDelta
	if refusal {
		deltaType = StreamEventTypeRefusalDelta
	}
	err := s.enqueueEvent(&StreamEvent{
		Type:         deltaType,
		ItemID:       &s.currentItemID,
		OutputIndex:  s.outputIndex,
		ContentIndex: &s.contentIndex,
		Delta:        *content,
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue output_text.delta event: %w", err)
	}

	return nil
}

func (s *responsesInboundStream) handleCompactionContent(parts []llm.MessageContentPart) error {
	for _, part := range parts {
		if (part.Type != "compaction" && part.Type != "compaction_summary") || part.Compact == nil {
			continue
		}

		if err := s.closeCurrentOutputItem(); err != nil {
			return err
		}

		item := compactionItemFromPart(part, part.Type)
		if item.ID == "" {
			item.ID = generateItemID()
		}

		for _, eventType := range []StreamEventType{StreamEventTypeOutputItemAdded, StreamEventTypeOutputItemDone} {
			if err := s.enqueueEvent(&StreamEvent{
				Type:        eventType,
				OutputIndex: s.outputIndex,
				Item:        &item,
			}); err != nil {
				return fmt.Errorf("failed to enqueue compaction %s event: %w", eventType, err)
			}
		}

		s.outputIndex++
	}

	return nil
}

func (s *responsesInboundStream) closeContentBeforeTool() error {
	if err := s.flushPendingReasoning(); err != nil {
		return err
	}

	// Close message item if it was started
	if s.hasMessageItemStarted {
		if err := s.closeMessageItem(); err != nil {
			return err
		}
	}

	// Close reasoning item if it was started
	if s.hasReasoningItemStarted {
		if err := s.closeReasoningItem(); err != nil {
			return err
		}
	}

	return nil
}

func (s *responsesInboundStream) handleToolCalls(toolCalls []llm.ToolCall) error {
	if err := s.closeContentBeforeTool(); err != nil {
		return err
	}
	if s.toolCallItemStarted == nil {
		s.toolCallItemStarted = make(map[int]bool)
	}

	if s.toolCallOutputIndex == nil {
		s.toolCallOutputIndex = make(map[int]int)
	}

	for _, tc := range toolCalls {
		toolCallIndex := tc.Index

		// Initialize tool call tracking if needed
		if _, ok := s.toolCalls[toolCallIndex]; !ok {
			if err := s.initToolCall(tc); err != nil {
				return err
			}
		}

		// Process delta based on tool type
		switch {
		case isAnthropicWebSearchToolCall(*s.toolCalls[toolCallIndex]):
			if err := s.handleWebSearchCallDelta(tc); err != nil {
				return err
			}
		case tc.ResponseCustomToolCall != nil:
			if err := s.handleCustomToolCallDelta(tc); err != nil {
				return err
			}
		default:
			if err := s.handleFunctionCallDelta(tc); err != nil {
				return err
			}
		}
	}

	return nil
}

func (s *responsesInboundStream) initToolCall(tc llm.ToolCall) error {
	toolCallIndex := tc.Index

	if err := s.closeCurrentContentPart(); err != nil {
		return err
	}

	if err := s.closeCurrentOutputItem(); err != nil {
		return err
	}

	s.toolCalls[toolCallIndex] = &llm.ToolCall{
		Index:                  toolCallIndex,
		ID:                     tc.ID,
		Type:                   tc.Type,
		Async:                  tc.Async,
		ResponseCustomToolCall: tc.ResponseCustomToolCall,
		Function: llm.FunctionCall{
			Name:      tc.Function.Name,
			Namespace: tc.Function.Namespace,
			Arguments: "",
		},
		TransformerMetadata: tc.TransformerMetadata,
	}

	// A Responses function_call must include its name in output_item.added for
	// clients to route it. Some upstreams provide that identity only in a later
	// arguments delta or done event, so retain the call until it is known.
	if tc.ResponseCustomToolCall == nil && tc.Function.Name == "" {
		return nil
	}

	return s.startToolCallItem(toolCallIndex)
}

func (s *responsesInboundStream) startToolCallItem(toolCallIndex int) error {
	if s.toolCallItemStarted[toolCallIndex] {
		return nil
	}

	tc := s.toolCalls[toolCallIndex]

	itemID := tc.ID
	if tc.ResponseCustomToolCall != nil {
		itemID = customToolItemID(*tc)
	}
	if itemID == "" {
		itemID = generateItemID()
	}

	switch {
	case isAnthropicWebSearchToolCall(*tc):
		if tc.ID != "" {
			itemID = responsesWebSearchCallID(tc.ID)
		}
		item := &Item{
			ID:     itemID,
			Type:   "web_search_call",
			Status: lo.ToPtr("in_progress"),
			Action: NewWebSearchAction(&WebSearchAction{
				Type:  "search",
				Query: webSearchQueryFromArguments(tc.Function.Arguments),
			}),
		}

		if err := s.enqueueEvent(&StreamEvent{
			Type:        StreamEventTypeOutputItemAdded,
			OutputIndex: s.outputIndex,
			Item:        item,
		}); err != nil {
			return fmt.Errorf("failed to enqueue web_search_call output_item.added event: %w", err)
		}
	case tc.ResponseCustomToolCall != nil:
		item := &Item{
			ID:     itemID,
			Type:   "custom_tool_call",
			Status: lo.ToPtr("in_progress"),
			CallID: tc.ResponseCustomToolCall.CallID,
			Name:   tc.ResponseCustomToolCall.Name,
			Input:  lo.ToPtr(""),
			Async:  tc.Async,
		}

		err := s.enqueueEvent(&StreamEvent{
			Type:        StreamEventTypeOutputItemAdded,
			OutputIndex: s.outputIndex,
			Item:        item,
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue output_item.added event: %w", err)
		}

	default:
		item := &Item{
			ID:        itemID,
			Type:      "function_call",
			Status:    lo.ToPtr("in_progress"),
			CallID:    tc.ID,
			Name:      tc.Function.Name,
			Namespace: tc.Function.Namespace,
			Async:     tc.Async,
		}

		err := s.enqueueEvent(&StreamEvent{
			Type:        StreamEventTypeOutputItemAdded,
			OutputIndex: s.outputIndex,
			Item:        item,
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue output_item.added event: %w", err)
		}
	}

	s.toolCallItemStarted[toolCallIndex] = true
	s.toolCallOutputIndex[toolCallIndex] = s.outputIndex
	s.currentItemID = itemID
	s.outputIndex++

	return nil
}

func (s *responsesInboundStream) handleFunctionCallDelta(tc llm.ToolCall) error {
	toolCallIndex := tc.Index
	storedToolCall := s.toolCalls[toolCallIndex]
	if tc.ID != "" {
		storedToolCall.ID = tc.ID
	}
	if tc.Type != "" {
		storedToolCall.Type = tc.Type
	}
	if tc.Function.Name != "" {
		storedToolCall.Function.Name = tc.Function.Name
	}
	if tc.Function.Namespace != "" {
		storedToolCall.Function.Namespace = tc.Function.Namespace
	}
	storedToolCall.Function.Arguments += tc.Function.Arguments

	argumentsToEmit := tc.Function.Arguments
	if !s.toolCallItemStarted[toolCallIndex] {
		if storedToolCall.Function.Name == "" {
			return nil
		}

		if err := s.startToolCallItem(toolCallIndex); err != nil {
			return err
		}

		// Arguments received before the identity became available have not been
		// emitted. Replay the complete buffered payload after output_item.added.
		argumentsToEmit = storedToolCall.Function.Arguments
	}

	if argumentsToEmit != "" {
		itemID := storedToolCall.ID
		if itemID == "" {
			itemID = s.currentItemID
		}

		err := s.enqueueEvent(&StreamEvent{
			Type:         StreamEventTypeFunctionCallArgumentsDelta,
			ItemID:       &itemID,
			OutputIndex:  s.toolCallOutputIndex[toolCallIndex],
			ContentIndex: lo.ToPtr(0),
			Delta:        argumentsToEmit,
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue function_call_arguments.delta event: %w", err)
		}
	}

	return nil
}

func (s *responsesInboundStream) handleWebSearchCallDelta(tc llm.ToolCall) error {
	stored := s.toolCalls[tc.Index]
	if tc.ID != "" {
		stored.ID = tc.ID
	}
	if tc.Function.Name != "" {
		stored.Function.Name = tc.Function.Name
	}
	stored.Function.Arguments += tc.Function.Arguments

	if !s.toolCallItemStarted[tc.Index] && stored.Function.Name != "" {
		return s.startToolCallItem(tc.Index)
	}
	return nil
}

func (s *responsesInboundStream) handleInlineToolResults(results []llm.InlineToolResult) error {
	for _, result := range results {
		if metadataString(result.TransformerMetadata, anthropicTypeMetadataKey) != anthropicWebSearchToolResultType {
			continue
		}

		for idx, toolCall := range s.toolCalls {
			if toolCall.ID != result.ToolCallID || !isAnthropicWebSearchToolCall(*toolCall) {
				continue
			}
			if !s.toolCallItemStarted[idx] {
				if err := s.startToolCallItem(idx); err != nil {
					return err
				}
			}

			item, _ := anthropicWebSearchCallItem(*toolCall, []llm.InlineToolResult{result})
			if err := s.enqueueEvent(&StreamEvent{
				Type:        StreamEventTypeOutputItemDone,
				OutputIndex: s.toolCallOutputIndex[idx],
				Item:        &item,
			}); err != nil {
				return fmt.Errorf("failed to enqueue web_search_call output_item.done event: %w", err)
			}
			s.toolCallItemStarted[idx] = false
			break
		}
	}
	return nil
}

func (s *responsesInboundStream) handleCustomToolCallDelta(tc llm.ToolCall) error {
	toolCallIndex := tc.Index
	s.toolCalls[toolCallIndex].ResponseCustomToolCall.Input += tc.ResponseCustomToolCall.Input

	if tc.ResponseCustomToolCall.Input != "" {
		itemID := customToolItemID(*s.toolCalls[toolCallIndex])
		if itemID == "" {
			itemID = s.currentItemID
		}

		err := s.enqueueEvent(&StreamEvent{
			Type:        StreamEventTypeCustomToolCallInputDelta,
			ItemID:      &itemID,
			OutputIndex: s.toolCallOutputIndex[toolCallIndex],
			Delta:       tc.ResponseCustomToolCall.Input,
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue custom_tool_call_input.delta event: %w", err)
		}
	}

	return nil
}

func (s *responsesInboundStream) closeReasoningItem() error {
	if !s.hasReasoningItemStarted {
		return nil
	}

	s.hasReasoningItemStarted = false
	fullReasoning := s.accumulatedReasoning.String()
	hadSummaryPart := s.hasReasoningSummaryPart

	// Emit reasoning summary done events only if we started the summary part.
	if hadSummaryPart {
		// Emit reasoning_summary_text.done with accumulated text
		err := s.enqueueEvent(&StreamEvent{
			Type:         StreamEventTypeReasoningSummaryTextDone,
			ItemID:       &s.currentItemID,
			OutputIndex:  s.outputIndex,
			SummaryIndex: lo.ToPtr(0),
			Text:         fullReasoning,
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue reasoning_summary_text.done event: %w", err)
		}

		// Emit reasoning_summary_part.done
		err = s.enqueueEvent(&StreamEvent{
			Type:         StreamEventTypeReasoningSummaryPartDone,
			ItemID:       &s.currentItemID,
			OutputIndex:  s.outputIndex,
			SummaryIndex: lo.ToPtr(0),
			Part: &StreamEventContentPart{
				Type: "summary_text",
				Text: fullReasoning,
			},
		})
		if err != nil {
			return fmt.Errorf("failed to enqueue reasoning_summary_part.done event: %w", err)
		}
	}

	s.hasReasoningSummaryPart = false

	// Emit output_item.done with complete reasoning item
	var encryptedContent *string

	if s.accumulatedReasoningSignature.Len() > 0 {
		encoded := s.accumulatedReasoningSignature.String()
		encryptedContent = lo.ToPtr(encoded)
	}

	var summary []ReasoningSummary
	if hadSummaryPart {
		summary = []ReasoningSummary{{
			Type: "summary_text",
			Text: fullReasoning,
		}}
	} else {
		summary = []ReasoningSummary{}
	}

	item := Item{
		ID:               s.currentItemID,
		Type:             "reasoning",
		Summary:          summary,
		EncryptedContent: encryptedContent,
	}

	err := s.enqueueEvent(&StreamEvent{
		Type:        StreamEventTypeOutputItemDone,
		OutputIndex: s.outputIndex,
		Item:        &item,
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue output_item.done event: %w", err)
	}

	s.outputIndex++
	s.accumulatedReasoning.Reset()
	s.accumulatedReasoningSignature.Reset()
	s.currentReasoningSourceID = ""

	return nil
}

func (s *responsesInboundStream) closeMessageItem() error {
	if !s.hasMessageItemStarted {
		return nil
	}

	s.hasMessageItemStarted = false
	fullText := s.accumulatedText.String()

	// Close content part first
	if err := s.closeCurrentContentPart(); err != nil {
		return err
	}

	// Emit output_item.done with complete message content
	item := Item{
		ID:     s.currentItemID,
		Type:   "message",
		Status: lo.ToPtr("completed"),
		Role:   "assistant",
		Phase:  s.currentMessagePhase,
		Content: &Input{
			Items: []Item{{
				Type:        "output_text",
				Text:        &fullText,
				Annotations: []Annotation{},
			}},
		},
	}
	item.Content.Items, _ = attachAnnotationsToFirstTextItem(item.Content.Items, s.pendingAnnotations)
	if s.currentContentRefusal {
		item.Content.Items = []Item{{Type: "refusal", Refusal: &fullText}}
	}
	s.pendingAnnotations = nil

	err := s.enqueueEvent(&StreamEvent{
		Type:        StreamEventTypeOutputItemDone,
		OutputIndex: s.outputIndex,
		Item:        &item,
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue output_item.done event: %w", err)
	}

	s.outputIndex++
	s.contentIndex = 0
	s.accumulatedText.Reset()
	s.currentMessagePhase = nil

	return nil
}

func (s *responsesInboundStream) closeCurrentContentPart() error {
	if !s.hasContentPartStarted {
		return nil
	}

	s.hasContentPartStarted = false
	fullText := s.accumulatedText.String()
	if s.currentContentRefusal {
		if err := s.enqueueEvent(&StreamEvent{Type: StreamEventTypeRefusalDone, ItemID: &s.currentItemID, OutputIndex: s.outputIndex, ContentIndex: &s.contentIndex, Refusal: fullText}); err != nil {
			return err
		}
		return s.enqueueEvent(&StreamEvent{Type: StreamEventTypeContentPartDone, ItemID: &s.currentItemID, OutputIndex: s.outputIndex, ContentIndex: &s.contentIndex, Part: &StreamEventContentPart{Type: "refusal", Refusal: &fullText}})
	}

	// Emit output_text.done with accumulated text
	err := s.enqueueEvent(&StreamEvent{
		Type:         StreamEventTypeOutputTextDone,
		ItemID:       &s.currentItemID,
		OutputIndex:  s.outputIndex,
		ContentIndex: &s.contentIndex,
		Text:         fullText,
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue output_text.done event: %w", err)
	}

	// Emit content_part.done with full text
	contentPartItems, _ := attachAnnotationsToFirstTextItem([]Item{{
		Type:        "output_text",
		Text:        lo.ToPtr(fullText),
		Annotations: []Annotation{},
	}}, s.pendingAnnotations)

	err = s.enqueueEvent(&StreamEvent{
		Type:         StreamEventTypeContentPartDone,
		ItemID:       &s.currentItemID,
		OutputIndex:  s.outputIndex,
		ContentIndex: &s.contentIndex,
		Part: &StreamEventContentPart{
			Type:        "output_text",
			Text:        fullText,
			Annotations: contentPartItems[0].Annotations,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to enqueue content_part.done event: %w", err)
	}

	return nil
}

func (s *responsesInboundStream) closeCurrentOutputItem() error {
	// Close message item if open
	if s.hasMessageItemStarted {
		if err := s.closeMessageItem(); err != nil {
			return err
		}
	}

	// Close reasoning item if open
	if s.hasReasoningItemStarted {
		if err := s.closeReasoningItem(); err != nil {
			return err
		}
	}

	// Validate every ordinary function call before finalizing any of them. A
	// truncated JSON argument must never be advertised as a completed Responses
	// item because clients persist and replay completed tool calls.
	for idx, tc := range s.toolCalls {
		if s.toolCallItemStarted[idx] && tc.ResponseCustomToolCall == nil && !isAnthropicWebSearchToolCall(*tc) && !validFunctionArguments(tc.Function.Arguments) {
			return fmt.Errorf("invalid function call arguments from upstream for %q", tc.Function.Name)
		}
	}

	// Close any open tool call items
	for idx, tc := range s.toolCalls {
		if !s.toolCallItemStarted[idx] {
			continue
		}

		itemID := tc.ID
		if tc.ResponseCustomToolCall != nil {
			itemID = customToolItemID(*tc)
		}
		if itemID == "" {
			itemID = s.currentItemID
		}

		switch {
		case isAnthropicWebSearchToolCall(*tc):
			item, _ := anthropicWebSearchCallItem(*tc, nil)
			if err := s.enqueueEvent(&StreamEvent{
				Type:        StreamEventTypeOutputItemDone,
				OutputIndex: s.toolCallOutputIndex[idx],
				Item:        &item,
			}); err != nil {
				return fmt.Errorf("failed to enqueue web_search_call output_item.done event: %w", err)
			}
		case tc.ResponseCustomToolCall != nil:
			// Custom tool call - emit custom_tool_call_input.done then output_item.done
			fullInput := tc.ResponseCustomToolCall.Input

			err := s.enqueueEvent(&StreamEvent{
				Type:        StreamEventTypeCustomToolCallInputDone,
				ItemID:      &itemID,
				OutputIndex: s.toolCallOutputIndex[idx],
				Input:       fullInput,
			})
			if err != nil {
				return fmt.Errorf("failed to enqueue custom_tool_call_input.done event: %w", err)
			}

			item := Item{
				ID:     itemID,
				Type:   "custom_tool_call",
				Status: lo.ToPtr("completed"),
				CallID: tc.ResponseCustomToolCall.CallID,
				Name:   tc.ResponseCustomToolCall.Name,
				Input:  lo.ToPtr(fullInput),
				Async:  tc.Async,
			}

			err = s.enqueueEvent(&StreamEvent{
				Type:        StreamEventTypeOutputItemDone,
				OutputIndex: s.toolCallOutputIndex[idx],
				Item:        &item,
			})
			if err != nil {
				return fmt.Errorf("failed to enqueue output_item.done event: %w", err)
			}

		default:
			// Function call - emit function_call_arguments.done then output_item.done
			err := s.enqueueEvent(&StreamEvent{
				Type:        StreamEventTypeFunctionCallArgumentsDone,
				ItemID:      &itemID,
				OutputIndex: s.toolCallOutputIndex[idx],
				CallID:      tc.ID,
				Name:        tc.Function.Name,
				Namespace:   tc.Function.Namespace,
				Arguments:   tc.Function.Arguments,
			})
			if err != nil {
				return fmt.Errorf("failed to enqueue function_call_arguments.done event: %w", err)
			}

			item := Item{
				ID:        itemID,
				Type:      "function_call",
				Status:    lo.ToPtr("completed"),
				CallID:    tc.ID,
				Name:      tc.Function.Name,
				Namespace: tc.Function.Namespace,
				Arguments: tc.Function.Arguments,
				Async:     tc.Async,
			}

			err = s.enqueueEvent(&StreamEvent{
				Type:        StreamEventTypeOutputItemDone,
				OutputIndex: s.toolCallOutputIndex[idx],
				Item:        &item,
			})
			if err != nil {
				return fmt.Errorf("failed to enqueue output_item.done event: %w", err)
			}
		}

		s.toolCallItemStarted[idx] = false
	}

	return nil
}

func (s *responsesInboundStream) emitStreamErrorEvent(err error) error {
	code, message := classifyStreamError(err)
	response := s.buildFailedResponse(code, message)
	if responseErr, ok := errors.AsType[*llm.ResponseError](err); ok {
		response.Error = &Error{
			Type: responseErr.Detail.Type, Code: code, Message: message,
			LimitWindowMinutes: responseErr.Detail.LimitWindowMinutes,
			Misalignment:       cloneRaw(responseErr.Detail.Misalignment),
			Param:              responseErr.Detail.Param, RequestID: responseErr.Detail.RequestID,
		}
	}
	if raw, ok := errors.AsType[*httpclient.Error](err); ok && (raw.StatusCode == 429 || raw.StatusCode == 503) {
		if advice := httpclient.RetryAdviceHeaders(raw.Headers); len(advice) > 0 {
			values := make(map[string]string, len(advice))
			for name := range advice {
				values[strings.ToLower(name)] = advice.Get(name)
			}
			response.Error.Headers, _ = json.Marshal(values)
		}
	}
	if err := s.enqueueEvent(&StreamEvent{
		Type: StreamEventTypeResponseFailed, Response: response,
		Code: code, Message: message,
	}); err != nil {
		return err
	}

	s.errorEventEmitted = true

	return nil
}

func classifyStreamError(err error) (code, message string) {
	code = "stream_error"
	message = err.Error()
	var responseErr *llm.ResponseError
	if errors.As(err, &responseErr) && responseErr.Detail.Message != "" {
		if responseErr.Detail.Code != "" {
			code = responseErr.Detail.Code
		}
		return code, responseErr.Detail.Message
	}

	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		code = "upstream_eof"
		message = "upstream connection closed unexpectedly"
		return code, message
	}

	if errors.Is(err, context.Canceled) {
		code = "client_cancel"
		message = "client disconnected"
		return code, message
	}

	if errors.Is(err, context.DeadlineExceeded) {
		code = "timeout"
		message = "request timeout"
		return code, message
	}

	var httpErr *httpclient.Error
	if errors.As(err, &httpErr) {
		code = "api_error"
		message = string(httpErr.Body)
		if message == "" {
			message = httpErr.Status
		}
		return code, message
	}

	if errors.Is(err, ErrStreamIncomplete) {
		code = "incomplete_stream"
		message = "stream ended without terminal event"
		return code, message
	}

	return code, message
}

func (s *responsesInboundStream) buildFailedResponse(code, message string) *Response {
	response := &Response{
		Object:    "response",
		ID:        s.responseID,
		Model:     s.model,
		CreatedAt: s.createdAt,
		Status:    lo.ToPtr("failed"),
		Output:    []Item{},
		Error: &Error{
			Type:    "server_error",
			Code:    code,
			Message: message,
		},
	}

	if s.aggregator != nil {
		aggregated := s.aggregator.buildResponse()
		response.Output = aggregated.Output
	}

	return response
}

func (s *responsesInboundStream) Current() *httpclient.StreamEvent {
	if s.queueIndex < len(s.eventQueue) {
		event := s.eventQueue[s.queueIndex]
		s.queueIndex++

		return event
	}

	return nil
}

func (s *responsesInboundStream) Err() error {
	// If we've already emitted an error event to the client, return nil
	// to avoid double error emission by the SSE writer
	if s.errorEventEmitted {
		return nil
	}

	if s.err != nil {
		return s.err
	}

	// A source error after a terminal response must not become a second outcome.
	if s.responseCompleted {
		return nil
	}

	return s.source.Err()
}

func (s *responsesInboundStream) Close() error {
	return s.source.Close()
}

// AggregateStreamChunks aggregates streaming chunks into a complete response body.
func (t *InboundTransformer) AggregateStreamChunks(
	ctx context.Context,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	return AggregateStreamChunks(ctx, chunks)
}

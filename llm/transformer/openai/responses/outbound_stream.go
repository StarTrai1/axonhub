package responses

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/internal/pkg/xurl"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

// ErrStreamIncomplete is returned when the stream ends without a terminal event
// (response.completed, response.failed, response.cancelled, or response.incomplete).
// Keep this package alias for callers that already reference the Responses
// transformer sentinel; retry policy should depend on the shared llm error.
var ErrStreamIncomplete = llm.ErrStreamIncomplete

// TransformStream transforms OpenAI Responses API SSE events to unified llm.Response stream.
func (t *OutboundTransformer) TransformStream(
	ctx context.Context,
	req *httpclient.Request,
	stream streams.Stream[*httpclient.StreamEvent],
) (streams.Stream[*llm.Response], error) {
	return streams.MapErr(streams.NoNil(newResponsesOutboundStream(stream)), func(resp *llm.Response) (*llm.Response, error) {
		return mapResponseFunctionNames(resp, true), nil
	}), nil
}

// responsesOutboundStream wraps a stream and maintains state during processing.
type responsesOutboundStream struct {
	stream streams.Stream[*httpclient.StreamEvent]
	state  *outboundStreamState

	// Event queue
	eventQueue []*llm.Response
	queueIndex int
	err        error

	// Track whether the response reached a real terminal event. A synthetic or
	// provider `[DONE]` marker is valid only after this becomes true.
	responseCompleted bool
	doneEmitted       bool
	steerAccepted     map[string]string
	steerTerminals    map[string]struct{}
	nativePassthrough bool
	contentCommitted  bool
}

// outboundStreamState holds the state for a streaming session.
type outboundStreamState struct {
	responseID         string
	responseModel      string
	serviceTier        string
	accessPrograms     json.RawMessage
	endTurn            *bool
	previousResponseID *string
	usage              *llm.Usage
	created            int64

	// Content accumulation
	textParts           map[outboundTextPart]*outboundTextState
	textDelivered       bool
	textMeaningful      bool
	refusalParts        map[outboundTextPart]*outboundTextState
	refusalDelivered    bool
	reasoningContent    strings.Builder
	summaryCursors      map[string]reasoningSummaryCursor
	currentMessagePhase *string

	// Tool call tracking
	toolCalls     map[string]*llm.ToolCall // callID -> tool call
	itemToCallID  map[string]string        // item.id -> call_id mapping
	toolCallIndex map[string]int           // callID -> index in the output

	// Reasoning signature tracking
	pendingReasoningEncryptedContent map[string]*string
	reasoningOutputEmitted           bool

	// Transformer metadata tracking
	transformerMetadata        map[string]any
	transformerMetadataEmitted bool
	responseHeaders            http.Header
}

func newResponsesOutboundStream(stream streams.Stream[*httpclient.StreamEvent]) *responsesOutboundStream {
	return &responsesOutboundStream{
		stream: stream,
		state: &outboundStreamState{
			textParts:                        make(map[outboundTextPart]*outboundTextState),
			refusalParts:                     make(map[outboundTextPart]*outboundTextState),
			toolCalls:                        make(map[string]*llm.ToolCall),
			itemToCallID:                     make(map[string]string),
			toolCallIndex:                    make(map[string]int),
			pendingReasoningEncryptedContent: make(map[string]*string),
			transformerMetadata:              make(map[string]any),
		},
		steerAccepted:  make(map[string]string),
		steerTerminals: make(map[string]struct{}),
	}
}

func (s *responsesOutboundStream) enqueue(resp *llm.Response) {
	if responseHasMeaningfulContent(resp) {
		s.contentCommitted = true
	}
	s.eventQueue = append(s.eventQueue, resp)
}

func responseHasMeaningfulContent(resp *llm.Response) bool {
	if resp == nil {
		return false
	}

	for _, choice := range resp.Choices {
		if choice.Delta == nil {
			continue
		}

		message := choice.Delta
		if message.Content.Content != nil && strings.TrimSpace(*message.Content.Content) != "" {
			return true
		}
		if len(message.Content.MultipleContent) > 0 || len(message.ToolCalls) > 0 || message.Refusal != "" {
			return true
		}
		if (message.ReasoningContent != nil && *message.ReasoningContent != "") ||
			(message.Reasoning != nil && *message.Reasoning != "") ||
			(message.ReasoningSignature != nil && *message.ReasoningSignature != "") {
			return true
		}
	}

	return false
}

func (s *responsesOutboundStream) Next() bool {
	// If we have events in the queue, return them first
	if s.queueIndex < len(s.eventQueue) {
		return true
	}

	// Clear the queue and reset index for new events
	s.eventQueue = nil
	s.queueIndex = 0

	// The terminal event contains the final outcome and any usage. Once its
	// queued chunks are drained, finish without reading a later transport error.
	if s.responseCompleted {
		_ = s.stream.Close()
		if !s.doneEmitted {
			s.doneEmitted = true
			s.enqueue(llm.DoneResponse)
			return true
		}
		return false
	}
	if s.err != nil {
		return false
	}

	// Try to get the next chunk from source
	if !s.stream.Next() {
		if s.err == nil && s.stream.Err() == nil {
			s.err = ErrStreamIncomplete
		}
		return false
	}

	event := s.stream.Current()

	err := s.transformStreamChunk(event)
	if err != nil {
		s.err = err
		return s.Next()
	}

	// Continue to the next event if no events were enqueued
	return s.Next()
}

// transformStreamChunk transforms a single OpenAI Responses API streaming chunk to unified llm.Response.
// Events are enqueued via s.enqueue() instead of being returned.
func (s *responsesOutboundStream) transformStreamChunk(event *httpclient.StreamEvent) error {
	if event == nil {
		return nil
	}
	if len(event.Headers) > 0 {
		s.state.responseHeaders = event.Headers.Clone()
	}
	if len(event.Data) == 0 {
		return nil
	}

	// A bare [DONE] is only a transport marker. It never proves semantic
	// completion, and it must not stop source consumption: a decoder/network
	// error may only become visible when the source is advanced to exhaustion.
	// Clean EOF without a semantic terminal is classified by Next().
	if string(event.Data) == "[DONE]" {
		return nil
	}

	var singleEvent StreamEvent
	if data := bytes.TrimSpace(event.Data); len(data) > 0 && data[0] == '{' && json.Unmarshal(data, &singleEvent) == nil {
		return s.transformStreamEvent(event, singleEvent)
	}

	if errorEvent := newErrorEventResponseError(event.Data, event.Type); errorEvent != nil {
		return errorEvent
	}
	decoder := json.NewDecoder(bytes.NewReader(event.Data))
	type decodedEvent struct {
		data   json.RawMessage
		parsed StreamEvent
	}
	var events []decodedEvent
	for {
		var decoded decodedEvent
		if err := decoder.Decode(&decoded.data); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return fmt.Errorf("failed to unmarshal responses api stream event: %w", err)
		}
		if len(decoded.data) == 0 || decoded.data[0] != '{' {
			return errors.New("responses api stream event must be a JSON object")
		}
		if err := json.Unmarshal(decoded.data, &decoded.parsed); err != nil {
			return fmt.Errorf("failed to unmarshal responses api stream event: %w", err)
		}
		events = append(events, decoded)
	}
	for _, decoded := range events {
		chunk := *event
		chunk.Data = decoded.data
		if err := s.transformStreamEvent(&chunk, decoded.parsed); err != nil {
			return err
		}
	}
	return nil
}

//nolint:maintidx,gocognit // It is complex and hard to split.
func (s *responsesOutboundStream) transformStreamEvent(event *httpclient.StreamEvent, streamEvent StreamEvent) error {
	if streamEvent.Type == "response.interrupt.accepted" || streamEvent.Type == "response.output_item.interrupted" {
		// Keep the provider's item-discard and terminal semantics through Responses.
		s.nativePassthrough = true
		s.enqueue(rawResponsesEvent(event.Data, &streamEvent))
		return nil
	}
	if streamEvent.Type == StreamEventTypeResponseIncomplete && streamEvent.Response != nil &&
		streamEvent.Response.IncompleteDetails != nil && streamEvent.Response.IncompleteDetails.Reason == "interrupted" {
		s.responseCompleted = true
		s.enqueue(rawResponsesEvent(event.Data, &streamEvent))
		return nil
	}
	if streamEvent.Type == "response.steer.accepted" {
		if streamEvent.Steer != nil && streamEvent.Steer.ID != "" && streamEvent.Steer.PreviousResponseID != "" {
			s.steerAccepted[streamEvent.Steer.ID] = streamEvent.Steer.PreviousResponseID
			s.nativePassthrough = true
		}
		s.enqueue(rawResponsesEvent(event.Data, &streamEvent))
		return nil
	}
	if streamEvent.Type == "response.steer.failed" {
		if streamEvent.Steer != nil {
			responseID := streamEvent.Steer.PreviousResponseID
			delete(s.steerAccepted, streamEvent.Steer.ID)
			if _, terminal := s.steerTerminals[responseID]; terminal && !s.hasAcceptedSteer(responseID) {
				s.responseCompleted = true
			}
		}
		s.enqueue(rawResponsesEvent(event.Data, &streamEvent))
		return nil
	}
	// Forward video calls and the rest of their turn without reducing them
	// to text or dropping the IDs the client needs to supply the results.
	if streamEvent.Item != nil && len(streamEvent.Item.RawVideoCall) > 0 {
		s.nativePassthrough = true
	}
	if streamEvent.Response != nil && hasVideoCalls(streamEvent.Response.Output) {
		s.nativePassthrough = true
	}
	if s.nativePassthrough {
		if streamEvent.Type == StreamEventTypeError {
			return responseErrorFromStreamEvent(&streamEvent)
		}
		s.enqueue(rawResponsesEvent(event.Data, &streamEvent))
		s.responseCompleted = s.steeringEventEndsTurn(streamEvent)
		return nil
	}
	if streamEvent.Type == "" && event.Type == string(StreamEventTypeResponseMetadata) {
		streamEvent.Type = StreamEventTypeResponseMetadata
	}

	if slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		slog.DebugContext(context.Background(), "received response stream event", slog.Any("event", streamEvent))
	}

	if streamEvent.Response != nil && lo.FromPtr(streamEvent.Response.ServiceTier) != "" {
		s.state.serviceTier = *streamEvent.Response.ServiceTier
	}
	if streamEvent.Response != nil && len(streamEvent.Response.AccessPrograms) > 0 {
		s.state.accessPrograms = cloneRaw(streamEvent.Response.AccessPrograms)
	}
	if streamEvent.Response != nil && streamEvent.Response.EndTurn != nil {
		s.state.endTurn = streamEvent.Response.EndTurn
	}

	// Build base response
	resp := &llm.Response{
		ResponsesAccessPrograms: cloneRaw(s.state.accessPrograms),
		ResponsesEndTurn:        s.state.endTurn,
		Object:                  "chat.completion.chunk",
		ID:                      s.state.responseID,
		Model:                   s.state.responseModel,
		ServiceTier:             s.state.serviceTier,
		Created:                 s.state.created,
		PreviousResponseID:      s.state.previousResponseID,
	}
	if len(s.state.responseHeaders) > 0 {
		resp.TransformerMetadata = map[string]any{
			responseHeadersTransformerMetadataKey: s.state.responseHeaders.Clone(),
		}
	}

	if streamEvent.Type == StreamEventTypeResponseMetadata {
		if resp.TransformerMetadata == nil {
			resp.TransformerMetadata = make(map[string]any)
		}
		resp.TransformerMetadata[responseMetadataTransformerMetadataKey] = json.RawMessage(append([]byte(nil), event.Data...))
		s.enqueue(resp)
		return nil
	}

	// A terminal snapshot may be the first place final sources appear, even
	// when the answer is truncated, cancelled, or fails after emitting content.
	switch streamEvent.Type {
	case StreamEventTypeResponseCompleted, StreamEventTypeResponseIncomplete,
		StreamEventTypeResponseFailed, StreamEventTypeResponseCancelled:
		if !s.responseCompleted {
			if streamEvent.Response != nil {
				for _, item := range streamEvent.Response.Output {
					if item.Type == "web_search_call" {
						appendResponseWebSearchCallMetadata(s.state.transformerMetadata, item)
						s.state.transformerMetadataEmitted = false
					}
				}
			}
			if len(s.state.transformerMetadata) > 0 && !s.state.transformerMetadataEmitted {
				resp.TransformerMetadata = s.state.transformerMetadata
				s.state.transformerMetadataEmitted = true
			}
		}
	}

	//nolint:exhaustive //Only process events we care about.
	switch streamEvent.Type {
	case StreamEventTypeResponseCreated:
		if streamEvent.Response != nil {
			s.state.responseID = streamEvent.Response.ID
			s.state.responseModel = streamEvent.Response.Model
			s.state.created = streamEvent.Response.CreatedAt
			s.state.previousResponseID = streamEvent.Response.PreviousResponseID

			resp.ID = s.state.responseID
			resp.Model = s.state.responseModel
			resp.Created = s.state.created
			resp.PreviousResponseID = s.state.previousResponseID

			if streamEvent.Response.Usage != nil {
				s.state.usage = streamEvent.Response.Usage.ToUsage()
				resp.Usage = s.state.usage
			}
		}

		resp.Choices = []llm.Choice{
			{
				Index: 0,
				Delta: &llm.Message{
					Role: "assistant",
				},
			},
		}

	case StreamEventTypeResponseInProgress:
		// Update state but don't emit an event
		if streamEvent.Response != nil {
			s.state.responseID = streamEvent.Response.ID
			s.state.responseModel = streamEvent.Response.Model
			s.state.created = streamEvent.Response.CreatedAt
			s.state.previousResponseID = streamEvent.Response.PreviousResponseID

			if streamEvent.Response.Usage != nil {
				s.state.usage = streamEvent.Response.Usage.ToUsage()
			}
		}

		return nil // Intentionally skip this event
	case StreamEventTypeOutputItemAdded:
		// Output item added - check type to determine how to handle
		if streamEvent.Item == nil {
			// No item data, skip
			return nil // Intentionally skip this event
		}

		item := streamEvent.Item
		switch item.Type {
		case "message":
			s.state.currentMessagePhase = item.Phase

			return nil
		case "reasoning":
			if item.ID == "" || item.EncryptedContent == nil || *item.EncryptedContent == "" {
				return nil // Intentionally skip this event
			}

			// Responses streams may send a provisional encrypted_content on item.added
			// and the final blob on item.done. Hold the value until item.done so the
			// final blob replaces the provisional one instead of being concatenated.
			s.state.pendingReasoningEncryptedContent[item.ID] = shared.EncodeOpenAIEncryptedContent(item.EncryptedContent)
			return nil

		case "web_search_call":
			appendResponseWebSearchCallMetadata(s.state.transformerMetadata, *item)
			resp.TransformerMetadata = map[string]any{responsesWebSearchCallsTransformerMetadataKey: s.state.transformerMetadata[responsesWebSearchCallsTransformerMetadataKey]}

		case "function_call":
			// Initialize tool call tracking
			toolCallIdx := len(s.state.toolCalls)
			s.state.toolCalls[item.CallID] = &llm.ToolCall{
				ID:    item.CallID,
				Type:  "function",
				Async: item.Async,
				Function: llm.FunctionCall{
					Name:      item.Name,
					Namespace: item.Namespace,
					Arguments: "",
				},
			}
			// Map item.id to call_id for later lookup
			s.state.itemToCallID[item.ID] = item.CallID
			s.state.toolCallIndex[item.CallID] = toolCallIdx

			resp.Choices = []llm.Choice{
				{
					Index: 0,
					Delta: &llm.Message{
						ToolCalls: []llm.ToolCall{
							{
								ID:    item.CallID,
								Type:  "function",
								Async: item.Async,
								Index: toolCallIdx,
								Function: llm.FunctionCall{
									Name:      item.Name,
									Namespace: item.Namespace,
								},
							},
						},
					},
				},
			}

		case "custom_tool_call":
			// Custom tool call - initialize tracking, input will be streamed via delta events
			toolCallIdx := len(s.state.toolCalls)
			s.state.toolCalls[item.CallID] = &llm.ToolCall{
				ID:                  item.CallID,
				Type:                llm.ToolTypeResponsesCustomTool,
				TransformerMetadata: customToolItemMetadata(item.ID),
				Async:               item.Async,
				ResponseCustomToolCall: &llm.ResponseCustomToolCall{
					CallID: item.CallID,
					Name:   item.Name,
					Input:  "",
				},
			}
			s.state.itemToCallID[item.ID] = item.CallID
			s.state.toolCallIndex[item.CallID] = toolCallIdx

			resp.Choices = []llm.Choice{
				{
					Index: 0,
					Delta: &llm.Message{
						ToolCalls: []llm.ToolCall{
							{
								ID:                  item.CallID,
								Type:                llm.ToolTypeResponsesCustomTool,
								TransformerMetadata: customToolItemMetadata(item.ID),
								Async:               item.Async,
								Index:               toolCallIdx,
								ResponseCustomToolCall: &llm.ResponseCustomToolCall{
									CallID: item.CallID,
									Name:   item.Name,
								},
							},
						},
					},
				},
			}

		default:
			// For other item types (e.g., message), skip - no meaningful content to emit
			return nil // Intentionally skip this event
		}

	case StreamEventTypeFunctionCallArgumentsDelta:
		// Function call arguments delta
		if streamEvent.ItemID != nil {
			// Look up call_id from item_id mapping
			callID, ok := s.state.itemToCallID[*streamEvent.ItemID]
			if !ok {
				// Fallback: item_id might be the call_id itself
				callID = *streamEvent.ItemID
			}

			if tc, ok := s.state.toolCalls[callID]; ok {
				tc.Function.Arguments += streamEvent.Delta
				toolCallIdx := s.state.toolCallIndex[callID]

				resp.Choices = []llm.Choice{
					{
						Index: 0,
						Delta: &llm.Message{
							ToolCalls: []llm.ToolCall{
								{
									Index: toolCallIdx,
									Function: llm.FunctionCall{
										Arguments: streamEvent.Delta,
									},
								},
							},
						},
					},
				}
			}
		}

	case StreamEventTypeFunctionCallArgumentsDone:
		callID := streamEvent.CallID
		if callID == "" && streamEvent.ItemID != nil {
			callID = s.state.itemToCallID[*streamEvent.ItemID]
			if callID == "" {
				// Fallback: item_id might be the call_id itself.
				callID = *streamEvent.ItemID
			}
		}

		tc, ok := s.state.toolCalls[callID]
		if !ok {
			return nil // Intentionally skip an unknown tool call.
		}

		nameChanged := streamEvent.Name != "" && streamEvent.Name != tc.Function.Name
		if nameChanged {
			tc.Function.Name = streamEvent.Name
		}
		namespaceChanged := streamEvent.Namespace != "" && streamEvent.Namespace != tc.Function.Namespace
		if namespaceChanged {
			tc.Function.Namespace = streamEvent.Namespace
		}
		identityChanged := nameChanged || namespaceChanged

		// Some upstreams provide the complete JSON arguments only in the done event.
		// Preserve arguments already emitted through delta events and forward only the
		// missing suffix so downstream Responses streams receive the full value once.
		finalArgs := streamEvent.Arguments
		missingArgs := ""
		if finalArgs == "" {
			if !identityChanged {
				return nil // An empty done event must not overwrite accumulated deltas.
			}
		} else {
			forwardedArgs := tc.Function.Arguments
			switch {
			case forwardedArgs == "":
				missingArgs = finalArgs
			case strings.HasPrefix(finalArgs, forwardedArgs):
				missingArgs = strings.TrimPrefix(finalArgs, forwardedArgs)
			case equalJSONValues(forwardedArgs, finalArgs):
				// The final payload may be reformatted without changing its meaning.
				// The complete arguments were already forwarded, so do not emit a duplicate.
				missingArgs = ""
			default:
				return fmt.Errorf("function call arguments mismatch for call_id %q", callID)
			}

			tc.Function.Arguments = finalArgs
			if missingArgs == "" && !identityChanged {
				return nil
			}
		}

		// output_item.added already sent the id and type. Chat Completions clients join string
		// fields across deltas, so repeat neither, and send the name only when it changed (#2648).
		// The namespace is replaced rather than joined downstream, and a new name needs it to
		// flatten to namespace__name, so send it whenever the identity changed.
		delta := llm.ToolCall{
			Index:    s.state.toolCallIndex[callID],
			Function: llm.FunctionCall{Arguments: missingArgs},
		}
		if nameChanged {
			delta.Function.Name = tc.Function.Name
		}
		if identityChanged {
			delta.Function.Namespace = tc.Function.Namespace
		}

		resp.Choices = []llm.Choice{
			{
				Index: 0,
				Delta: &llm.Message{
					ToolCalls: []llm.ToolCall{delta},
				},
			},
		}

	case StreamEventTypeCustomToolCallInputDelta:
		// Custom tool call input delta - accumulate and emit as tool call delta
		if streamEvent.ItemID != nil {
			callID, ok := s.state.itemToCallID[*streamEvent.ItemID]
			if !ok {
				callID = *streamEvent.ItemID
			}

			if tc, ok := s.state.toolCalls[callID]; ok {
				tc.ResponseCustomToolCall.Input += streamEvent.Delta
				toolCallIdx := s.state.toolCallIndex[callID]

				resp.Choices = []llm.Choice{
					{
						Index: 0,
						Delta: &llm.Message{
							ToolCalls: []llm.ToolCall{
								{
									Index: toolCallIdx,
									Type:  llm.ToolTypeResponsesCustomTool,
									ResponseCustomToolCall: &llm.ResponseCustomToolCall{
										CallID: callID,
										Name:   tc.ResponseCustomToolCall.Name,
										Input:  streamEvent.Delta,
									},
								},
							},
						},
					},
				}
			}
		}

	case StreamEventTypeCustomToolCallInputDone:
		callID := streamEvent.CallID
		if callID == "" && streamEvent.ItemID != nil {
			callID = s.state.itemToCallID[*streamEvent.ItemID]
			if callID == "" {
				callID = *streamEvent.ItemID
			}
		}
		emitted, err := s.reconcileCustomToolCallInput(resp, callID, streamEvent.Input)
		if err != nil {
			return err
		}
		if !emitted {
			return nil
		}

	case StreamEventTypeContentPartAdded:
		if streamEvent.Part != nil && streamEvent.Part.Type == "output_text" {
			s.textPart(streamEvent)
		} else if streamEvent.Part != nil && streamEvent.Part.Type == "refusal" {
			s.refusalPart(streamEvent)
		}
		return nil // Intentionally skip this event

	case StreamEventTypeRefusalDelta:
		resp.Choices = []llm.Choice{{Index: 0, Delta: s.refusalDelta(streamEvent, streamEvent.Delta)}}

	case StreamEventTypeRefusalDone:
		delta := s.recoverRefusalDone(streamEvent, streamEvent.Refusal)
		if delta == nil {
			return nil
		}
		resp.Choices = []llm.Choice{{Index: 0, Delta: delta}}

	case StreamEventTypeContentPartDone:
		if streamEvent.Part == nil || streamEvent.Part.Type != "refusal" {
			return nil
		}
		delta := s.recoverRefusalDone(streamEvent, lo.FromPtr(streamEvent.Part.Refusal))
		if delta == nil {
			return nil
		}
		resp.Choices = []llm.Choice{{Index: 0, Delta: delta}}

	case StreamEventTypeOutputTextDelta:
		resp.Choices = []llm.Choice{{Index: 0, Delta: s.textDelta(streamEvent, streamEvent.Delta)}}

	case StreamEventTypeReasoningSummaryTextDelta, StreamEventTypeReasoningTextDelta:
		itemID := lo.FromPtr(streamEvent.ItemID)
		delta := streamEvent.Delta
		if itemID != "" && delta != "" && streamEvent.Type == StreamEventTypeReasoningSummaryTextDelta {
			if s.state.summaryCursors == nil {
				s.state.summaryCursors = make(map[string]reasoningSummaryCursor)
			}
			cursor := s.state.summaryCursors[itemID]
			delta = cursor.appendDelta(lo.FromPtr(streamEvent.SummaryIndex), delta)
			s.state.summaryCursors[itemID] = cursor
		}
		s.state.reasoningContent.WriteString(delta)
		if itemID == "" {
			return nil // Intentionally skip an unassociated reasoning delta
		}
		resp.TransformerMetadata = map[string]any{
			responsesReasoningItemTransformerMetadataKey: map[string]any{
				"id": itemID,
			},
		}

		resp.Choices = []llm.Choice{
			{
				Index: 0,
				Delta: &llm.Message{
					ID:               itemID,
					ReasoningContent: &delta,
				},
			},
		}

	case StreamEventTypeOutputTextDone:
		delta := s.recoverTextDone(streamEvent)
		if delta == nil {
			return nil
		}
		resp.Choices = []llm.Choice{{Index: 0, Delta: delta}}

	case StreamEventTypeReasoningSummaryTextDone, StreamEventTypeReasoningTextDone:
		// Reasoning content completed - skip, content was already streamed via deltas
		return nil // Intentionally skip this event

	case StreamEventTypeOutputItemDone:
		if streamEvent.Item == nil {
			return nil // Intentionally skip this event
		}
		if streamEvent.Item.Type == "custom_tool_call" {
			callID := streamEvent.Item.CallID
			if callID == "" {
				callID = s.state.itemToCallID[streamEvent.Item.ID]
				if callID == "" {
					callID = streamEvent.Item.ID
				}
			}
			if streamEvent.Item.Input == nil {
				return nil // Intentionally skip an item without a final input.
			}

			emitted, err := s.reconcileCustomToolCallInput(resp, callID, *streamEvent.Item.Input)
			if err != nil {
				return err
			}
			if !emitted {
				return nil
			}
			break
		}
		if streamEvent.Item.Type == "compaction" || streamEvent.Item.Type == "compaction_summary" {
			resp.Choices = []llm.Choice{{
				Index: 0,
				Delta: lo.ToPtr(convertOutputToMessage([]Item{*streamEvent.Item}, s.state.transformerMetadata)),
			}}
			break
		}
		if streamEvent.Item.Type == "web_search_call" {
			appendResponseWebSearchCallMetadata(s.state.transformerMetadata, *streamEvent.Item)
			if resp.TransformerMetadata == nil {
				resp.TransformerMetadata = make(map[string]any)
			}
			resp.TransformerMetadata[responsesWebSearchCallsTransformerMetadataKey] = s.state.transformerMetadata[responsesWebSearchCallsTransformerMetadataKey]
			break
		}
		if streamEvent.Item.Type == "reasoning" {
			if streamEvent.Item.ID == "" {
				return nil // Intentionally skip this event
			}

			encryptedContent := shared.EncodeOpenAIEncryptedContent(streamEvent.Item.EncryptedContent)
			if encryptedContent == nil || *encryptedContent == "" {
				encryptedContent = s.state.pendingReasoningEncryptedContent[streamEvent.Item.ID]
			}
			delete(s.state.pendingReasoningEncryptedContent, streamEvent.Item.ID)
			if encryptedContent == nil || *encryptedContent == "" {
				return nil // Intentionally skip this event
			}
			s.state.reasoningOutputEmitted = true

			resp.TransformerMetadata = map[string]any{
				responsesReasoningItemTransformerMetadataKey: map[string]any{
					"id":   streamEvent.Item.ID,
					"done": true,
				},
			}
			resp.Choices = []llm.Choice{
				{
					Index: 0,
					Delta: &llm.Message{
						ReasoningSignature: encryptedContent,
					},
				},
			}
			break
		}
		if streamEvent.Item.Type != "message" {
			return nil // Intentionally skip this event
		}

		msg := convertOutputToMessage([]Item{*streamEvent.Item}, s.state.transformerMetadata)
		s.recoverItemRefusal(resp, streamEvent)
		if len(msg.Annotations) == 0 {
			return nil // Intentionally skip this event
		}
		if len(s.state.transformerMetadata) > 0 {
			resp.TransformerMetadata = s.state.transformerMetadata
			s.state.transformerMetadataEmitted = true
		}

		resp.Choices = []llm.Choice{
			{
				Index: 0,
				Delta: &llm.Message{
					Annotations: msg.Annotations,
				},
			},
		}

	case StreamEventTypeReasoningSummaryPartAdded, StreamEventTypeReasoningSummaryPartDone:
		// These events don't need special handling - skip
		return nil // Intentionally skip this event

	case StreamEventTypeResponseCompleted:
		if s.responseCompleted {
			return nil
		}
		explicitResponseError := streamEvent.Response != nil && streamEvent.Response.Error != nil
		failedResponse := streamEvent.Response != nil && (explicitResponseError ||
			(streamEvent.Response.Status != nil && *streamEvent.Response.Status == "failed"))
		// Only an explicit error object is a transport failure eligible for
		// failover. Status-only failures are emitted by compatibility providers
		// even when the response itself remains consumable, so keep mapping those
		// to finish_reason=error as before.
		if explicitResponseError && !s.hasGeneratedOutput() {
			responseErr := responseErrorFromResponse(streamEvent.Response)
			if responseErr.Detail.RequestID == "" {
				responseErr.Detail.RequestID = streamEvent.RequestID
			}
			return responseErr
		}
		s.recoverTerminalText(resp, streamEvent.Response)
		s.recoverTerminalRefusal(resp, streamEvent.Response)
		// Response completed - emit two events: one with finish_reason, one with usage
		s.responseCompleted = true
		emptyCompletion := !s.hasGeneratedOutput()
		if streamEvent.Response != nil {
			s.state.previousResponseID = streamEvent.Response.PreviousResponseID
			resp.PreviousResponseID = s.state.previousResponseID
			emptyCompletion = emptyCompletion &&
				responseOutputOnlyBlankText(streamEvent.Response.Output) &&
				streamEvent.Response.Error == nil &&
				(streamEvent.Response.Status == nil || *streamEvent.Response.Status == "completed")
		}
		resp.EmptyCompletionCandidate = emptyCompletion
		if len(s.state.transformerMetadata) > 0 && !s.state.transformerMetadataEmitted {
			resp.TransformerMetadata = s.state.transformerMetadata
			s.state.transformerMetadataEmitted = true
		}

		// Some compatible providers report abnormal outcomes in response.completed
		// instead of a separate terminal event. Preserve those statuses too.
		finishReason := ""
		if failedResponse {
			finishReason = "error"
		}
		if streamEvent.Response != nil && streamEvent.Response.Status != nil {
			switch *streamEvent.Response.Status {
			case "incomplete":
				// Distinguish truncation from content-filter rejection via the
				// incomplete details the upstream attached to the response.
				reason := ""
				if streamEvent.Response.IncompleteDetails != nil {
					reason = streamEvent.Response.IncompleteDetails.Reason
				}
				switch reason {
				case "content_filter":
					finishReason = "content_filter"
				default:
					finishReason = "length"
				}
			case "failed":
				finishReason = "error"
			case "cancelled", "canceled":
				finishReason = "cancelled"
			}
		}
		if finishReason == "" {
			if len(s.state.toolCalls) > 0 {
				finishReason = "tool_calls"
			} else {
				finishReason = "stop"
			}
		}

		// First event: finish_reason with empty delta
		resp.Choices = []llm.Choice{
			{
				Index:        0,
				Delta:        &llm.Message{},
				FinishReason: &finishReason,
			},
		}

	case StreamEventTypeResponseFailed:
		if s.responseCompleted {
			return nil
		}
		if !s.hasGeneratedOutput() {
			if streamEvent.Response == nil {
				return responseErrorFromStreamEvent(&streamEvent)
			}
			responseErr := responseFailedError(streamEvent)
			if streamEvent.Response.Usage != nil {
				s.state.usage = streamEvent.Response.Usage.ToUsage()
				s.enqueue(&llm.Response{Usage: s.state.usage})
			}
			return responseErr
		}
		s.responseCompleted = true
		finishReason := "error"
		resp.Choices = []llm.Choice{{
			Index:        0,
			Delta:        &llm.Message{},
			FinishReason: &finishReason,
		}}
		if streamEvent.Response != nil {
			s.state.previousResponseID = streamEvent.Response.PreviousResponseID
			resp.PreviousResponseID = s.state.previousResponseID
		}

	case StreamEventTypeResponseIncomplete:
		if s.responseCompleted {
			return nil
		}
		s.recoverTerminalText(resp, streamEvent.Response)
		s.recoverTerminalRefusal(resp, streamEvent.Response)
		// Response incomplete (e.g., max tokens)
		s.responseCompleted = true
		finishReason := "length"
		if streamEvent.Response != nil && streamEvent.Response.IncompleteDetails != nil &&
			streamEvent.Response.IncompleteDetails.Reason == "content_filter" {
			finishReason = "content_filter"
		}
		resp.Choices = []llm.Choice{
			{
				Index:        0,
				FinishReason: &finishReason,
			},
		}

	case StreamEventTypeResponseCancelled:
		if s.responseCompleted {
			return nil
		}
		// Response cancelled
		s.responseCompleted = true
		finishReason := "cancelled"
		resp.Choices = []llm.Choice{
			{
				Index:        0,
				FinishReason: &finishReason,
			},
		}

	case StreamEventTypeError:
		return newErrorEventResponseError(event.Data, event.Type)

	case StreamEventTypeImageGenerationPartialImage,
		StreamEventTypeImageGenerationGenerating,
		StreamEventTypeImageGenerationInProgress,
		StreamEventTypeImageGenerationCompleted:
		// Handle image generation events
		if streamEvent.PartialImageB64 != "" {
			imageURL := xurl.BuildDataURL("image/png", streamEvent.PartialImageB64, true)
			resp.Choices = []llm.Choice{
				{
					Index: 0,
					Delta: &llm.Message{
						Content: llm.MessageContent{
							MultipleContent: []llm.MessageContentPart{
								{
									Type: "image_url",
									ImageURL: &llm.ImageURL{
										URL: imageURL,
									},
								},
							},
						},
					},
				},
			}
		} else {
			resp.Choices = []llm.Choice{
				{
					Index: 0,
					Delta: &llm.Message{},
				},
			}
		}

	default:
		// Unknown event type - skip
		return nil // Intentionally skip this event
	}

	if s.responseCompleted && llm.HasTerminalHostedSearch(s.state.transformerMetadata) {
		if resp.TransformerMetadata == nil {
			resp.TransformerMetadata = make(map[string]any)
		}
		resp.TransformerMetadata[responsesWebSearchCallsTransformerMetadataKey] = s.state.transformerMetadata[responsesWebSearchCallsTransformerMetadataKey]
	}

	if s.responseCompleted && streamEvent.Response != nil &&
		(streamEvent.Response.Error != nil || streamEvent.Response.IncompleteDetails != nil) {
		resp.IntentionalStop = streamEvent.Response.Error == nil &&
			(streamEvent.Type == StreamEventTypeResponseIncomplete ||
				(streamEvent.Response.Status != nil && *streamEvent.Response.Status == "incomplete")) &&
			isIntentionalIncomplete(streamEvent.Response.IncompleteDetails)
		if resp.TransformerMetadata == nil {
			resp.TransformerMetadata = make(map[string]any)
		}
		resp.TransformerMetadata[responsesTerminalDetailsTransformerMetadataKey] = responsesTerminalDetails{
			Error:             sanitizedResponseError(streamEvent.Response.Error),
			IncompleteDetails: streamEvent.Response.IncompleteDetails,
		}
	}

	s.enqueue(resp)

	// Preserve usage on every terminal outcome, after its finish_reason chunk.
	if s.responseCompleted && streamEvent.Response != nil && streamEvent.Response.Usage != nil {
		s.state.usage = streamEvent.Response.Usage.ToUsage()
		s.enqueue(&llm.Response{
			ResponsesAccessPrograms: cloneRaw(s.state.accessPrograms),
			ResponsesEndTurn:        s.state.endTurn,
			Object:                  "chat.completion.chunk",
			ID:                      s.state.responseID,
			Model:                   s.state.responseModel,
			ServiceTier:             s.state.serviceTier,
			Created:                 s.state.created,
			PreviousResponseID:      s.state.previousResponseID,
			Choices:                 []llm.Choice{},
			Usage:                   s.state.usage,
		})
	}

	return nil
}

func rawResponsesEvent(raw []byte, event *StreamEvent) *llm.Response {
	response := &llm.Response{RawResponsesEvent: append([]byte(nil), raw...)}
	if event != nil && event.Response != nil {
		response.ID = event.Response.ID
		response.Model = event.Response.Model
		response.Created = event.Response.CreatedAt
		if event.Response.Usage != nil {
			response.Usage = event.Response.Usage.ToUsage()
		}
	}
	return response
}

func (s *responsesOutboundStream) hasAcceptedSteer(responseID string) bool {
	for _, acceptedResponseID := range s.steerAccepted {
		if acceptedResponseID == responseID {
			return true
		}
	}
	return false
}

func (s *responsesOutboundStream) steeringEventEndsTurn(event StreamEvent) bool {
	if event.Type == "response.steer.pending" {
		return true
	}
	if event.Type == StreamEventTypeResponseFailed || event.Type == StreamEventTypeResponseCancelled {
		return true
	}
	if event.Response == nil {
		return false
	}
	isSteeredResponse := s.hasAcceptedSteer(event.Response.ID)
	switch event.Type {
	case StreamEventTypeResponseCompleted:
		if isSteeredResponse {
			s.steerTerminals[event.Response.ID] = struct{}{}
			return false
		}
		return true
	case StreamEventTypeResponseIncomplete:
		if isSteeredResponse && event.Response.IncompleteDetails != nil && event.Response.IncompleteDetails.Reason == "steered" {
			s.steerTerminals[event.Response.ID] = struct{}{}
			return false
		}
		return true
	default:
		return false
	}
}

func (s *responsesOutboundStream) hasGeneratedOutput() bool {
	return llm.HasTerminalHostedSearch(s.state.transformerMetadata) || s.state.reasoningOutputEmitted || len(s.state.toolCalls) > 0 ||
		s.state.textMeaningful || s.state.refusalDelivered ||
		s.state.reasoningContent.Len() > 0 ||
		len(s.state.pendingReasoningEncryptedContent) > 0
}

func responseFailedError(event StreamEvent) *llm.ResponseError {
	result := responseErrorFromResponse(event.Response)
	if result.Detail.RequestID == "" {
		result.Detail.RequestID = event.RequestID
	}
	status := event.Status
	if status == 0 {
		status = event.StatusCode
	}
	if status >= 400 && status <= 599 {
		result.StatusCode = status
	}
	if event.Response != nil {
		result.StatusCode = responseErrorStatusCode(event.Response.Error, result.StatusCode)
		result.Cause = responseErrorCause(result, event.Response.Error, responseErrorHeaders(event.Headers))
	}
	result.SuppressStatusText = true
	// Auth, context and encrypted-content rejections must retain their dedicated recovery paths.
	if result.StatusCode >= 500 || result.StatusCode == http.StatusTooManyRequests {
		result.Cause = errors.Join(result.Cause, llm.ErrEmptyResponse)
	}
	return result
}

func (s *responsesOutboundStream) reconcileCustomToolCallInput(
	resp *llm.Response,
	callID string,
	finalInput string,
) (bool, error) {
	tc, ok := s.state.toolCalls[callID]
	if !ok || tc.ResponseCustomToolCall == nil {
		return false, nil
	}
	if finalInput == "" {
		return false, nil // An empty final event must not overwrite accumulated deltas.
	}

	forwardedInput := tc.ResponseCustomToolCall.Input
	missingInput := ""
	switch {
	case forwardedInput == "":
		missingInput = finalInput
	case strings.HasPrefix(finalInput, forwardedInput):
		missingInput = strings.TrimPrefix(finalInput, forwardedInput)
	default:
		return false, fmt.Errorf("custom tool call input mismatch for call_id %q", callID)
	}

	tc.ResponseCustomToolCall.Input = finalInput
	if missingInput == "" {
		return false, nil
	}

	resp.Choices = []llm.Choice{
		{
			Index: 0,
			Delta: &llm.Message{
				ToolCalls: []llm.ToolCall{
					{
						Index: s.state.toolCallIndex[callID],
						Type:  llm.ToolTypeResponsesCustomTool,
						Async: tc.Async,
						ResponseCustomToolCall: &llm.ResponseCustomToolCall{
							CallID: callID,
							Name:   tc.ResponseCustomToolCall.Name,
							Input:  missingInput,
						},
					},
				},
			},
		},
	}

	return true, nil
}

func equalJSONValues(left, right string) bool {
	leftValue, err := decodeJSONValue(left)
	if err != nil {
		return false
	}

	rightValue, err := decodeJSONValue(right)
	if err != nil {
		return false
	}

	return reflect.DeepEqual(leftValue, rightValue)
}

// decodeJSONValue preserves numeric lexemes so semantic comparisons do not
// lose precision for integers that cannot be represented exactly as float64.
func decodeJSONValue(value string) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.UseNumber()

	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}

	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("unexpected trailing JSON value: %w", err)
	}

	return decoded, nil
}

func (s *responsesOutboundStream) Current() *llm.Response {
	if s.queueIndex < len(s.eventQueue) {
		event := s.eventQueue[s.queueIndex]
		s.queueIndex++

		return event
	}

	return nil
}

func (s *responsesOutboundStream) Err() error {
	if s.err != nil {
		return s.err
	}

	if s.responseCompleted {
		return nil
	}

	return s.stream.Err()
}

func (s *responsesOutboundStream) Close() error {
	return s.stream.Close()
}

// AggregateStreamChunks aggregates OpenAI Responses API streaming chunks into a complete response.
func (t *OutboundTransformer) AggregateStreamChunks(
	ctx context.Context, _ *httpclient.Request,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	return AggregateStreamChunks(ctx, chunks)
}

// A completed relay answer containing only spaces is as empty as no output.
// Refusals, reasoning, tool results and unknown native items are never guessed
// to be empty, because retrying those can repeat already-visible work.
func responseOutputOnlyBlankText(items []Item) bool {
	for _, item := range items {
		if item.Type != "message" || item.Refusal != nil || item.Content == nil {
			return false
		}
		if item.Content.Text != nil && strings.TrimSpace(*item.Content.Text) != "" {
			return false
		}
		for _, part := range item.Content.Items {
			if part.Type != "output_text" || part.Refusal != nil || part.Text != nil && strings.TrimSpace(*part.Text) != "" {
				return false
			}
		}
	}
	return true
}

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/codex"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	responseInterruptWebSocketEventType = "response.interrupt"
	responseCreateWebSocketEventType    = "response.create"
	responseSteerWebSocketEventType     = "response.steer"
	responsesWebSocketMaxMessageSize    = 128 << 20
	responsesWebSocketIdleTimeout       = 5 * time.Minute
	responsesWebSocketPingInterval      = responsesWebSocketIdleTimeout / 2
	responsesWebSocketPingWriteTimeout  = 10 * time.Second
	responsesWebSocketWriteTimeout      = 10 * time.Second
	responsesWebSocketCloseTimeout      = time.Second
	responsesWebSocketMaxActive         = 16
	responsesWebSocketMaxPending        = 64
	responsesWebSocketMaxNamedStreams   = 32
)

type responsesWebSocketProcessFunc func(context.Context, *httpclient.Request) (orchestrator.ChatCompletionResult, error)

type responsesWebSocketErrorFunc func(context.Context, error) *httpclient.Error

// serveResponsesWebSocket implements the downstream Responses WebSocket mode.
func serveResponsesWebSocket(
	c *gin.Context,
	requestTimeout time.Duration,
	process responsesWebSocketProcessFunc,
	transformError responsesWebSocketErrorFunc,
) {
	if !websocket.IsWebSocketUpgrade(c.Request) {
		JSONError(c, http.StatusBadRequest, errors.New("websocket upgrade required"))
		return
	}

	ctx, cancelSession := context.WithCancel(shared.WithResponsesWebSocket(c.Request.Context()))
	defer cancelSession()
	if _, ok := shared.GetSessionID(ctx); !ok {
		ctx = shared.WithSessionID(ctx, "responses-ws-"+uuid.NewString())
	}
	c.Request = c.Request.WithContext(ctx)

	// Codex 0.170 reads this before sending large frames and falls back to HTTP.
	responseHeaders := c.Writer.Header().Clone()
	responseHeaders.Set("X-Codex-Websocket-Max-Message-Bytes", strconv.Itoa(responsesWebSocketMaxMessageSize))
	upgrader := new(websocket.Upgrader)
	conn, err := upgrader.Upgrade(c.Writer, c.Request, responseHeaders)
	if err != nil {
		log.Warn(ctx, "Failed to upgrade Responses WebSocket", log.Cause(err))
		return
	}
	writer := &responsesWebSocketWriter{conn: conn}
	defer writer.close(websocket.CloseInternalServerErr)

	conn.SetReadLimit(responsesWebSocketMaxMessageSize)
	if err := conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout)); err != nil {
		log.Warn(ctx, "Failed to set Responses WebSocket read deadline", log.Cause(err))
		return
	}
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout))
	})

	pingDone := make(chan struct{})
	defer close(pingDone)
	go runResponsesWebSocketPings(ctx, writer, pingDone, cancelSession, responsesWebSocketPingInterval)

	dispatcher := newResponsesWebSocketDispatcher(ctx, cancelSession, conn, writer, c.Request, requestTimeout, process, transformError)
	defer dispatcher.wait()
	for {
		messageType, message, readErr := conn.ReadMessage()
		if readErr != nil {
			var networkErr net.Error
			if ctx.Err() != nil {
				writer.close(websocket.CloseGoingAway)
			} else if websocket.IsCloseError(readErr, websocket.CloseNormalClosure, websocket.CloseGoingAway) ||
				(errors.As(readErr, &networkErr) && networkErr.Timeout() && len(dispatcher.pending) == 0) {
				writer.close(websocket.CloseNormalClosure)
			} else if !websocket.IsCloseError(readErr, websocket.CloseNormalClosure, websocket.CloseGoingAway) && ctx.Err() == nil {
				writer.close(websocket.CloseInternalServerErr)
			}
			if !websocket.IsCloseError(readErr, websocket.CloseNormalClosure, websocket.CloseGoingAway) &&
				!errors.Is(readErr, io.EOF) && ctx.Err() == nil {
				log.Warn(ctx, "Failed to read Responses WebSocket message", log.Cause(readErr))
			}
			return
		}
		if err := conn.SetReadDeadline(time.Now().Add(responsesWebSocketIdleTimeout)); err != nil {
			log.Warn(ctx, "Failed to refresh Responses WebSocket read deadline", log.Cause(err))
			return
		}

		if messageType != websocket.TextMessage {
			if err := writeResponsesWebSocketError(writer, invalidResponsesWebSocketRequest("Responses WebSocket events must be sent as text messages", ""), ""); err != nil {
				return
			}
			continue
		}

		streamID, eventType, envelopeErr := responsesWebSocketEnvelope(message)
		if envelopeErr != nil {
			if err := writeResponsesWebSocketError(writer, envelopeErr, ""); err != nil {
				return
			}
			continue
		}
		if eventType == responseSteerWebSocketEventType || eventType == responseInterruptWebSocketEventType {
			if _, authErr := middleware.RefreshAPIKeyContext(ctx); authErr != nil {
				if err := writeResponsesWebSocketError(writer, authErr, ""); err != nil {
					return
				}
				continue
			}
			var controlErr *httpclient.Error
			if eventType == responseInterruptWebSocketEventType {
				controlErr = dispatcher.routeInterrupt(message)
			} else {
				controlErr = dispatcher.routeSteer(message)
			}
			if controlErr != nil {
				if err := writeResponsesWebSocketError(writer, controlErr, ""); err != nil {
					return
				}
			}
			continue
		}

		lane, laneErr := dispatcher.admit(streamID, len(message))
		if laneErr != nil {
			if err := writeResponsesWebSocketError(writer, laneErr, streamID); err != nil {
				return
			}
			continue
		}

		dispatcher.dispatch(lane, streamID, append([]byte(nil), message...))
	}
}

type responsesWebSocketWriter struct {
	budget              streamWriteBudget
	activeWriteDeadline atomic.Int64
	conn                responsesWebSocketMessageWriter
	mu                  sync.Mutex
	closeOnce           sync.Once
}

// Control frames are safe alongside a data writer. Never wait for the data
// mutex to close a session: a stalled stream must not prevent shutdown.
func (w *responsesWebSocketWriter) close(code int) {
	w.closeOnce.Do(func() {
		if conn, ok := w.conn.(interface {
			WriteControl(int, []byte, time.Time) error
			Close() error
		}); ok {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(responsesWebSocketCloseTimeout))
			_ = conn.Close()
		}
	})
}

type responsesWebSocketMessageWriter interface {
	SetWriteDeadline(time.Time) error
	WriteMessage(int, []byte) error
}

type responsesWebSocketLane struct {
	session responsesWebSocketSession
	tail    <-chan struct{}
	owner   *shared.ResponsesLane
	mu      sync.Mutex
	active  bool
	gpt6    bool
	steer   *shared.ResponsesWebSocketSteering
}

type responsesWebSocketDispatcher struct {
	ctx               context.Context
	cancel            context.CancelFunc
	conn              *websocket.Conn
	writer            *responsesWebSocketWriter
	rawRequest        *http.Request
	requestTimeout    time.Duration
	process           responsesWebSocketProcessFunc
	transformError    responsesWebSocketErrorFunc
	active            chan struct{}
	pending           chan struct{}
	lanes             map[string]*responsesWebSocketLane
	responseLanes     map[string]*responsesWebSocketLane
	terminalResponses shared.ResponsesWebSocketTerminals
	pendingInterrupts map[string]struct{}
	mu                sync.Mutex
	namedStreams      int
	wg                sync.WaitGroup
	closeOnce         sync.Once
	queueBudget       *shared.ResponsesBudget
	retainedBudget    *shared.ResponsesBudget
}

func newResponsesWebSocketDispatcher(
	ctx context.Context,
	cancel context.CancelFunc,
	conn *websocket.Conn,
	writer *responsesWebSocketWriter,
	rawRequest *http.Request,
	requestTimeout time.Duration,
	process responsesWebSocketProcessFunc,
	transformError responsesWebSocketErrorFunc,
) *responsesWebSocketDispatcher {
	return &responsesWebSocketDispatcher{
		ctx:            ctx,
		cancel:         cancel,
		conn:           conn,
		writer:         writer,
		rawRequest:     rawRequest,
		requestTimeout: requestTimeout,
		process:        process,
		transformError: transformError,
		active:         make(chan struct{}, responsesWebSocketMaxActive),
		pending:        make(chan struct{}, responsesWebSocketMaxPending),
		lanes:          make(map[string]*responsesWebSocketLane),
		responseLanes:  make(map[string]*responsesWebSocketLane),
		queueBudget:    shared.NewResponsesBudget(128 << 20),
		retainedBudget: shared.NewResponsesBudget(64 << 20),
	}
}

func (d *responsesWebSocketDispatcher) reserve(size int) bool {
	if !d.queueBudget.Replace(0, size) {
		return false
	}
	select {
	case d.pending <- struct{}{}:
		return true
	default:
		d.queueBudget.Replace(size, 0)
		return false
	}
}

func (d *responsesWebSocketDispatcher) routeSteer(message []byte) *httpclient.Error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(message, &raw); err != nil || raw == nil {
		return invalidResponsesWebSocketRequest("invalid response.steer JSON payload", "")
	}
	for key := range raw {
		switch key {
		case "type", "previous_response_id", "input":
		default:
			return invalidResponsesWebSocketRequest("response.steer accepts only type, previous_response_id, and input", key)
		}
	}
	var payload struct {
		Type               string          `json:"type"`
		PreviousResponseID string          `json:"previous_response_id"`
		Input              json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(message, &payload); err != nil || payload.Type != responseSteerWebSocketEventType || payload.PreviousResponseID == "" || len(payload.Input) == 0 {
		return invalidResponsesWebSocketRequest("response.steer requires previous_response_id and input", "input")
	}
	var inputItems []json.RawMessage
	if err := json.Unmarshal(payload.Input, &inputItems); err == nil {
		if len(inputItems) == 0 {
			return invalidResponsesWebSocketRequest("response.steer input must be a non-empty string or array", "input")
		}
	} else {
		var inputText string
		if json.Unmarshal(payload.Input, &inputText) != nil || strings.TrimSpace(inputText) == "" {
			return invalidResponsesWebSocketRequest("response.steer input must be a non-empty string or array", "input")
		}
	}
	d.mu.Lock()
	lane := d.responseLanes[payload.PreviousResponseID]
	d.mu.Unlock()
	if lane == nil {
		return responsesWebSocketRequestError("response not found on this WebSocket connection", "previous_response_id", "response_not_found")
	}
	return lane.sendActiveEvent(message)
}

func (d *responsesWebSocketDispatcher) registerResponseID(id string, lane *responsesWebSocketLane) {
	if strings.TrimSpace(id) == "" || lane == nil {
		return
	}
	d.mu.Lock()
	d.responseLanes[id] = lane
	d.mu.Unlock()
}

func (d *responsesWebSocketDispatcher) unregisterLane(lane *responsesWebSocketLane) {
	if lane == nil {
		return
	}
	d.mu.Lock()
	for responseID, registeredLane := range d.responseLanes {
		if registeredLane == lane {
			delete(d.responseLanes, responseID)
		}
	}
	d.mu.Unlock()
}

func (d *responsesWebSocketDispatcher) admit(streamID string, size int) (*responsesWebSocketLane, *httpclient.Error) {
	lane := d.lanes[streamID]
	if lane == nil && streamID != "" && d.namedStreams >= responsesWebSocketMaxNamedStreams {
		return nil, responsesWebSocketRequestError(
			"This WebSocket connection has reached its maximum number of distinct stream IDs (32). Reuse an existing stream_id or open a new WebSocket connection.",
			"stream_id",
			"websocket_stream_limit_reached",
		)
	}

	if !d.reserve(size) {
		return nil, responsesWebSocketQueueLimitError()
	}
	if lane != nil {
		return lane, nil
	}
	ready := make(chan struct{})
	close(ready)
	lane = &responsesWebSocketLane{tail: ready}
	lane.owner = shared.NewResponsesLane("responses-lane-"+uuid.NewString(), d.retainedBudget)
	lane.session.budget = d.retainedBudget
	d.lanes[streamID] = lane
	if streamID != "" {
		d.namedStreams++
	}

	return lane, nil
}

func (l *responsesWebSocketLane) begin(model string) *shared.ResponsesWebSocketSteering {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active = true
	model = strings.ToLower(strings.TrimSpace(model))
	if base, _, ok := codex.SpeedModel(model); ok {
		model = base
	}
	l.gpt6 = shared.IsGPT6Model(model)
	l.steer = shared.NewResponsesWebSocketSteering(16)
	return l.steer
}

func (l *responsesWebSocketLane) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active = false
	l.gpt6 = false
	l.steer = nil
}

func (l *responsesWebSocketLane) sendActiveEvent(message []byte) *httpclient.Error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.active || !l.gpt6 || l.steer == nil || !l.steer.Ready() {
		if !l.active {
			return responsesWebSocketRequestError(
				"response not found on this WebSocket connection",
				"previous_response_id",
				"response_not_found",
			)
		}
		return responsesWebSocketRequestError(
			"response.steer is available only for an active GPT-6 response on this WebSocket connection",
			"previous_response_id",
			"steering_not_supported",
		)
	}
	if l.steer.Send(message) {
		return nil
	}
	if !l.steer.Ready() {
		return responsesWebSocketRequestError(
			"response.steer is available only while the upstream GPT-6 WebSocket remains active",
			"previous_response_id",
			"steering_not_supported",
		)
	}
	return responsesWebSocketSteerQueueLimitError()
}

func (d *responsesWebSocketDispatcher) dispatch(lane *responsesWebSocketLane, streamID string, message []byte) {
	previous := lane.tail
	done := make(chan struct{})
	lane.tail = done
	d.wg.Go(func() {
		defer func() { <-d.pending }()
		defer d.queueBudget.Replace(len(message), 0)
		defer close(done)
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error(d.ctx, "Panic while processing Responses WebSocket request", log.Any("panic", recovered))
				d.closeOnce.Do(func() {
					d.writer.close(websocket.CloseInternalServerErr)
					d.cancel()
				})
			}
		}()

		select {
		case <-previous:
		case <-d.ctx.Done():
			return
		}
		select {
		case d.active <- struct{}{}:
			defer func() { <-d.active }()
		case <-d.ctx.Done():
			return
		}

		if err := d.processMessage(lane, streamID, message); err != nil {
			if !errors.Is(err, context.Canceled) && d.ctx.Err() == nil {
				log.Warn(d.ctx, "Failed to write Responses WebSocket result", log.Cause(err))
			}
			d.closeOnce.Do(func() {
				d.writer.close(websocket.CloseInternalServerErr)
				d.cancel()
			})
		}
	})
}

func (d *responsesWebSocketDispatcher) processMessage(lane *responsesWebSocketLane, streamID string, message []byte) error {
	requestCtx := shared.WithResponsesLane(d.ctx, lane.owner)
	var cancel context.CancelFunc
	if d.requestTimeout > 0 {
		requestCtx, cancel = context.WithTimeout(requestCtx, d.requestTimeout)
	} else {
		requestCtx, cancel = context.WithCancel(requestCtx)
	}
	defer cancel()
	requestCtx, authErr := middleware.RefreshAPIKeyContext(requestCtx)
	if authErr != nil {
		return writeResponsesWebSocketError(d.writer, authErr, streamID)
	}
	request, warmup, requestErr := lane.session.prepareRequest(d.rawRequest.WithContext(requestCtx), message)
	defer lane.session.releaseConsumedWarmup()
	if requestErr != nil {
		return writeResponsesWebSocketError(d.writer, requestErr, streamID)
	}
	if warmup != nil {
		return writeResponsesWebSocketWarmup(d.writer, warmup, streamID)
	}

	var modelPayload struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(request.Body, &modelPayload)
	steers := lane.begin(modelPayload.Model)
	defer func() {
		lane.end()
		d.unregisterLane(lane)
	}()

	requestCtx = shared.WithResponsesWebSocketSteer(requestCtx, steers)
	if request.RawRequest != nil {
		request.RawRequest = request.RawRequest.WithContext(requestCtx)
	}

	result, processErr := d.process(requestCtx, request)
	if processErr != nil {
		if lane.session.mergedWarmupBytes == 0 || lane.session.warmupID == "" {
			lane.owner.RetireLeases()
		}
		httpErr := transformResponsesWebSocketError(requestCtx, processErr, d.transformError)
		return writeResponsesWebSocketError(d.writer, httpErr, streamID)
	}

	return writeResponsesWebSocketResult(requestCtx, d.writer, result, d.transformError, streamID, func(id string) {
		d.registerResponseID(id, lane)
	}, func(id string) {
		steers.RememberTerminalResponse(id)
		d.terminalResponses.Remember(id)
	}, func() {
		lane.session.completeRequest(message)
	}, d.observeInterruptEvent)
}

func (d *responsesWebSocketDispatcher) wait() {
	d.cancel()
	d.wg.Wait()
	d.mu.Lock()
	clear(d.responseLanes)
	d.mu.Unlock()
	for _, lane := range d.lanes {
		lane.owner.Close()
		lane.session.releaseWarmup()
	}
}

func runResponsesWebSocketPings(ctx context.Context, writer *responsesWebSocketWriter, done <-chan struct{}, cancel context.CancelFunc, interval time.Duration) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error(ctx, "Panic while sending Responses WebSocket pings", log.Any("panic", recovered))
			cancel()
			writer.close(websocket.CloseInternalServerErr)
		}
	}()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			deadline := time.Now().Add(responsesWebSocketPingWriteTimeout)
			// A control frame waits for an ongoing data write in gorilla/websocket.
			// Do not let the heartbeat cancel a large event before its write budget.
			if active := writer.activeWriteDeadline.Load(); active > deadline.UnixNano() {
				deadline = time.Unix(0, active)
			}
			conn, ok := writer.conn.(interface {
				WriteControl(int, []byte, time.Time) error
			})
			if !ok {
				return
			}
			if err := conn.WriteControl(websocket.PingMessage, nil, deadline); err != nil {
				log.Debug(ctx, "Responses WebSocket heartbeat failed", log.Cause(err))
				// Closing also releases the read loop; cancellation stops every
				// active turn while the downstream connection is unavailable.
				cancel()
				writer.close(websocket.CloseInternalServerErr)
				return
			}
		case <-done:
			return
		case <-ctx.Done():
			writer.close(websocket.CloseGoingAway)
			return
		}
	}
}

func responsesWebSocketEnvelope(message []byte) (string, string, *httpclient.Error) {
	if err := validateResponsesWebSocketControlFields(message); err != nil {
		return "", "", err
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(message, &payload); err != nil || payload == nil {
		return "", "", invalidResponsesWebSocketRequest("invalid Responses WebSocket event JSON payload", "")
	}

	var eventType string
	if rawType, ok := payload["type"]; !ok || json.Unmarshal(rawType, &eventType) != nil || (eventType != responseCreateWebSocketEventType && eventType != responseSteerWebSocketEventType && eventType != responseInterruptWebSocketEventType) {
		return "", "", invalidResponsesWebSocketRequest("expected a response.create, response.steer, or response.interrupt event", "type")
	}

	rawStreamID, ok := payload["stream_id"]
	if !ok {
		return "", eventType, nil
	}
	var streamID string
	if json.Unmarshal(rawStreamID, &streamID) != nil || !validResponsesWebSocketStreamID(streamID) {
		return "", "", responsesWebSocketRequestError(
			"The 'stream_id' field must be a non-empty string with at most 256 characters and may only contain letters, numbers, underscores, hyphens, and periods.",
			"stream_id",
			"invalid_stream_id",
		)
	}

	return streamID, eventType, nil
}

func responsesWebSocketEnvelopeStreamID(message []byte) (string, *httpclient.Error) {
	streamID, _, err := responsesWebSocketEnvelope(message)
	return streamID, err
}

func validResponsesWebSocketStreamID(streamID string) bool {
	if streamID == "" || len(streamID) > 256 {
		return false
	}
	for _, char := range streamID {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_' || char == '-' || char == '.' {
			continue
		}
		return false
	}

	return true
}

type responsesWebSocketSession struct {
	warmupID          string
	warmupPayload     map[string]json.RawMessage
	budget            *shared.ResponsesBudget
	warmupBytes       int
	mergedWarmupBytes int
}

type responsesWebSocketWarmup struct {
	ID                 string
	Model              string
	PreviousResponseID string
}

func (s *responsesWebSocketSession) prepareRequest(
	rawRequest *http.Request,
	message []byte,
) (*httpclient.Request, *responsesWebSocketWarmup, *httpclient.Error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(message, &payload); err != nil || payload == nil {
		return nil, nil, invalidResponsesWebSocketRequest("invalid response.create JSON payload", "")
	}

	var eventType string
	if rawType, ok := payload["type"]; !ok || json.Unmarshal(rawType, &eventType) != nil || eventType != responseCreateWebSocketEventType {
		return nil, nil, invalidResponsesWebSocketRequest("expected a response.create event", "type")
	}

	generate := true
	if rawGenerate, ok := payload["generate"]; ok {
		if err := json.Unmarshal(rawGenerate, &generate); err != nil {
			return nil, nil, invalidResponsesWebSocketRequest("generate must be a boolean", "generate")
		}
	}
	delete(payload, "type")
	delete(payload, "generate")
	delete(payload, "background")
	delete(payload, "stream_id")

	previousResponseID := responseWebSocketStringField(payload, "previous_response_id")
	if s.warmupID != "" && previousResponseID == s.warmupID {
		mergedBytes := responsesWarmupBytes(payload) + s.warmupBytes
		if mergedBytes > 64<<20 || (s.budget != nil && !s.budget.Replace(0, mergedBytes)) {
			return nil, nil, responsesWebSocketRetentionLimitError()
		}
		var err error
		payload, err = mergeResponsesWebSocketWarmup(s.warmupPayload, payload)
		if err != nil {
			if s.budget != nil {
				s.budget.Replace(mergedBytes, 0)
			}
			return nil, nil, invalidResponsesWebSocketRequest(err.Error(), "input")
		}
		s.mergedWarmupBytes = mergedBytes
	}

	if !generate {
		model := responseWebSocketStringField(payload, "model")
		if model == "" {
			return nil, nil, invalidResponsesWebSocketRequest("model is required", "model")
		}

		id := "resp_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if s.budget == nil {
			s.budget = shared.NewResponsesBudget(64 << 20)
		}
		size := responsesWarmupBytes(payload)
		if !s.budget.Replace(s.warmupBytes, size) {
			return nil, nil, responsesWebSocketRetentionLimitError()
		}
		s.warmupBytes = size
		s.warmupID = id
		s.warmupPayload = cloneResponsesWebSocketPayload(payload)

		return nil, &responsesWebSocketWarmup{
			ID:                 id,
			Model:              model,
			PreviousResponseID: responseWebSocketStringField(payload, "previous_response_id"),
		}, nil
	}

	payload["stream"] = json.RawMessage("true")

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, invalidResponsesWebSocketRequest("failed to encode response.create payload", "")
	}

	request := rawRequest.Clone(rawRequest.Context())
	request.Method = http.MethodPost
	request.Body = io.NopCloser(bytes.NewReader(body))
	request.ContentLength = int64(len(body))
	request.Header = responseWebSocketRequestHeaders(rawRequest.Header)

	genericRequest, err := httpclient.ReadHTTPRequest(request)
	if err != nil {
		return nil, nil, invalidResponsesWebSocketRequest(fmt.Sprintf("failed to read response.create payload: %v", err), "")
	}

	genericRequest.JSONBody = append([]byte(nil), message...)

	return genericRequest, nil, nil
}

// A warm-up acknowledged input that never reached an upstream. Retain it until
// a continuation using its ID completes, including retries on this connection.
func (s *responsesWebSocketSession) completeRequest(message []byte) {
	if s.warmupID == "" {
		return
	}
	var request struct {
		PreviousResponseID string `json:"previous_response_id"`
	}
	if json.Unmarshal(message, &request) == nil && request.PreviousResponseID == s.warmupID {
		s.releaseWarmup()
	}
}

func mergeResponsesWebSocketWarmup(
	base map[string]json.RawMessage,
	continuation map[string]json.RawMessage,
) (map[string]json.RawMessage, error) {
	merged := cloneResponsesWebSocketPayload(base)
	for key, value := range continuation {
		if key == "input" || key == "previous_response_id" {
			continue
		}
		merged[key] = append(json.RawMessage(nil), value...)
	}

	baseInput, baseHasInput := base["input"]
	continuationInput, continuationHasInput := continuation["input"]
	switch {
	case baseHasInput && continuationHasInput:
		items, err := appendResponsesWebSocketInput(baseInput, continuationInput)
		if err != nil {
			return nil, err
		}
		merged["input"] = items
	case continuationHasInput:
		merged["input"] = append(json.RawMessage(nil), continuationInput...)
	}

	if previous, ok := base["previous_response_id"]; ok {
		merged["previous_response_id"] = append(json.RawMessage(nil), previous...)
	} else {
		delete(merged, "previous_response_id")
	}

	return merged, nil
}

func appendResponsesWebSocketInput(first, second json.RawMessage) (json.RawMessage, error) {
	firstItems, err := responsesWebSocketInputItems(first)
	if err != nil {
		return nil, err
	}
	secondItems, err := responsesWebSocketInputItems(second)
	if err != nil {
		return nil, err
	}

	items := append(firstItems, secondItems...)
	return json.Marshal(items)
}

func responsesWebSocketInputItems(input json.RawMessage) ([]json.RawMessage, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(input, &items); err == nil {
		return items, nil
	}

	var text string
	if err := json.Unmarshal(input, &text); err != nil {
		return nil, fmt.Errorf("input must be a string or an array")
	}

	item, err := json.Marshal(gin.H{
		"type":    "message",
		"role":    "user",
		"content": text,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to encode warmup input: %w", err)
	}

	return []json.RawMessage{item}, nil
}

func cloneResponsesWebSocketPayload(payload map[string]json.RawMessage) map[string]json.RawMessage {
	cloned := make(map[string]json.RawMessage, len(payload))
	for key, value := range payload {
		cloned[key] = append(json.RawMessage(nil), value...)
	}
	return cloned
}

func responseWebSocketStringField(payload map[string]json.RawMessage, key string) string {
	var value string
	_ = json.Unmarshal(payload[key], &value)
	return value
}

func writeResponsesWebSocketWarmup(writer *responsesWebSocketWriter, warmup *responsesWebSocketWarmup, streamID string) error {
	if warmup == nil {
		return nil
	}

	createdAt := time.Now().Unix()
	response := gin.H{
		"id":         warmup.ID,
		"object":     "response",
		"created_at": createdAt,
		"model":      warmup.Model,
		"status":     "in_progress",
		"output":     []any{},
	}
	if warmup.PreviousResponseID != "" {
		response["previous_response_id"] = warmup.PreviousResponseID
	}

	if err := writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
		"type":            "response.created",
		"sequence_number": 0,
		"response":        response,
	})); err != nil {
		return err
	}
	if err := writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
		"type":            "response.in_progress",
		"sequence_number": 1,
		"response":        response,
	})); err != nil {
		return err
	}

	response["status"] = "completed"
	return writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
		"type":            "response.completed",
		"sequence_number": 2,
		"response":        response,
	}))
}

func responseWebSocketRequestHeaders(headers http.Header) http.Header {
	result := headers.Clone()
	for key := range result {
		canonical := http.CanonicalHeaderKey(key)
		if canonical == "Connection" || canonical == "Upgrade" || strings.HasPrefix(canonical, "Sec-Websocket-") {
			result.Del(key)
		}
	}
	result.Del("Content-Encoding")
	result.Del("Content-Length")
	result.Set("Content-Type", "application/json")

	return result
}

func writeResponsesWebSocketResult(
	ctx context.Context,
	writer *responsesWebSocketWriter,
	result orchestrator.ChatCompletionResult,
	transformError responsesWebSocketErrorFunc,
	streamID string,
	registerResponseID func(string),
	responseTerminal func(string),
	responseCompleted func(),
	observers ...func(*httpclient.StreamEvent) error,
) error {
	if result.ChatCompletionStream != nil {
		stream := result.ChatCompletionStream
		defer stream.Close()

		terminalSeen := false
		terminalTracker := orchestrator.NewStreamTerminalTracker(streamExpectedChoices(stream))
		for stream.Next() {
			if err := ctx.Err(); err != nil {
				if terminalSeen || errors.Is(err, context.Canceled) {
					return nil
				}
				return writeResponsesWebSocketError(writer, transformResponsesWebSocketError(ctx, err, transformError), streamID)
			}
			event := stream.Current()
			if event == nil || len(event.Data) == 0 {
				continue
			}
			if registerResponseID != nil && event.Type == "response.created" {
				registerResponseID(responseIDFromWebSocketEvent(event.Data))
			}
			if responseTerminal != nil {
				switch event.Type {
				case "response.completed", "response.incomplete", "response.failed", "response.cancelled":
					responseTerminal(responseIDFromWebSocketEvent(event.Data))
				}
			}
			for _, observe := range observers {
				if err := observe(event); err != nil {
					return err
				}
			}
			data, err := withResponsesWebSocketStreamID(event.Data, streamID)
			if err != nil {
				return err
			}
			eventType := gjson.GetBytes(event.Data, "type").String()
			if eventType == "error" {
				data = responses.NormalizeWebSocketErrorCodes(data)
			}
			status := gjson.GetBytes(event.Data, "response.status").String()
			if err := writeStreamDelivery(ctx, stream, func() (bool, error) {
				if err := writeResponsesWebSocketMessage(writer, websocket.TextMessage, data); err != nil {
					return false, err
				}
				terminal := !terminalSeen && terminalTracker.Observe(event)
				if terminal {
					terminalSeen = true
				}
				completed := (event.Type == "response.completed" || eventType == "response.completed") &&
					(event.Type == "response.completed" || event.Type == "") &&
					(eventType == "response.completed" || eventType == "") &&
					(status == "completed" || status == "")
				interrupted := isInterruptedResponsesTerminal(event) &&
					(eventType == "response.incomplete" || eventType == "") && (status == "incomplete" || status == "")
				return terminal && (completed || interrupted), nil
			}); err != nil {
				return err
			}
			if (event.Type == "response.completed" || isInterruptedResponsesTerminal(event)) && responseCompleted != nil {
				responseCompleted()
			}
		}

		if err := stream.Err(); err != nil && !terminalSeen {
			return writeResponsesWebSocketError(writer, transformResponsesWebSocketError(ctx, err, transformError), streamID)
		}
		if !terminalSeen && !errors.Is(ctx.Err(), context.Canceled) {
			err := ctx.Err()
			if err == nil {
				err = orchestrator.ErrStreamIncomplete
			}
			return writeResponsesWebSocketError(writer, transformResponsesWebSocketError(ctx, err, transformError), streamID)
		}

		return nil
	}

	if result.ChatCompletion != nil {
		var response json.RawMessage
		if !json.Valid(result.ChatCompletion.Body) {
			return writeResponsesWebSocketError(writer, invalidResponsesWebSocketRequest("invalid Responses result", ""), streamID)
		}
		response = result.ChatCompletion.Body

		if registerResponseID != nil {
			registerResponseID(responseIDFromResponseBody(response))
		}
		if responseTerminal != nil {
			responseTerminal(responseIDFromResponseBody(response))
		}
		if err := writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, gin.H{
			"type":            "response.completed",
			"sequence_number": 0,
			"response":        response,
		})); err != nil {
			return err
		}
		if responseCompleted != nil {
			responseCompleted()
		}
		return nil
	}

	return writeResponsesWebSocketError(writer, invalidResponsesWebSocketRequest("Responses request returned no result", ""), streamID)
}

type responsesWebSocketSteeringState struct {
	accepted map[string]string
	terminal map[string]struct{}
}

type responsesWebSocketProtocolEvent struct {
	Type  string `json:"type"`
	Steer *struct {
		ID                 string `json:"id"`
		PreviousResponseID string `json:"previous_response_id"`
	} `json:"steer,omitempty"`
	Response *struct {
		ID                string `json:"id"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details,omitempty"`
	} `json:"response,omitempty"`
}

func newResponsesWebSocketSteeringState() *responsesWebSocketSteeringState {
	return &responsesWebSocketSteeringState{
		accepted: make(map[string]string),
		terminal: make(map[string]struct{}),
	}
}

func (s *responsesWebSocketSteeringState) hasAccepted(responseID string) bool {
	for _, acceptedResponseID := range s.accepted {
		if acceptedResponseID == responseID {
			return true
		}
	}
	return false
}

func (s *responsesWebSocketSteeringState) isFinalTerminal(event *httpclient.StreamEvent) bool {
	if event == nil {
		return false
	}
	var payload responsesWebSocketProtocolEvent
	if err := json.Unmarshal(event.Data, &payload); err != nil {
		return orchestrator.IsTerminalStreamEvent(event)
	}
	switch payload.Type {
	case "response.steer.accepted":
		if payload.Steer != nil && payload.Steer.ID != "" && payload.Steer.PreviousResponseID != "" {
			s.accepted[payload.Steer.ID] = payload.Steer.PreviousResponseID
		}
		return false
	case "response.steer.failed":
		if payload.Steer == nil {
			return false
		}
		responseID := payload.Steer.PreviousResponseID
		delete(s.accepted, payload.Steer.ID)
		_, terminal := s.terminal[responseID]
		return terminal && !s.hasAccepted(responseID)
	case "response.steer.pending", "response.failed", "response.cancelled":
		return true
	case "response.completed":
		if payload.Response != nil {
			if s.hasAccepted(payload.Response.ID) {
				s.terminal[payload.Response.ID] = struct{}{}
				return false
			}
		}
		return true
	case "response.incomplete":
		if payload.Response != nil && payload.Response.IncompleteDetails != nil && payload.Response.IncompleteDetails.Reason == "steered" {
			if s.hasAccepted(payload.Response.ID) {
				s.terminal[payload.Response.ID] = struct{}{}
				return false
			}
		}
		return true
	default:
		return orchestrator.IsTerminalStreamEvent(event)
	}
}

func responseIDFromResponseBody(raw []byte) string {
	var payload struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &payload)
	return payload.ID
}

func responseIDFromWebSocketEvent(raw []byte) string {
	var payload struct {
		Response struct {
			ID string `json:"id"`
		} `json:"response"`
	}
	_ = json.Unmarshal(raw, &payload)
	return payload.Response.ID
}

func transformResponsesWebSocketError(ctx context.Context, err error, transformError responsesWebSocketErrorFunc) *httpclient.Error {
	if errors.Is(err, shared.ErrResponsesContinuationUnavailable) {
		if recovery, ok := errors.AsType[*httpclient.Error](err); ok {
			return recovery
		}
	}
	if transformError != nil {
		if transformed := transformError(ctx, err); transformed != nil {
			return transformed
		}
	}

	return &httpclient.Error{
		Method:     "",
		URL:        "",
		StatusCode: http.StatusInternalServerError,
		Status:     http.StatusText(http.StatusInternalServerError),
		Body:       []byte(`{"error":{"message":"internal server error","type":"server_error"}}`),
		Headers:    nil,
	}
}

func invalidResponsesWebSocketRequest(message, param string) *httpclient.Error {
	return responsesWebSocketRequestError(message, param, "invalid_request_error")
}

func responsesWebSocketRequestError(message, param, code string) *httpclient.Error {
	detail := gin.H{
		"message": message,
		"type":    "invalid_request_error",
		"code":    code,
	}
	if param != "" {
		detail["param"] = param
	}

	body, _ := json.Marshal(gin.H{"error": detail})
	return &httpclient.Error{
		Method:     "",
		URL:        "",
		StatusCode: http.StatusBadRequest,
		Status:     http.StatusText(http.StatusBadRequest),
		Body:       body,
		Headers:    nil,
	}
}

func responsesWebSocketQueueLimitError() *httpclient.Error {
	httpErr := responsesWebSocketRequestError(
		"This WebSocket connection has reached its pending response limit (64) or queued raw-frame byte limit (128 MiB). Wait for an active response to finish before sending more response.create events.",
		"",
		"websocket_queue_limit_reached",
	)
	httpErr.StatusCode = http.StatusTooManyRequests
	httpErr.Status = http.StatusText(http.StatusTooManyRequests)

	return httpErr
}

func responsesWebSocketSteerQueueLimitError() *httpclient.Error {
	httpErr := responsesWebSocketRequestError(
		"Too much steering input is pending. Wait for the continuation or return required tool results before submitting more.",
		"input",
		"too_many_pending_steers",
	)
	httpErr.StatusCode = http.StatusTooManyRequests
	httpErr.Status = http.StatusText(http.StatusTooManyRequests)

	return httpErr
}

func writeResponsesWebSocketError(writer *responsesWebSocketWriter, httpErr *httpclient.Error, streamID string) error {
	status := http.StatusInternalServerError
	if httpErr != nil && httpErr.StatusCode != 0 {
		status = httpErr.StatusCode
	}

	detail := map[string]any{
		"message": http.StatusText(status),
		"type":    "server_error",
	}
	if httpErr != nil && len(httpErr.Body) > 0 {
		var envelope struct {
			Error map[string]any `json:"error"`
		}
		if err := json.Unmarshal(responses.NormalizeWebSocketErrorCodes(httpErr.Body), &envelope); err == nil && len(envelope.Error) > 0 {
			detail = envelope.Error
		}
	}

	event := gin.H{
		"type":   "error",
		"status": status,
		"error":  detail,
	}
	if headers := retryAdviceEventHeaders(upstreamRetryAdvice(httpErr, status)); len(headers) > 0 {
		event["headers"] = headers
	}
	return writeResponsesWebSocketJSON(writer, responsesWebSocketEvent(streamID, event))
}

func responsesWebSocketEvent(streamID string, event gin.H) gin.H {
	if streamID != "" {
		event["stream_id"] = streamID
	}

	return event
}

func withResponsesWebSocketStreamID(data []byte, streamID string) ([]byte, error) {
	if streamID == "" {
		return data, nil
	}

	var event map[string]json.RawMessage
	if err := json.Unmarshal(data, &event); err != nil {
		return nil, fmt.Errorf("failed to decode Responses WebSocket event: %w", err)
	}
	encodedStreamID, err := json.Marshal(streamID)
	if err != nil {
		return nil, err
	}
	event["stream_id"] = encodedStreamID

	return json.Marshal(event)
}

func writeResponsesWebSocketMessage(writer *responsesWebSocketWriter, messageType int, data []byte) error {
	writer.mu.Lock()
	defer writer.mu.Unlock()

	deadline := writer.budget.deadline(time.Now(), len(data), responsesWebSocketWriteTimeout)
	writer.activeWriteDeadline.Store(deadline.UnixNano())
	defer writer.activeWriteDeadline.Store(0)
	if err := writer.conn.SetWriteDeadline(deadline); err != nil {
		return err
	}

	return writer.conn.WriteMessage(messageType, data)
}

func writeResponsesWebSocketJSON(writer *responsesWebSocketWriter, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}

	return writeResponsesWebSocketMessage(writer, websocket.TextMessage, data)
}

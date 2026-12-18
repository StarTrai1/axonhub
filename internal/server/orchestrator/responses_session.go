package orchestrator

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/requestmedia"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	responsesSessionTTL         = 2 * time.Hour
	responsesSessionMaxRecords  = 2048
	responsesSessionMaxBytes    = 64 << 20
	responsesSessionMaxResponse = 16 << 20
	responsesSessionMaxReplay   = 16 << 20
)

type responsesSessionStore struct {
	mu         sync.Mutex
	byResponse map[responsesSessionKey]*responsesSessionRecord
	order      *list.List
	positions  map[responsesSessionKey]*list.Element
	totalBytes int
	load       responsesSessionLoadFunc
	loadWindow func(context.Context, string) ([]byte, []byte, shared.ResponsesOrigin, bool, error)
	known      func(context.Context, string) (bool, error)
	archive    func(context.Context, []byte, []byte) error
}

type responsesSessionLoadFunc func(ctx context.Context, responseID string) (requestBody, responseBody []byte, found bool, err error)

type responsesSessionKey struct {
	scope      string
	responseID string
}

type responsesSessionRecord struct {
	memoryTask   shared.CodexMemoryTask
	memoryThread string
	input        []json.RawMessage
	output       []json.RawMessage
	sessionID    string
	windowID     string
	updatedAt    time.Time
	size         int
	complete     bool
	origin       shared.ResponsesOrigin
}

func newResponsesSessionStore(loaders ...responsesSessionLoadFunc) *responsesSessionStore {
	store := new(responsesSessionStore)
	store.byResponse = make(map[responsesSessionKey]*responsesSessionRecord)
	store.order = list.New()
	store.positions = make(map[responsesSessionKey]*list.Element)
	if len(loaders) > 0 {
		store.load = loaders[0]
	}
	return store
}

func (s *responsesSessionStore) withContinuationSession(ctx context.Context, previousID string) context.Context {
	if shared.GetResponsesLane(ctx) != nil {
		return ctx
	}
	sessionID, _ := shared.GetSessionID(ctx)
	if previousSessionID, _, found := s.lookupIdentity(ctx, previousID); found && previousSessionID != "" {
		sessionID = previousSessionID
	}
	return shared.WithSessionID(ctx, responseSessionID(sessionID))
}

func (s *responsesSessionStore) lookupOrLoad(ctx context.Context, responseID string) (*responsesSessionRecord, error) {
	if scope, ok := shared.GetSessionScope(ctx); !ok || strings.TrimSpace(scope) == "" {
		return nil, nil
	}
	if record := s.lookup(ctx, responseID); record != nil || s.load == nil && s.loadWindow == nil {
		return record, nil
	}

	var requestBody, responseBody []byte
	var origin shared.ResponsesOrigin
	var found bool
	var err error
	if s.loadWindow != nil {
		requestBody, responseBody, origin, found, err = s.loadWindow(ctx, responseID)
	}
	if err == nil && !found && s.load != nil {
		requestBody, responseBody, found, err = s.load(ctx, responseID)
	}
	if err != nil {
		if shared.IsResponsesRecoveryError(err) {
			return nil, err
		}
		log.Warn(ctx, "Failed to restore persisted Responses session", log.Cause(err))
		return nil, nil
	}
	if !found {
		return nil, nil
	}
	if requestmedia.HasDiscarded(requestBody) {
		return nil, shared.ResponsesRecoveryError()
	}

	var payload map[string]json.RawMessage
	if json.Unmarshal(requestBody, &payload) != nil || responseSessionString(payload["previous_response_id"]) != "" {
		return nil, nil
	}
	record := decodeResponsesSessionRecord(requestBody, responseBody)
	if record == nil {
		return nil, nil
	}
	record.origin = origin
	if origin.ChannelID > 0 {
		attempt := &shared.ResponsesAttempt{}
		attempt.SetOrigin(origin)
		ctx = shared.WithResponsesAttempt(ctx, attempt)
	}
	s.recordSnapshot(ctx, requestBody, responseBody, false)
	return record, nil
}

func decodeResponsesSessionRecord(requestBody, responseBody []byte) *responsesSessionRecord {
	if len(responseBody) == 0 || len(responseBody) > responsesSessionMaxReplay+1024 || len(requestBody) > responsesSessionMaxReplay+1024 {
		return nil
	}

	var requestPayload map[string]json.RawMessage
	if json.Unmarshal(requestBody, &requestPayload) != nil || requestPayload == nil ||
		responseSessionString(requestPayload["previous_response_id"]) != "" {
		return nil
	}

	var response struct {
		ID     string            `json:"id"`
		Status string            `json:"status"`
		Output []json.RawMessage `json:"output"`
		Error  json.RawMessage   `json:"error"`
	}
	if json.Unmarshal(responseBody, &response) != nil || response.ID == "" {
		return nil
	}
	if len(response.Error) > 0 && !bytes.Equal(bytes.TrimSpace(response.Error), []byte("null")) {
		return nil
	}
	// Both spellings have appeared in Responses-compatible implementations.
	//nolint:misspell
	if response.Status == "failed" || response.Status == "cancelled" || response.Status == "canceled" {
		return nil
	}

	input := responseSessionInputItems(requestPayload["input"])
	output := response.Output
	identity := shared.ReadCodexRequestMetadata(nil, requestBody)
	windowID := identity.WindowID
	memoryTask, _ := shared.ReadCodexMemoryTask(nil, requestBody)
	size := rawResponseSessionValuesSize(input) + rawResponseSessionValuesSize(output) + len(windowID) + len(identity.ThreadID)
	if size > responsesSessionMaxReplay {
		return nil
	}
	return &responsesSessionRecord{input: input, output: output, windowID: windowID, size: size, complete: true, memoryTask: memoryTask, memoryThread: identity.ThreadID}
}

func (s *responsesSessionStore) record(ctx context.Context, requestBody, responseBody []byte) {
	s.recordSnapshot(ctx, requestBody, responseBody, true)
}

func (s *responsesSessionStore) recordSnapshot(ctx context.Context, requestBody, responseBody []byte, archive bool) {
	if archive && s.archive != nil {
		if err := s.archive(ctx, requestBody, responseBody); err != nil {
			log.Warn(ctx, "could not retain unified conversation history", log.Cause(err))
		}
	}
	record := decodeResponsesSessionRecord(requestBody, responseBody)
	if record == nil {
		if !json.Valid(responseBody) || !responsesBodyCanContinue(gjson.ParseBytes(responseBody)) {
			return
		}
		record = &responsesSessionRecord{}
	}
	if attempt := shared.GetResponsesAttempt(ctx); attempt != nil {
		record.origin = attempt.Origin()
	}
	if task := shared.GetCodexMemoryTask(ctx); task != shared.CodexMemoryNone {
		record.memoryTask = task
	}
	if record.memoryThread == "" {
		record.memoryThread = shared.ReadCodexRequestMetadata(nil, requestBody).ThreadID
		record.size += len(record.memoryThread)
	}
	var response struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(responseBody, &response) != nil {
		return
	}
	now := time.Now()
	scope, ok := shared.GetSessionScope(ctx)
	if !ok || strings.TrimSpace(scope) == "" {
		return
	}
	sessionID, _ := shared.GetSessionID(ctx)
	key := responsesSessionKey{scope: scope, responseID: response.ID}
	record.sessionID = sessionID
	record.updatedAt = now

	s.mu.Lock()
	defer s.mu.Unlock()
	now = time.Now()
	record.updatedAt = now
	s.evictExpiredLocked(now)
	// The provider and portable-history captures may observe the same completion.
	// A metadata-only or sparse terminal frame cannot replace a fuller snapshot.
	if previous := s.byResponse[key]; previous != nil && previous.complete &&
		(!record.complete || len(previous.output) > len(record.output)) {
		preserved := *previous
		preserved.updatedAt = record.updatedAt
		if record.origin.ChannelID != 0 {
			preserved.origin = record.origin
		}
		record = &preserved
	}
	s.insertLocked(key, record)
	for oldest := s.order.Front(); s.totalBytes > responsesSessionMaxBytes && oldest != nil; oldest = oldest.Next() {
		key, ok := oldest.Value.(responsesSessionKey)
		if !ok {
			break
		}
		previous := s.byResponse[key]
		if previous == nil || previous.size == 0 {
			continue
		}
		metadata := *previous
		metadata.input, metadata.output, metadata.complete, metadata.size = nil, nil, false, 0
		s.totalBytes -= previous.size
		s.byResponse[key] = &metadata
	}
	for len(s.byResponse) > responsesSessionMaxRecords {
		if !s.evictOldestLocked() {
			s.totalBytes = 0
			break
		}
	}
}

func (s *responsesSessionStore) lookup(ctx context.Context, responseID string) *responsesSessionRecord {
	record := s.retainedRecord(ctx, responseID)
	if record == nil {
		return nil
	}

	return &responsesSessionRecord{
		memoryTask:   record.memoryTask,
		memoryThread: record.memoryThread,
		input:        cloneResponseSessionValues(record.input),
		output:       cloneResponseSessionValues(record.output),
		sessionID:    record.sessionID,
		windowID:     record.windowID,
		updatedAt:    record.updatedAt,
		size:         record.size,
		complete:     record.complete,
		origin:       record.origin,
	}
}

// lookupIdentity reads only immutable routing metadata, without cloning history.
func (s *responsesSessionStore) lookupIdentity(ctx context.Context, responseID string) (sessionID, windowID string, found bool) {
	if record := s.retainedRecord(ctx, responseID); record != nil {
		return record.sessionID, record.windowID, true
	}
	return "", "", false
}

// Published records are immutable. Callers must copy any payload before returning
// it to code that can modify it; identity-only reads never retain payload slices.
func (s *responsesSessionStore) retainedRecord(ctx context.Context, responseID string) *responsesSessionRecord {
	now := time.Now()
	scope, ok := shared.GetSessionScope(ctx)
	if !ok || strings.TrimSpace(scope) == "" {
		return nil
	}
	key := responsesSessionKey{scope: scope, responseID: responseID}

	s.mu.Lock()
	s.evictExpiredLocked(now)
	record := s.byResponse[key]
	s.mu.Unlock()
	return record
}

func (s *responsesSessionStore) evictExpiredLocked(now time.Time) {
	for oldest := s.order.Front(); oldest != nil; oldest = s.order.Front() {
		key, ok := oldest.Value.(responsesSessionKey)
		if !ok {
			return
		}
		record := s.byResponse[key]
		if record != nil && now.Sub(record.updatedAt) <= responsesSessionTTL {
			return
		}
		s.removeLocked(key)
	}
}

func (s *responsesSessionStore) evictOldestLocked() bool {
	oldest := s.order.Front()
	if oldest == nil {
		return false
	}
	key, ok := oldest.Value.(responsesSessionKey)
	if !ok {
		return false
	}
	s.removeLocked(key)
	return true
}

func (s *responsesSessionStore) insertLocked(key responsesSessionKey, record *responsesSessionRecord) {
	s.removeLocked(key)
	s.byResponse[key] = record
	s.positions[key] = s.order.PushBack(key)
	s.totalBytes += record.size
}

func (s *responsesSessionStore) removeLocked(key responsesSessionKey) {
	if record := s.byResponse[key]; record != nil {
		s.totalBytes -= record.size
	}
	if position := s.positions[key]; position != nil {
		s.order.Remove(position)
	}
	delete(s.positions, key)
	delete(s.byResponse, key)
}

func (s *responsesSessionStore) wrapStream(
	ctx context.Context,
	requestBody []byte,
	stream streams.Stream[*httpclient.StreamEvent],
) streams.Stream[*httpclient.StreamEvent] {
	wrapped := new(responsesSessionStream)
	wrapped.ctx = ctx
	wrapped.store = s
	wrapped.requestBody = append([]byte(nil), requestBody...)
	wrapped.inner = stream

	return wrapped
}

func cacheNativeResponsesSessionStream(
	ctx context.Context,
	state *PersistenceState,
	stream streams.Stream[*httpclient.StreamEvent],
) streams.Stream[*httpclient.StreamEvent] {
	if state == nil || state.responsesSessions == nil || state.RawProviderRequest == nil ||
		!responses.IsResponsesFormat(llm.APIFormat(state.RawProviderRequest.APIFormat)) {
		return stream
	}
	return state.responsesSessions.wrapStream(withNativeHistoryReader(ctx, state), responsesSessionProviderBody(state), stream)
}

type responsesSessionStream struct {
	ctx         context.Context
	store       *responsesSessionStore
	requestBody []byte
	inner       streams.Stream[*httpclient.StreamEvent]
	current     *httpclient.StreamEvent
	chunks      []*httpclient.StreamEvent
	chunksBytes int
	terminal    bool
	recorded    bool
	overflow    bool
	completed   map[int]json.RawMessage
	outputBytes int
	outputLimit bool
}

func (s *responsesSessionStream) AcknowledgeDelivery() {
	if observer, ok := s.inner.(streams.DeliveryAcknowledger); ok {
		observer.AcknowledgeDelivery()
	}
}

func (s *responsesSessionStream) DeliveryAcknowledged() bool {
	observer, ok := s.inner.(streams.DeliveryAcknowledger)
	return ok && observer.DeliveryAcknowledged()
}

func (s *responsesSessionStream) WaitForFinalization() {
	if waiter, ok := s.inner.(streams.FinalizationWaiter); ok {
		waiter.WaitForFinalization()
	}
}

func (s *responsesSessionStream) Deliver(ctx context.Context, write func() (bool, error)) error {
	boundary, ok := s.inner.(streams.DeliveryBoundary)
	if ok {
		return boundary.Deliver(ctx, write)
	}
	terminal, err := write()
	if err == nil && terminal {
		s.AcknowledgeDelivery()
	}
	return err
}

func (s *responsesSessionStream) ExpectedStreamChoices() int {
	choices, ok := s.inner.(interface{ ExpectedStreamChoices() int })
	if !ok {
		return 0
	}
	return choices.ExpectedStreamChoices()
}

func (s *responsesSessionStream) Next() bool {
	if !s.inner.Next() {
		s.current = nil
		return false
	}

	s.current = s.inner.Current()
	if s.current != nil {
		s.captureCompletedItem()
		if !s.overflow {
			s.chunksBytes += len(s.current.Type) + len(s.current.LastEventID) + len(s.current.Data)
			if s.chunksBytes > responsesSessionMaxResponse {
				s.chunks = nil
				s.overflow = true
			} else {
				s.chunks = append(s.chunks, &httpclient.StreamEvent{
					Type:        s.current.Type,
					LastEventID: s.current.LastEventID,
					Data:        append([]byte(nil), s.current.Data...),
					Size:        s.current.Size,
				})
			}
		}
		if IsTerminalStreamEvent(s.current) {
			s.terminal = true
			s.recordCompleted()
		}
	}

	return true
}

func (s *responsesSessionStream) Current() *httpclient.StreamEvent { return s.current }

func (s *responsesSessionStream) Err() error { return s.inner.Err() }

func (s *responsesSessionStream) Close() error {
	return s.inner.Close()
}

func (s *responsesSessionStream) recordCompleted() {
	if s.recorded || !s.terminal {
		return
	}

	if body, rejected := s.terminalSnapshot(); rejected || len(body) > 0 {
		if !rejected {
			s.store.record(s.ctx, s.requestBody, body)
		}
		s.recorded = true
		s.chunks = nil
		s.completed = nil
		return
	}
	if s.overflow {
		return
	}

	body, _, err := responses.AggregateStreamChunks(s.ctx, s.chunks)
	if err != nil {
		return
	}

	s.store.record(s.ctx, s.requestBody, body)
	s.recorded = true
}

func (s *responsesSessionStream) captureCompletedItem() {
	if s.outputLimit ||
		(s.current.Type != "response.output_item.done" && !bytes.Contains(s.current.Data, []byte(`"response.output_item.done"`))) {
		return
	}
	if len(s.current.Data) > responsesSessionMaxReplay {
		s.completed = nil
		s.outputLimit = true
		return
	}
	var event struct {
		Type        string          `json:"type"`
		OutputIndex int             `json:"output_index"`
		Item        json.RawMessage `json:"item"`
	}
	if json.Unmarshal(s.current.Data, &event) != nil || event.Type != "response.output_item.done" ||
		event.OutputIndex < 0 || len(event.Item) == 0 || bytes.Equal(event.Item, []byte("null")) {
		return
	}
	if s.completed == nil {
		s.completed = make(map[int]json.RawMessage)
	}
	if previous := s.completed[event.OutputIndex]; previous != nil && !bytes.Equal(previous, event.Item) {
		s.completed = nil
		s.outputLimit = true
		return
	}
	s.outputBytes += len(event.Item) - len(s.completed[event.OutputIndex])
	if s.outputBytes > responsesSessionMaxReplay || (len(s.completed) >= responsesSessionMaxRecords && s.completed[event.OutputIndex] == nil) {
		s.completed = nil
		s.outputLimit = true
		return
	}
	s.completed[event.OutputIndex] = event.Item
}

func (s *responsesSessionStream) terminalSnapshot() ([]byte, bool) {
	if s.current == nil || len(s.current.Data) > responsesSessionMaxReplay {
		return nil, false
	}
	var event struct {
		Type     string          `json:"type"`
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(s.current.Data, &event) != nil {
		return nil, false
	}
	if event.Type == "response.incomplete" {
		if !responsesBodyCanContinue(gjson.ParseBytes(event.Response)) {
			return nil, true
		}
		// The interrupt's terminal output is authoritative. Previously streamed
		// items may have been discarded; never fill them back into this snapshot.
		return event.Response, false
	}
	if event.Type != "response.completed" {
		return nil, false
	}
	var snapshot struct {
		ID     string            `json:"id"`
		Status string            `json:"status"`
		Output []json.RawMessage `json:"output"`
		Error  json.RawMessage   `json:"error,omitempty"`
	}
	if json.Unmarshal(event.Response, &snapshot) != nil {
		return nil, false
	}
	if len(snapshot.Error) > 0 && !bytes.Equal(bytes.TrimSpace(snapshot.Error), []byte("null")) {
		return nil, true
	}
	if snapshot.Status != "" && snapshot.Status != "completed" {
		return nil, true
	}
	if snapshot.ID == "" || snapshot.Status != "completed" {
		return nil, false
	}
	if len(snapshot.Output) > 0 && (s.outputLimit || len(snapshot.Output) >= len(s.completed)) {
		return event.Response, false
	}
	if s.outputLimit || len(s.completed) == 0 {
		return nil, false
	}
	snapshot.Output = make([]json.RawMessage, 0, len(s.completed))
	for index := range len(s.completed) {
		item, ok := s.completed[index]
		if !ok {
			return nil, false
		}
		snapshot.Output = append(snapshot.Output, item)
	}
	body, err := json.Marshal(snapshot)
	if err != nil {
		return nil, false
	}
	return body, false
}

func cloneResponseSessionValue(value json.RawMessage) json.RawMessage {
	return append(json.RawMessage(nil), value...)
}

func cloneResponseSessionValues(values []json.RawMessage) []json.RawMessage {
	cloned := make([]json.RawMessage, len(values))
	storage := make([]byte, rawResponseSessionValuesSize(values))
	offset := 0
	for index, value := range values {
		if len(value) == 0 {
			continue
		}
		end := offset + copy(storage[offset:], value)
		cloned[index] = storage[offset:end:end]
		offset = end
	}
	return cloned
}

func rawResponseSessionValuesSize(values []json.RawMessage) int {
	total := 0
	for _, value := range values {
		total += len(value)
	}
	return total
}

func responseSessionID(sessionID string) string {
	if sessionID != "" {
		return sessionID
	}
	return "responses-" + uuid.NewString()
}

func responseSessionString(value json.RawMessage) string {
	var result string
	_ = json.Unmarshal(value, &result)
	return result
}

func responseSessionInputItems(value json.RawMessage) []json.RawMessage {
	if len(value) == 0 || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		return nil
	}

	var items []json.RawMessage
	if json.Unmarshal(value, &items) == nil {
		return items
	}

	var text string
	if json.Unmarshal(value, &text) != nil {
		return nil
	}
	item, err := json.Marshal(map[string]any{
		"type":    "message",
		"role":    "user",
		"content": text,
	})
	if err != nil {
		return nil
	}
	return []json.RawMessage{item}
}

func normalizeResponseSessionInput(value json.RawMessage) (json.RawMessage, bool) {
	var items []json.RawMessage
	if json.Unmarshal(value, &items) != nil {
		return value, false
	}

	normalized, changed := normalizeResponseSessionItems(items)
	if !changed {
		return value, false
	}

	encoded, err := json.Marshal(normalized)
	if err != nil {
		return value, false
	}
	return encoded, true
}

func normalizeResponseSessionItems(items []json.RawMessage) ([]json.RawMessage, bool) {
	normalized := make([]json.RawMessage, 0, len(items))
	changed := false
	for _, item := range items {
		var object map[string]json.RawMessage
		if json.Unmarshal(item, &object) != nil || object == nil {
			normalized = append(normalized, cloneResponseSessionValue(item))
			continue
		}
		_, hasStatus := object["status"]
		itemType := responseSessionString(object["type"])
		itemID := responseSessionString(object["id"])
		localID := (itemType == "message" && strings.HasPrefix(itemID, "item_")) ||
			(itemType == "function_call" && itemID != "" && itemID == responseSessionString(object["call_id"]))
		if !hasStatus && !localID {
			normalized = append(normalized, cloneResponseSessionValue(item))
			continue
		}
		if responseSessionString(object["type"]) == "web_search_call" {
			normalized = append(normalized, cloneResponseSessionValue(item))
			continue
		}

		delete(object, "status")
		if localID {
			delete(object, "id")
		}
		encoded, err := json.Marshal(object)
		if err != nil {
			normalized = append(normalized, cloneResponseSessionValue(item))
			continue
		}
		normalized = append(normalized, encoded)
		changed = true
	}
	return normalized, changed
}

// Cache the submitted provider input with the downstream logical identity.
func responsesSessionProviderBody(state *PersistenceState) []byte {
	if state == nil || state.RawProviderRequest == nil {
		return nil
	}
	return responsesLogicalSessionBody(state, state.RawProviderRequest.Body)
}

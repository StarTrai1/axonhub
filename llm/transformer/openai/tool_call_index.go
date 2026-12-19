package openai

import (
	"fmt"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
)

// toolCallIndexer fills in the tool call indexes that some upstreams leave out of stream chunks.
// Gemini's OpenAI-compatible endpoint sends each parallel tool call whole in its own chunk without
// an index, so every call would decode as index 0 and be merged into one call downstream.
type toolCallIndexer struct {
	// next is the index of the next new tool call, per choice index.
	next map[int]int
	// last is the index of the tool call the latest delta belonged to, per choice index.
	last map[int]int
	// ids holds the ID of each tool call seen so far.
	ids   map[toolCallKey]string
	names map[toolCallKey]string
	// upstream maps each explicitly supplied index to its current output index.
	upstream map[toolCallKey]int
}

type toolCallKey struct {
	choiceIndex int
	index       int
}

func newToolCallIndexer() *toolCallIndexer {
	return &toolCallIndexer{
		next: make(map[int]int), last: make(map[int]int), ids: make(map[toolCallKey]string),
		upstream: make(map[toolCallKey]int), names: make(map[toolCallKey]string),
	}
}

// index returns the index of the tool call at choices[choicePos].delta.tool_calls[pos] of the raw chunk.
// A call without an index starts a new call when it has a new ID or a name, and otherwise continues the last call.
func (x *toolCallIndexer) index(data []byte, choicePos, choiceIndex, pos, index int, id, name string) int {
	rawIndex := gjson.GetBytes(data, fmt.Sprintf("choices.%d.delta.tool_calls.%d.index", choicePos, pos))
	if rawIndex.Type == gjson.Number {
		key := toolCallKey{choiceIndex, index}
		output, known := x.upstream[key]
		previousID := x.ids[toolCallKey{choiceIndex, output}]
		// Some relays reuse an index for a different parallel call. Only a
		// named call with a distinct ID starts a replacement; argument-only
		// fragments continue the current call even if their ID changes.
		last := toolCallKey{choiceIndex, x.last[choiceIndex]}
		if !known && id != "" && name != "" && x.ids[last] == id && x.names[last] == name {
			// A relay can renumber the active call between argument fragments.
			output = last.index
			x.upstream[key] = output
		} else if !known || name != "" && id != "" && previousID != "" && id != previousID {
			// Responses relays can pass their output_index through as a Chat
			// tool index. Allocate a dense sequence per choice, starting at zero.
			output = x.next[choiceIndex]
			x.next[choiceIndex]++
			x.upstream[key] = output
		}
		index = output
	} else {
		continues := x.next[choiceIndex] > 0 &&
			(id == "" && name == "" || id != "" && id == x.ids[toolCallKey{choiceIndex, x.last[choiceIndex]}])
		if continues {
			index = x.last[choiceIndex]
		} else {
			index = x.next[choiceIndex]
			x.next[choiceIndex]++
		}
	}

	x.last[choiceIndex] = index
	if id != "" {
		x.ids[toolCallKey{choiceIndex, index}] = id
	}
	if name != "" {
		x.names[toolCallKey{choiceIndex, index}] = name
	}

	return index
}

// applyToResponse relies on resp keeping the raw chunk's choices and tool calls in order,
// as Response.ToLLMResponse and Message.ToLLMMessage map them one to one.
func (x *toolCallIndexer) applyToResponse(data []byte, resp *llm.Response) {
	for i := range resp.Choices {
		if resp.Choices[i].Delta == nil {
			continue
		}

		for j := range resp.Choices[i].Delta.ToolCalls {
			toolCall := &resp.Choices[i].Delta.ToolCalls[j]
			name := toolCall.Function.Name
			if toolCall.ResponseCustomToolCall != nil {
				name = toolCall.ResponseCustomToolCall.Name
			}
			toolCall.Index = x.index(data, i, resp.Choices[i].Index, j, toolCall.Index, toolCall.ID, name)
		}
	}
}

func (x *toolCallIndexer) applyToChunk(data []byte, chunk *Response) {
	for i := range chunk.Choices {
		if chunk.Choices[i].Delta == nil {
			continue
		}

		for j := range chunk.Choices[i].Delta.ToolCalls {
			toolCall := &chunk.Choices[i].Delta.ToolCalls[j]
			name := toolCall.Function.Name
			if toolCall.Custom != nil {
				name = toolCall.Custom.Name
			}
			toolCall.Index = x.index(data, i, chunk.Choices[i].Index, j, toolCall.Index, toolCall.ID, name)
		}
	}
}

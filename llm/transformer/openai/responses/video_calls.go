package responses

import "slices"

const videoCallsKey = "openai_responses_video_calls"

type indexedVideoCall struct {
	Index int
	Item  Item
}

func hasVideoCalls(output []Item) bool {
	for i := range output {
		if len(output[i].RawVideoCall) > 0 {
			return true
		}
	}
	return false
}

func videoCalls(output []Item) []indexedVideoCall {
	var calls []indexedVideoCall
	for i := range output {
		if len(output[i].RawVideoCall) > 0 {
			calls = append(calls, indexedVideoCall{Index: i, Item: output[i]})
		}
	}
	return calls
}

func insertVideoCalls(output []Item, calls []indexedVideoCall) []Item {
	for _, call := range calls {
		output = slices.Insert(output, min(call.Index, len(output)), call.Item)
	}
	return output
}

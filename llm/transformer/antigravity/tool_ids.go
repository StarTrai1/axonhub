package antigravity

import (
	"fmt"
	"regexp"

	"github.com/looplj/axonhub/llm/transformer/gemini"
)

var invalidClaudeToolIDChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// Normalize only the provider-facing Claude IDs. Reserve already-valid IDs
// before assigning aliases so a cleaned ID cannot capture another call's result.
func normalizeClaudeToolIDs(contents []*gemini.Content) {
	used := make(map[string]bool)
	aliases := make(map[string]string)
	missing := false
	for _, content := range contents {
		for _, part := range content.Parts {
			switch {
			case part.FunctionCall != nil:
				id := part.FunctionCall.ID
				missing = missing || id == ""
				used[id] = true
			case part.FunctionResponse != nil:
				id := part.FunctionResponse.ID
				missing = missing || id == ""
				used[id] = true
			}
		}
	}
	if missing {
		fillMissingClaudeToolIDs(contents, used)
	}
	for _, content := range contents {
		for _, part := range content.Parts {
			call := part.FunctionCall
			if call == nil || !invalidClaudeToolIDChars.MatchString(call.ID) {
				continue
			}
			rawID := call.ID
			if alias, ok := aliases[rawID]; ok {
				call.ID = alias
				continue
			}
			base := invalidClaudeToolIDChars.ReplaceAllString(rawID, "_")
			alias := base
			for suffix := 1; used[alias]; suffix++ {
				alias = fmt.Sprintf("%s_%d", base, suffix)
			}
			used[alias] = true
			aliases[rawID] = alias
			call.ID = alias
		}
	}
	for _, content := range contents {
		for _, part := range content.Parts {
			if result := part.FunctionResponse; result != nil {
				if alias, ok := aliases[result.ID]; ok {
					result.ID = alias
				}
			}
		}
	}
}

// Google may omit tool IDs. Pair each model turn only with its following user
// turns. Reserve all explicit IDs before choosing synthetic IDs for parallel calls.
func fillMissingClaudeToolIDs(contents []*gemini.Content, used map[string]bool) {
	seq := 0
	nextID := func() string {
		for {
			seq++
			id := fmt.Sprintf("call_%d", seq)
			if !used[id] {
				used[id] = true
				return id
			}
		}
	}
	for i, content := range contents {
		if content.Role != "model" {
			continue
		}
		var calls []*gemini.FunctionCall
		for _, part := range content.Parts {
			if part.FunctionCall != nil {
				calls = append(calls, part.FunctionCall)
			}
		}
		if len(calls) == 0 {
			continue
		}
		var results []*gemini.FunctionResponse
		for j := i + 1; j < len(contents) && contents[j].Role == "user"; j++ {
			for _, part := range contents[j].Parts {
				if part.FunctionResponse != nil {
					results = append(results, part.FunctionResponse)
				}
			}
		}
		pairClaudeToolIDs(calls, results, nextID)
	}
}

func pairClaudeToolIDs(calls []*gemini.FunctionCall, results []*gemini.FunctionResponse, nextID func() string) {
	anonymous := make(map[string][]*gemini.FunctionCall)
	known := make(map[string]bool)
	for _, call := range calls {
		if call.ID == "" {
			anonymous[call.Name] = append(anonymous[call.Name], call)
		} else {
			known[call.ID] = true
		}
	}

	// Match explicit result IDs first, even when the provider reordered results.
	answered := make(map[string]bool)
	for _, result := range results {
		if result.ID == "" {
			continue
		}
		if !known[result.ID] && !answered[result.ID] {
			if queue := anonymous[result.Name]; len(queue) > 0 {
				queue[0].ID = result.ID
				anonymous[result.Name] = queue[1:]
			}
		}
		answered[result.ID] = true
	}
	pending := make(map[string][]string)
	for _, call := range calls {
		if call.ID == "" {
			call.ID = nextID()
		}
		if !answered[call.ID] {
			pending[call.Name] = append(pending[call.Name], call.ID)
		}
	}
	for _, result := range results {
		if queue := pending[result.Name]; result.ID == "" && len(queue) > 0 {
			result.ID = queue[0]
			pending[result.Name] = queue[1:]
		}
	}
}

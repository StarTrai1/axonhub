package responses

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/samber/lo"
)

type reasoningPartKey struct {
	outboundTextPart
	summary bool
}

// A done event can carry the entire part or extend earlier deltas. Track the
// raw provider prefix separately from whitespace inserted between summaries.
func (s *outboundStreamState) reasoningDelta(event StreamEvent) string {
	done := event.Type == StreamEventTypeReasoningTextDone || event.Type == StreamEventTypeReasoningSummaryTextDone
	summary := event.Type == StreamEventTypeReasoningSummaryTextDelta || event.Type == StreamEventTypeReasoningSummaryTextDone
	key := reasoningPartKey{outboundTextPart: textPartKey(event), summary: summary}
	if summary {
		key.contentIndex = lo.FromPtr(event.SummaryIndex)
	}
	part := s.reasoningParts[key]
	text := event.Delta
	if done {
		text = event.Text
		if part != nil {
			var ok bool
			text, ok = strings.CutPrefix(text, part.String())
			if !ok {
				return ""
			}
		}
	}
	if text == "" {
		return ""
	}
	if part == nil {
		if s.reasoningParts == nil {
			s.reasoningParts = make(map[reasoningPartKey]*strings.Builder)
		}
		part = &strings.Builder{}
		s.reasoningParts[key] = part
	}
	part.WriteString(text)
	if !summary || key.itemID == "" {
		return text
	}
	if s.summaryCursors == nil {
		s.summaryCursors = make(map[string]reasoningSummaryCursor)
	}
	cursor := s.summaryCursors[key.itemID]
	text = cursor.appendDelta(key.contentIndex, text)
	s.summaryCursors[key.itemID] = cursor
	return text
}

// reasoningSummaryCursor preserves provider whitespace when flattening summary parts.
type reasoningSummaryCursor struct {
	index int
	last  rune
	seen  bool
}

func (c *reasoningSummaryCursor) appendDelta(index int, text string) string {
	if text == "" {
		return text
	}
	first, _ := utf8.DecodeRuneInString(text)
	if c.seen && c.index != index && !unicode.IsSpace(c.last) && !unicode.IsSpace(first) {
		text = "\n\n" + text
	}
	c.index, c.seen = index, true
	c.last, _ = utf8.DecodeLastRuneInString(text)
	return text
}

// Some compatible providers return reasoning_text in content without a summary.
// Prefer a nonempty summary and never combine it with the alternative text.
func reasoningItemText(item Item) string {
	var text strings.Builder
	var summaryCursor reasoningSummaryCursor
	for i, summary := range item.Summary {
		text.WriteString(summaryCursor.appendDelta(i, summary.Text))
	}
	if text.Len() == 0 && item.Content != nil {
		if item.Content.Text != nil {
			text.WriteString(*item.Content.Text)
		}
		for _, part := range item.Content.Items {
			if part.Text != nil && (part.Type == "" || part.Type == "reasoning_text" || part.Type == "summary_text" || part.Type == "text") {
				text.WriteString(*part.Text)
			}
		}
	}
	if text.Len() == 0 && item.ReasoningContent != nil {
		if item.ReasoningContent.Text != nil {
			text.WriteString(*item.ReasoningContent.Text)
		}
		for _, part := range item.ReasoningContent.Items {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}

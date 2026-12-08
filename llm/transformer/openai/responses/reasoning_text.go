package responses

import "strings"

// Some compatible providers return reasoning_text in content without a summary.
// Prefer a nonempty summary and never combine it with the alternative text.
func reasoningItemText(item Item) string {
	var text strings.Builder
	for _, summary := range item.Summary {
		if summary.Text == "" {
			continue
		}
		if text.Len() > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(summary.Text)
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

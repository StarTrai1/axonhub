package openai

import "github.com/looplj/axonhub/llm"

// Chat nests the grammar under custom.format.grammar. Responses keeps
// syntax and definition directly under format.
type CustomTool struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Format      *CustomToolFormat `json:"format,omitempty"`
}

type CustomToolFormat struct {
	Type    string         `json:"type"`
	Grammar *CustomGrammar `json:"grammar,omitempty"`
}

type CustomGrammar struct {
	Syntax     string `json:"syntax"`
	Definition string `json:"definition"`
}

type CustomCall struct {
	Name  string `json:"name,omitempty"`
	Input string `json:"input"`
}

func (t *CustomTool) toLLM() *llm.ResponseCustomTool {
	result := &llm.ResponseCustomTool{Name: t.Name, Description: t.Description}
	if t.Format != nil {
		result.Format = &llm.ResponseCustomToolFormat{Type: t.Format.Type}
		if grammar := t.Format.Grammar; grammar != nil {
			result.Format.Syntax = grammar.Syntax
			result.Format.Definition = grammar.Definition
		}
	}
	return result
}

func customToolFromLLM(t *llm.ResponseCustomTool) Tool {
	result := &CustomTool{Name: t.Name, Description: t.Description}
	if format := t.Format; format != nil {
		result.Format = &CustomToolFormat{Type: format.Type}
		if format.Type == "grammar" {
			result.Format.Grammar = &CustomGrammar{Syntax: format.Syntax, Definition: format.Definition}
		}
	}
	return Tool{Type: "custom", Custom: result}
}

func namedChatChoice(kind, name string) NamedToolChoice {
	if kind == "custom" {
		return NamedToolChoice{Type: kind, Custom: &ToolFunction{Name: name}}
	}
	return NamedToolChoice{Type: kind, Function: ToolFunction{Name: name}}
}

package gemini

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
)

// An explicit prompt block with no candidates is a provider rejection, not an
// empty generation eligible for retry. Candidate-level endings stay separate.
func geminiPromptBlockError(response *GenerateContentResponse) *llm.ResponseError {
	if len(response.Candidates) != 0 || response.PromptFeedback == nil {
		return nil
	}
	feedback := response.PromptFeedback
	reason := strings.TrimSpace(feedback.BlockReason)
	if reason == "" || reason == "BLOCK_REASON_UNSPECIFIED" {
		return nil
	}
	message := "Gemini blocked the prompt: " + reason
	if detail := strings.TrimSpace(feedback.BlockReasonMessage); detail != "" {
		message += ": " + detail
	}
	return &llm.ResponseError{StatusCode: http.StatusBadRequest, Detail: llm.ErrorDetail{
		Code: reason, Type: "invalid_request_error", Message: message,
	}}
}

// Compatible relays may wrap a Google failure in response.error or a
// singleton array. Only inspect the alternate envelopes on the error/empty path.
func decodeGenerationResponse(data []byte, response *GenerateContentResponse) error {
	err := json.Unmarshal(data, response)
	if len(response.Candidates) != 0 || !bytes.Contains(data, []byte(`"error"`)) {
		return err
	}
	if !json.Valid(data) {
		return err
	}
	root := gjson.ParseBytes(data)
	if root.IsArray() {
		items := root.Array()
		if len(items) != 1 {
			return err
		}
		root = items[0]
	}
	detail := root.Get("error")
	if !detail.IsObject() {
		if root.Get("response.candidates.0").Exists() {
			return err
		}
		detail = root.Get("response.error")
	}
	if !detail.IsObject() {
		return err
	}
	code, _ := strconv.Atoi(detail.Get("code").String())
	if code < 400 || code > 599 {
		if alternate, e := strconv.Atoi(detail.Get("status_code").String()); e == nil && alternate >= 400 && alternate <= 599 {
			code = alternate
		}
	}
	response.Error = &ErrorDetail{Code: code, Status: detail.Get("status").String(), Message: detail.Get("message").String()}
	return nil
}

// geminiInBandError classifies an explicit Google error envelope.
func geminiInBandError(detail *ErrorDetail) *llm.ResponseError {
	if detail == nil {
		return nil
	}
	code := ""
	if detail.Code != 0 {
		code = strconv.Itoa(detail.Code)
	}
	status := detail.Code
	if status < http.StatusBadRequest || status > 599 {
		switch detail.Status {
		case "UNAVAILABLE":
			status = http.StatusServiceUnavailable
		case "INTERNAL":
			status = http.StatusInternalServerError
		default:
			status = llm.InferResponseErrorStatusCode(code, detail.Status, detail.Message)
		}
		if status == 0 {
			status = http.StatusBadGateway
		}
	}
	return &llm.ResponseError{
		StatusCode: status,
		Detail: llm.ErrorDetail{
			Code:    code,
			Type:    detail.Status,
			Message: detail.Message,
		},
	}
}

// A malformed call without a usable tool call is a generation failure, not a
// safety refusal. Track calls per candidate so a call in another choice cannot
// hide the failure, and a call already delivered in a stream is not replayed.
func geminiMalformedToolError(response *GenerateContentResponse, seen map[int64]bool) *llm.ResponseError {
	for _, candidate := range response.Candidates {
		if candidate == nil {
			continue
		}
		hasCall := seen[candidate.Index]
		if candidate.Content != nil {
			for _, part := range candidate.Content.Parts {
				if part != nil && part.FunctionCall != nil {
					hasCall = true
				}
			}
		}
		if hasCall && seen != nil {
			seen[candidate.Index] = true
		}
		if candidate.FinishReason == "MALFORMED_FUNCTION_CALL" && !hasCall {
			return &llm.ResponseError{
				StatusCode: http.StatusBadGateway,
				Detail: llm.ErrorDetail{
					Code:    "MALFORMED_FUNCTION_CALL",
					Type:    "api_error",
					Message: "Gemini response finished with MALFORMED_FUNCTION_CALL",
				},
			}
		}
	}
	return nil
}

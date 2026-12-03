package responses

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// NormalizeWebSocketErrorCodes converts provider codes in an error envelope
// to the nullable string fields understood by Responses WebSocket clients.
func NormalizeWebSocketErrorCodes(body []byte) []byte {
	for _, path := range []string{"error.code", "code"} {
		code := gjson.GetBytes(body, path)
		if code.Type == gjson.Null || code.Type == gjson.String {
			continue
		}
		var updated []byte
		var err error
		status := gjson.GetBytes(body, "error.status")
		switch {
		case status.Type == gjson.String && strings.TrimSpace(status.Str) != "":
			updated, err = sjson.SetBytes(body, path, strings.TrimSpace(status.Str))
		case code.Type == gjson.JSON:
			updated, err = sjson.DeleteBytes(body, path)
		default:
			updated, err = sjson.SetBytes(body, path, code.Raw)
		}
		if err == nil {
			body = updated
		}
	}
	return body
}

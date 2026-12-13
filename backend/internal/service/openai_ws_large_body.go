package service

import (
	"bytes"
	"encoding/json"
)

// openAIWSFieldRange returns the last matching top-level value, as decoding
// into a map would. Validate the whole object before using the WS scanners:
// a skipped field must never hide malformed JSON or a second document.
func openAIWSFieldRange(body []byte, name string) (start, end int, found bool) {
	if !json.Valid(body) {
		return 0, 0, false
	}
	i := skipOpenAIWSJSONSpace(body, 0)
	if body[i] != '{' {
		return 0, 0, false
	}
	i = skipOpenAIWSJSONSpace(body, i+1)
	for body[i] != '}' {
		keyEnd := scanOpenAIWSJSONString(body, i)
		var key string
		if err := json.Unmarshal(body[i:keyEnd], &key); err != nil {
			return 0, 0, false
		}
		colon := skipOpenAIWSJSONSpace(body, keyEnd)
		valueStart := skipOpenAIWSJSONSpace(body, colon+1)
		i = skipOpenAIWSJSONValue(body, valueStart)
		if key == name {
			start, end, found = valueStart, valueStart+len(bytes.TrimSpace(body[valueStart:i])), true
		}
		i = skipOpenAIWSJSONSpace(body, i)
		if body[i] == ',' {
			i = skipOpenAIWSJSONSpace(body, i+1)
		}
	}
	return start, end, found
}

// Strict comparison discards input. Keep the original decoder for all other
// fields, including large numbers, duplicate keys and transport metadata.
func openAIWSStrictComparisonBody(body []byte) []byte {
	const threshold = 1 << 20
	if len(body) < threshold {
		return body
	}
	start, end, ok := openAIWSFieldRange(body, "input")
	if !ok || end-start < threshold {
		return body
	}
	small := make([]byte, 0, len(body)-(end-start)+len("null"))
	small = append(small, body[:start]...)
	small = append(small, "null"...)
	return append(small, body[end:]...)
}

//go:build goexperiment.jsonv2

package handler

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"strings"
)

// Split only the outer object and input array. Keep slices of the original bytes
// (never a Decoder-owned buffer). The default duplicate check includes nested maps.
// Walk the tokens first to preserve the old float64 overflow rejection.
func splitCodexContext(body []byte) (map[string]any, []json.RawMessage, bool) {
	dec := jsontext.NewDecoder(bytes.NewBuffer(body), jsontext.AllowInvalidUTF8(true))
	if dec.PeekKind() != '{' {
		return nil, nil, false
	}
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, nil, false
		}
		if tok.Kind() == '0' {
			if _, e := tok.Float(); e != nil {
				return nil, nil, false
			}
		}
		if dec.StackDepth() == 0 {
			break
		}
	}
	if _, err := dec.ReadToken(); err != io.EOF {
		return nil, nil, false
	}
	dec.Reset(bytes.NewBuffer(body), jsontext.AllowInvalidUTF8(true))
	if _, err := dec.ReadToken(); err != nil {
		return nil, nil, false
	}
	request := make(map[string]any)
	var input []json.RawMessage
	read := func() ([]byte, bool) {
		value, err := dec.ReadValue()
		end := int(dec.InputOffset())
		start := end - len(value)
		if err != nil || start < 0 || end > len(body) {
			return nil, false
		}
		return body[start:end:end], true
	}
	for dec.PeekKind() != '}' {
		kt, err := dec.ReadToken()
		if err != nil || kt.Kind() != '"' {
			return nil, nil, false
		}
		key := kt.String()
		if key != "input" {
			b, ok := read()
			if !ok {
				return nil, nil, false
			}
			request[key] = json.RawMessage(b)
			continue
		}
		if dec.PeekKind() != '[' {
			return nil, nil, false
		}
		if _, err := dec.ReadToken(); err != nil {
			return nil, nil, false
		}
		for dec.PeekKind() != ']' {
			b, ok := read()
			if !ok {
				return nil, nil, false
			}
			input = append(input, json.RawMessage(b))
		}
		if _, err := dec.ReadToken(); err != nil {
			return nil, nil, false
		}
	}
	return request, input, len(input) > 0
}

// Decode only candidate fields. Huge screenshots, tool history and opaque JSON
// in other items should never enter temporary message maps.
func encodeCodexContextItem(raw []byte) ([]byte, bool) {
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	dec := jsontext.NewDecoder(bytes.NewBuffer(raw), jsontext.AllowInvalidUTF8(true))
	if _, err := dec.ReadToken(); err != nil {
		return nil, false
	}
	var typ, ns, name string
	var output []byte
	for dec.PeekKind() != '}' {
		kt, err := dec.ReadToken()
		if err != nil || kt.Kind() != '"' {
			return nil, false
		}
		key := kt.String()
		val, err := dec.ReadValue()
		if err != nil {
			return nil, false
		}
		var dst *string
		switch key {
		case "type":
			dst = &typ
		case "namespace":
			dst = &ns
		case "call_id":
			var s string
			if val.Kind() != '"' || json.Unmarshal(val, &s) != nil || strings.TrimSpace(s) != "" {
				return nil, false
			}
		case "name":
			dst = &name
		case "output":
			end := int(dec.InputOffset())
			if val.Kind() == '"' && end >= len(val) && end <= len(raw) {
				output = raw[end-len(val) : end : end]
			}
		}
		if dst != nil {
			_ = json.Unmarshal(val, dst)
		}
	}
	if typ != "function_call_output" || ns != "agent" || output == nil {
		return nil, false
	}
	var s string
	if json.Unmarshal(output, &s) != nil {
		return nil, false
	}
	text, ok := codexUntrustedContextText(name, s)
	if !ok {
		return nil, false
	}
	b, err := marshalCodexContextMessage(text)
	return b, err == nil
}

func normalizeLargeCodexContext(body []byte) ([]byte, bool) {
	request, input, ok := splitCodexContext(body)
	if !ok {
		return body, false
	}
	changed := false
	for i, raw := range input {
		if b, ok := encodeCodexContextItem(raw); ok {
			input[i] = b
			changed = true
		}
	}
	if !changed {
		return body, false
	}
	request["input"] = input
	b, err := json.Marshal(request)
	if err != nil {
		return body, false
	}
	return b, true
}

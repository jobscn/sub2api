//go:build goexperiment.jsonv2

package service

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
)

// Match Decoder.UseNumber, including large integer and decimal lexemes. Only used for a fresh map.
var largeOpenAINumbers = jsonv2.WithUnmarshalers(jsonv2.UnmarshalFromFunc(
	func(d *jsontext.Decoder, v *any) error {
		if d.PeekKind() != '0' {
			return errors.ErrUnsupported
		}
		tok, err := d.ReadToken()
		if err != nil {
			return err
		}
		*v = json.Number(tok.String())
		return nil
	}))

func decodeOpenAIRequestMap(data []byte, dst *map[string]any) error {
	if len(data) < 1<<20 {
		return decodeOpenAIJSONUseNumber(data, dst)
	}
	var decoded map[string]any
	if err := jsonv2.Unmarshal(data, &decoded, json.DefaultOptionsV1(), largeOpenAINumbers); err != nil {
		// Keep the original decoder's error type, offsets and trailing-data
		// messages for all invalid inputs, including multiple JSON documents.
		return decodeOpenAIJSONUseNumber(data, dst)
	}
	*dst = decoded
	return nil
}

package service

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/tidwall/gjson"
)

// Limit the optimization to inline images in message content. The original
// JSON encoder still handles object ordering, number precision and escaping.
// Only unescaped strings that both encoders emit verbatim can be spliced back.
type wsImageSpan struct {
	start int
	raw   []byte
}

type wsImages struct {
	prefix []byte
	spans  []wsImageSpan
}

// A single large item can share the immutable frame if the allocation it
// pins is effectively the size of the item. Keep the ordinary copies for
// mixed history: even a tiny surviving item could otherwise pin many MiB.
func retainWSBridgeItems(items []json.RawMessage, frame []byte) []json.RawMessage {
	if len(items) == 1 && len(items[0]) >= 1<<20 && len(frame) >= len(items[0]) && cap(frame)-len(items[0]) <= 16<<10 {
		item := items[0]
		return []json.RawMessage{item[:len(item):len(item)]}
	}
	return CloneResponsesWSBridgeReplayItems(items)
}

func splitWSImages(payload []byte) ([]byte, *wsImages) {
	if len(payload) < 1<<20 || !bytes.Contains(payload, []byte(`"data:image/`)) || !json.Valid(payload) {
		return payload, nil
	}
	input := gjson.Get(openAIWSPayloadStringView(payload), "input")
	if !input.IsArray() {
		return payload, nil
	}
	var images wsImages
	saved := 0
	input.ForEach(func(_, message gjson.Result) bool {
		if kind := message.Get("type").String(); kind != "" && kind != "message" {
			return true
		}
		content := message.Get("content")
		if !content.IsArray() {
			return true
		}
		content.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").String() != "input_image" {
				return true
			}
			url := part.Get("image_url")
			if len(url.Raw) < 64<<10 || !strings.HasPrefix(url.Raw, `"data:image/`) {
				return true
			}
			// Skip escaped or non-ASCII values, including HTML-sensitive bytes.
			for i := 1; i < len(url.Raw)-1; i++ {
				c := url.Raw[i]
				if c < 32 || c > 126 || c == '\\' || c == '<' || c == '>' || c == '&' {
					return true
				}
			}
			start := url.Index
			end := start + len(url.Raw)
			if start <= 0 || end > len(payload) || string(payload[start:end]) != url.Raw {
				return true
			}
			images.spans = append(images.spans, wsImageSpan{start, payload[start:end]})
			saved += len(url.Raw)
			return true
		})
		return true
	})
	if saved < 1<<20 {
		return payload, nil
	}
	// A fresh prefix keeps user strings distinct even after JSON unescaping.
	images.prefix = []byte(`"ws-image-` + rand.Text() + "-")
	compact := make([]byte, 0, len(payload)-saved+len(images.spans)*(len(images.prefix)+12))
	pos := 0
	for index, image := range images.spans {
		if image.start < pos {
			return payload, nil
		}
		compact = append(compact, payload[pos:image.start]...)
		compact = append(compact, images.prefix...)
		compact = strconv.AppendInt(compact, int64(index), 10)
		compact = append(compact, '"')
		pos = image.start + len(image.raw)
	}
	return append(compact, payload[pos:]...), &images
}

// Fail closed on a missing, reordered or duplicated value. The caller then
// runs the original transform on the intact input, before sending anything.
func (images *wsImages) restore(body []byte) ([]byte, bool) {
	length := len(body)
	for i, image := range images.spans {
		length += len(image.raw) - len(images.prefix) - len(strconv.Itoa(i)) - 1
	}
	out := make([]byte, 0, length)
	for i, image := range images.spans {
		at := bytes.Index(body, images.prefix)
		if at < 0 {
			return nil, false
		}
		tail := body[at+len(images.prefix):]
		suffix := strconv.Itoa(i) + `"`
		if !bytes.HasPrefix(tail, []byte(suffix)) {
			return nil, false
		}
		out = append(out, body[:at]...)
		out = append(out, image.raw...)
		body = tail[len(suffix):]
	}
	if bytes.Contains(body, images.prefix) {
		return nil, false
	}
	out = append(out, body...)
	if bytes.Contains(out, images.prefix[1:]) {
		return nil, false
	}
	return out, true
}

func adaptWSBridgeTools(body []byte, upstream string, inherited apicompat.ResponsesClientToolMapping, tools []any) ([]byte, apicompat.ResponsesClientToolMapping, error) {
	compact, images := splitWSImages(body)
	if images != nil {
		adapted, mapping, err := adaptResponsesClientToolsForFunctionUpstreamWithMapping(compact, upstream, inherited, tools)
		if err == nil {
			if bytes.Equal(adapted, compact) {
				return body, mapping, nil
			}
			if restored, ok := images.restore(adapted); ok {
				return restored, mapping, nil
			}
		}
	}
	return adaptResponsesClientToolsForFunctionUpstreamWithMapping(body, upstream, inherited, tools)
}

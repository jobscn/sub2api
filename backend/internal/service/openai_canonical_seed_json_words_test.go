//go:build unit

package service

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestCanonicalSeedLongWordsMatchByteScanner(t *testing.T) {
	for alignment := 0; alignment < 8; alignment++ {
		// All byte values in each position, including an early quote, escape,
		// invalid UTF-8, control bytes and the characters escaped by Marshal.
		b := []byte(strings.Repeat(" ", alignment) + "\"" + strings.Repeat("x", 4104) + "\"")
		for i := alignment + 1; i < alignment+17; i++ {
			for v := range 256 {
				b[i] = byte(v)
				end, plain, valid := scanCanonicalJSONString(string(b), alignment)
				wantEnd, wantPlain, wantOK := len(b), true, true
				switch {
				case v < 0x20:
					wantEnd, wantPlain, wantOK = 0, false, false
				case v == '"':
					wantEnd = i + 1
				case v >= 0x80 || v == '\\' || v == '<' || v == '>' || v == '&':
					wantPlain = false
				}
				if end != wantEnd || plain != wantPlain || valid != wantOK {
					t.Fatalf("alignment=%d i=%d value=%d: %d %t %t", alignment, i, v, end, plain, valid)
				}
			}
			b[i] = 'x'
		}
	}
}

func TestCanonicalSeedLargeDataMatchesReference(t *testing.T) {
	for _, end := range []string{"A+Z/=", "<>&", "中文", "\\u2028", "\\\"quoted\\\""} {
		raw := "{\"image_url\":\"data:image/png;base64," + strings.Repeat("zaQ9+/XY", 1<<15) + end + "\"}"
		var buf bytes.Buffer
		if !writeCanonicalSeedJSON(&buf, raw) || buf.String() != normalizeCompatSeedJSON(json.RawMessage(raw)) {
			t.Fatalf("canonical serialization changed at suffix %q", end)
		}
	}
}

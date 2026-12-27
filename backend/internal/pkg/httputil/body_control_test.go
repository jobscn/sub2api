//go:build unit

package httputil

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContainsJSONControlMatchesAllByteValues(t *testing.T) {
	for offset := 0; offset < 8; offset++ {
		b := bytes.Repeat([]byte{0xff}, 40)
		for n := 0; n <= len(b)-offset; n++ {
			s := b[offset : offset+n]
			if containsJSONControl(s) {
				t.Fatal("non-ASCII data reported as a control")
			}
			for i := range s {
				for val := range 256 {
					s[i] = byte(val)
					if containsJSONControl(s) != isJSONControlByte(byte(val)) {
						t.Fatalf("offset=%d n=%d i=%d val=%d", offset, n, i, val)
					}
				}
				s[i] = 0xff
			}
		}
	}
}

func TestLargeJSONControlFallbackAndExactBytes(t *testing.T) {
	for _, char := range []byte{0x00, 0x1f, 0x20, 0x22, 0x5c, 0x7f, 0x80, 0xfe} {
		b := append([]byte("{\"v\":\""), bytes.Repeat([]byte{'a'}, 1<<20)...)
		b = append(b, char, 'x', '"', '}')
		got, err := NormalizeLenientJSONRequestBody(b, int64(len(b)+5))
		require.NoError(t, err)
		if !isJSONControlByte(char) {
			require.True(t, bytes.Equal(b, got))
			require.Same(t, &b[0], &got[0])
			continue
		}
		want := appendJSONUnicodeEscape(bytes.Clone(b[:len(b)-4]), char)
		want = append(want, b[len(b)-3:]...)
		require.True(t, bytes.Equal(want, got))
		_, err = NormalizeLenientJSONRequestBody(b, int64(len(b)+4))
		require.Error(t, err)
	}
}

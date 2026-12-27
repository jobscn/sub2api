//go:build unit

package middleware

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	hu "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func admissionWire(t *testing.T, enc string, n int) []byte {
	t.Helper()
	pre := `{"input":"`
	suf := `"}`
	src := []byte(pre + strings.Repeat("S", n-len(pre)-len(suf)) + suf)
	var b bytes.Buffer
	switch enc {
	case "gzip":
		w := gzip.NewWriter(&b)
		_, err := w.Write(src)
		require.NoError(t, err)
		require.NoError(t, w.Close())
	case "zstd":
		w, err := zstd.NewWriter(&b, zstd.WithEncoderConcurrency(1))
		require.NoError(t, err)
		_, err = w.Write(src)
		require.NoError(t, err)
		require.NoError(t, w.Close())
	}
	return b.Bytes()
}

// The two long-running parents leave 58MiB of normal capacity. A full 64MiB
// speculative reservation would block a compressed child of just 32KiB.
func TestResponsesAdmissionTinyCompressedCanPass(t *testing.T) {
	for _, enc := range []string{"gzip", "zstd"} {
		t.Run(enc, func(t *testing.T) {
			g := NewReadGate(128, 8, 16, 8, 500*time.Millisecond)
			require.True(t, g.regular.slots.TryAcquire(70))
			rt := gateEngine(g, func(c *gin.Context) {
				body, e := hu.ReadRequestBodyWithPrealloc(c.Request)
				if e != nil || int64(len(body)) != c.Request.ContentLength || c.GetHeader("Content-Encoding") != "" {
					t.Errorf("bad decode %v", e)
				}
				c.String(200, fmt.Sprintf("%d", len(body)))
			})
			parent := httptest.NewRequestWithContext(context.Background(), "POST", "/v1/responses", bytes.NewReader(admissionWire(t, enc, 5<<20)))
			parent.Header.Set("Content-Encoding", enc)
			first := runInBackground(rt, parent)
			require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, time.Second, time.Millisecond)
			wire := admissionWire(t, enc, 32<<10)
			var results []<-chan *httptest.ResponseRecorder
			for range 8 {
				r := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(wire))
				r.Header.Set("Content-Encoding", enc)
				results = append(results, runInBackground(rt, r))
			}
			var small int
			for _, ch := range results {
				v := waitResponse(t, ch)
				if v.Code == 200 && v.Body.String() == "32768" {
					small++
				}
			}
			g.regular.slots.Release(70)
			v := waitResponse(t, first)
			t.Logf("%d of 8 small requests passed while busy, larger request status=%d", small, v.Code)
			require.Equal(t, 8, small)
			require.Equal(t, 200, v.Code)
			require.Equal(t, "5242880", v.Body.String())
			require.Empty(t, v.Result().Header.Get("Server-Timing"))
			reclaimed(t, g)
		})
	}
}

func TestResponsesAdmissionCompressedErrorEnvelope(t *testing.T) {
	for _, enc := range []string{"gzip", "deflate", "zstd", "not-supported"} {
		t.Run(enc, func(t *testing.T) {
			g := NewReadGate(128, 8, 16, 8, time.Second)
			run := func() *httptest.ResponseRecorder {
				rt := gateEngine(g, func(c *gin.Context) { t.Error("decoder did not reject invalid input") })
				r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader("invalid compressed input"))
				r.Header.Set("Content-Encoding", enc)
				w := httptest.NewRecorder()
				rt.ServeHTTP(w, r)
				return w
			}
			normal := run()
			require.True(t, g.regular.slots.TryAcquire(70))
			if enc == "not-supported" {
				// Unsupported encodings retain the ordinary decoder path.
				g.regular.slots.Release(70)
			}
			probed := run()
			require.Equal(t, normal.Code, probed.Code)
			require.Equal(t, normal.Body.String(), probed.Body.String())
			require.Equal(t, normal.Header(), probed.Header())
			if enc != "not-supported" {
				g.regular.slots.Release(70)
			}
			reclaimed(t, g)
		})
	}
}

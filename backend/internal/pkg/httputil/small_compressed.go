package httputil

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
)

const TinyWireLimit = 256 << 10
const tinyDecodedLimit = 1 << 20

// TrySmallEncodedBody is only called after the direct regular path refused
// immediate admission. The caller must hold a bounded probe slot. Decoders
// never live across a wait. At most 256KiB of original wire bytes is retained
// while a large body goes back to regular admission.
func TrySmallEncodedBody(req *http.Request) (bool, error) {
	if req.ContentLength <= 0 || req.ContentLength > TinyWireLimit {
		return false, nil
	}
	enc := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Encoding")))
	switch enc {
	case "gzip", "x-gzip", "zstd", "deflate":
	default:
		return false, nil
	}
	ctx := req.Context()
	raw, e := readRequestBodyChunksWithBudget(ctx, req.Body, int(req.ContentLength), req.ContentLength)
	if e != nil {
		return false, e
	}
	decoded, e := decompressBoundedRequestBody(ctx, enc, raw.data, tinyDecodedLimit)
	if e != nil {
		var capErr *http.MaxBytesError
		if errors.As(e, &capErr) && capErr.Limit == tinyDecodedLimit {
			// Leave the existing Content-Encoding intact. The normal reader
			// will re-decode from the start after acquiring its full reservation.
			req.Body = io.NopCloser(bytes.NewReader(raw.data))
			req.ContentLength = int64(len(raw.data))
			return false, nil
		}
		raw.release(ctx)
		return false, e
	}
	raw.release(ctx)
	req.Header.Del("Content-Encoding")
	req.Header.Del("Content-Length")
	req.Body = NewPrereadBody(decoded.data)
	req.ContentLength = int64(len(decoded.data))
	return true, nil
}

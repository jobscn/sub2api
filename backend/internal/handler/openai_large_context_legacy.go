//go:build !goexperiment.jsonv2

package handler

func normalizeLargeCodexContext(body []byte) ([]byte, bool) {
	return normalizeCodexUntrustedContextLegacy(body)
}

package service

import "testing"

func TestCacheMissRequiresReportedZero(t *testing.T) {
	for h, w := range map[string]bool{`{"usage":{"input_tokens":22000,"input_tokens_details":{"cached_tokens":0}}}`: true, `{"usage":{"input_tokens":22000}}`: false, `{"usage":{"input_tokens":22000,"input_tokens_details":{"cached_tokens":null}}}`: false} {
		u, ok := extractOpenAIUsageFromJSONBytes([]byte(h))
		if !ok || u.HasReportedCacheRead() != w {
			t.Fatal(h, w, u)
		}
	}
}

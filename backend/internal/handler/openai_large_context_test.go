//go:build unit

package handler

import (
	"bytes"
	"strings"
	"testing"
)

func TestOpenAIGatewayContextCompat(t *testing.T) {
	pad := strings.Repeat("Q", 1<<20)
	a := `{"type":"function_call_output","namespace":"agent","name":"terminal_info","output":"txt & \\n <zz> \u003c"}`
	for i, p := range []string{
		`{"input":[ITEM,{"role":"user","content":"DATA"}],"n":1234567890123456789,"z":true}`,
		`  { "opaque": [ { "a": "→", "k":1.5e+03,"d": "\u003c<>" } ],"input":[ITEM,{},{"text":"DATA"},null,42,ITEM ], "external":"&<>"}  `,
		`{"input":[ITEM,{"x":"DATA","x":"Q"}]}`,
		`{"input":[ITEM],"input":["DATA"]}`,
		`{"input":[ITEM,"DATA"],"key":{"over":1e900}}`,
		`{"in\u0070ut":["DATA",ITEM,{"literal":"hello \uD800"}]}`,
		`{"input":[ITEM,"DATA"],"key":{"x":"Y","\u0078":"Z"}}`,
		`{"input":[ITEM,"DATA"]} {}`,
		`{"input":[{"type":"function_call_output","namespace":"agent","name":"terminal_info","output":"DATA"}]}`,
		`{"input":[{"type":"function_call_output","namespace":"agent","name":"terminal_info","call_id":null,"output":"DATA"}]}`,
		`{"input":[{"type":"function_call_output","namespace":"agent","name":"browser_tabs","output":42},"DATA"]}`,
		`{"input":[{"type":"function_call_output","namespace":"agent","name":"browser_tabs","output":"ok","call_id":"  "},{"type":"function_call_output","namespace":"agent","name":"terminal_info","output":null},"DATA"]}`,
	} {
		body := []byte(strings.ReplaceAll(strings.ReplaceAll(p, "ITEM", a), "DATA", pad))
		before := bytes.Clone(body)
		want, c := normalizeCodexUntrustedContextLegacy(body)
		got, c2 := normalizeCodexUntrustedContext(body)
		if c != c2 || !bytes.Equal(want, got) {
			t.Errorf("case %d, legacy changed=%v fast changed=%v length %d vs %d", i, c, c2, len(want), len(got))
		}
		if !bytes.Equal(before, body) {
			t.Fatal("source changed")
		}
	}
}

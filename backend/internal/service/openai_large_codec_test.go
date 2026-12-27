//go:build unit

package service

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestOpenAIGatewayMapCompat(t *testing.T) {
	x := strings.Repeat("X", 1<<20)
	for i, src := range []string{
		`{"input":"DATA","a":[0,1.2,1.0e+2,4.000,9007199254740993699,1e9999,{"o":345}],"id":null,"b":true}`,
		`{"input":"DATA","a":1,"a":2,"b":[{},null,false,"xyz",["c"]]}`,
		`{"input":"DATA","a":"\uD800","aB":"世界\uD834\uDD1E","escape":"\u003c&\n","null":null,"z":-0}`,
		`{"input":"DATA","n":2222} {}`,
		`{"input":"DATA","n":033}`,
		`{"input":"DATA","n":4} trailing`,
		`["DATA"]`, `{"input":"DATA"}`,
	} {
		bs := []byte(strings.Replace(src, "DATA", x, 1))
		backup := bytes.Clone(bs)
		var a, b map[string]any
		e1 := decodeOpenAIJSONUseNumber(bs, &a)
		e2 := decodeOpenAIRequestMap(bs, &b)
		if (e1 == nil) != (e2 == nil) {
			t.Errorf("case %d legacy error=%v fast error=%v", i, e1, e2)
			continue
		}
		if e1 == nil && !reflect.DeepEqual(a, b) {
			t.Errorf("case %d value types or precision changed (number=%T)", i, b["a"])
		}
		if !bytes.Equal(bs, backup) {
			t.Fatalf("mutated case %d", i)
		}
		if e1 == nil {
			aa, _ := json.Marshal(a)
			bb, _ := json.Marshal(b)
			if !bytes.Equal(aa, bb) {
				t.Errorf("encoding differs %d", i)
			}
		}
	}
}

func TestOpenAIRequestViewDefersOnlyOneLiteralModelPatch(t *testing.T) {
	pad := strings.Repeat("A", 1<<20)
	for _, tt := range []struct {
		name, fields string
		ok           bool
	}{
		{"regular", `"model" : "original", "n":9007199254740993123`, true},
		{"nested", `"model":"original","extra":{"model":"nested"}`, true},
		{"escaped key", `"mo\u0064el":"original"`, false},
		{"duplicate", `"model":"one","model":"two"`, false},
		{"duplicate escaped", `"model":"one","mo\u0064el":"two"`, false},
		{"missing", `"type":"responses"`, false},
		{"unusual", `"model":null`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(`{ ` + tt.fields + `, "input":"` + pad + `" }`)
			prev := bytes.Clone(body)
			v := newOpenAIRequestView(body)
			v.MarkPatchSet("model", "mapped<&>模型")
			got := v.decodeWithPendingModel(nil)
			if (got != nil) != tt.ok {
				t.Fatal("unexpected model patch eligibility")
			}
			if !v.HasPatches() || !bytes.Equal(prev, body) {
				t.Fatal("pending patch or original input changed")
			}
			if got != nil {
				raw, err := v.materializePatches()
				if err != nil {
					t.Fatal(err)
				}
				expected, err := getOpenAIRequestBodyMap(nil, raw)
				if err != nil || !reflect.DeepEqual(got, expected) {
					t.Fatal("map differs from raw patch")
				}
			}
			v.MarkPatchSet("instructions", "unchanged")
			if v.decodeWithPendingModel(nil) != nil {
				t.Fatal("must keep compound patches on the original path")
			}
		})
	}
}

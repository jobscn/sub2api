package service

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestOpenAIWSLargeBodyStrictComparison(t *testing.T) {
	image := strings.Repeat("A", 2<<20)
	body := []byte(`{"model":"x","in\u0070ut":[{"data":"` + image + `"}],"n":900719925474099312345,"generate":false}`)
	original := bytes.Clone(body)
	got, err := normalizeOpenAIWSPayloadWithoutInputAndPreviousResponseID(body)
	if err != nil || string(got) != `{"model":"x","n":900719925474099312345}` {
		t.Fatalf("comparison size=%d err=%v", len(got), err)
	}
	if !bytes.Equal(body, original) || len(openAIWSStrictComparisonBody(body)) > 100 {
		t.Fatal("expected compact comparison metadata and an unchanged request")
	}
	invalid := append(body, []byte(` {}`)...)
	if _, err := normalizeOpenAIWSPayloadWithoutInputAndPreviousResponseID(invalid); err == nil {
		t.Fatal("accepted trailing JSON")
	}
}

func TestOpenAIWSNormalizedBridgeTools(t *testing.T) {
	raw := []byte(`{"input":[],"tools":123,"to\u006fls":[{"name":"last"}]}`)
	normalized, err := prepareOpenAIWSHTTPBridgeBody(&Account{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	tools, ok := openAIWSHTTPBridgeRawField(normalized, "tools")
	clear(normalized)
	if !ok || string(tools) != `[{"name":"last"}]` {
		t.Fatalf("got %s", tools)
	}
	if _, err := prepareOpenAIWSHTTPBridgeBody(&Account{}, append(raw, '{', '}')); err == nil {
		t.Fatal("invalid input reached normalized tools path")
	}
}

func TestOpenAIWSLargeBodyToolField(t *testing.T) {
	for _, fixture := range []string{
		`{"input":[{"tools":1,"text":"} \" ["}],"tools":[{"name":"x"}]}`,
		` {"tools":123,"to\u006fls" : null  } `,
		`{"tools": true  , "other":0}`,
		`{"tools":"a\\b"}`, `{"nested":{"tools":[]}}`, `[]`, `null`, ``, `{"tools":[]}{}`, `{"tools":[],"input":[}`,
	} {
		body := []byte(fixture)
		var fields map[string]json.RawMessage
		err := json.Unmarshal(body, &fields)
		want, present := fields["tools"]
		if err != nil {
			want, present = nil, false
		}
		start, end, ok := openAIWSFieldRange(body, "tools")
		got := bytes.Clone(body[start:end])
		clear(body)
		if ok != present || !bytes.Equal(got, want) {
			t.Fatalf("%s: got %q/%v want %q/%v", fixture, got, ok, want, present)
		}
	}
}

func TestOpenAIWSLargeBodyPreservesCodexContext(t *testing.T) {
	image := "data:image/png;base64," + strings.Repeat("A", 2<<20)
	first := []byte(`{"model":"gpt-5","input":[{"role":"user","content":[{"type":"input_image","image_url":"` + image + `"}]},{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"}],"tools":[{"name":"lookup","type":"function"}],"generate":false,"store":false}`)
	next := []byte(`{"model":"gpt-5","previous_response_id":"resp_1","input":[{"type":"function_call_output","call_id":"call_1","output":"ok"}],"tools":[{"name":"lookup","type":"function"}],"store":false}`)
	original := bytes.Clone(first)
	history, present, err := openAIWSExtractNormalizedInputSequence(first)
	if err != nil || !present || len(history) != 2 {
		t.Fatalf("initial history: %v", err)
	}
	state, err := buildOpenAIWSIngressPreviousTurnStrictState(first)
	if err != nil || state == nil {
		t.Fatalf("strict state: %v", err)
	}
	// Compare against the original full decode, including the exact number
	// and JSON serialization rules used by the unpatched gateway.
	var reference map[string]any
	if err := decodeOpenAIJSONUseNumber(original, &reference); err != nil {
		t.Fatal(err)
	}
	delete(reference, "input")
	delete(reference, "generate")
	want, err := json.Marshal(reference)
	if err != nil || !bytes.Equal(state.nonInputComparable, want) {
		t.Fatalf("comparison metadata differs from full decode: %v", err)
	}
	replay, ok, err := buildOpenAIWSReplayInputSequence(history, present, next, true)
	if err != nil || !ok || len(replay) != 3 {
		t.Fatalf("replay length=%d err=%v", len(replay), err)
	}
	if !bytes.Equal(first, original) || !bytes.Contains(replay[0], []byte(image)) ||
		!bytes.Equal(replay[1], history[1]) || !bytes.Contains(replay[2], []byte(`"output":"ok"`)) {
		t.Fatal("image or tool history changed during strict comparison")
	}
}

package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
)

func TestOpenAIWSImageBridgeByteEquivalence(t *testing.T) {
	data := make([]byte, 1<<20)
	rng := rand.NewChaCha8([32]byte{42})
	_, err := rng.Read(data)
	require.NoError(t, err)
	url := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data)
	input := `[{"role":"user","content":[{"type":"input_image","image_url":"` + url + `"},{"type":"input_text","text":"<>&你好 \"test\""},{"image_url":"data:image/png;base64,` + strings.Repeat("A", 1<<20) + `","type":"input_image"}]}]`
	payload := []byte(`{"type":"response.create","previous_response_id":"resp_1","generate":false,"model":"gpt-5","n":900719925474099312345,"tools":[{"type":"custom","name":"lookup"}],"input":` + input + `}`)
	original := bytes.Clone(payload)
	compact, images := splitWSImages(payload)
	require.NotNil(t, images)
	require.Len(t, images.spans, 2)
	require.Less(t, len(compact), 1024)
	restored, ok := images.restore(compact)
	require.True(t, ok)
	require.True(t, bytes.Equal(payload, restored))
	_, ok = images.restore(append(bytes.Clone(compact), compact...))
	require.False(t, ok)
	_, ok = images.restore([]byte(`{}`))
	require.False(t, ok)

	want, err := encodeWSBridgeBody(nil, payload)
	require.NoError(t, err)
	got, err := prepareOpenAIWSHTTPBridgeBody(nil, payload)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, got))
	inherited := apicompat.ResponsesClientToolMapping{}
	wantBody, wantMapping, err := adaptResponsesClientToolsForFunctionUpstreamWithMapping(want, "test", inherited, nil)
	require.NoError(t, err)
	gotBody, gotMapping, err := adaptWSBridgeTools(got, "test", inherited, nil)
	require.NoError(t, err)
	require.True(t, bytes.Equal(wantBody, gotBody))
	require.Equal(t, wantMapping, gotMapping)
	require.True(t, bytes.Equal(payload, original))
}

func TestOpenAIWSImageFallback(t *testing.T) {
	url := "data:image/png;base64," + strings.Repeat("x", 1<<20)
	for _, suffix := range []string{`&`, `\u002f`, `","image_url":"last`, `"`} {
		payload := []byte(`{"input":[{"content":[{"type":"input_image","image_url":"` + url + suffix + `"}]}]}`)
		want, originalErr := encodeWSBridgeBody(nil, payload)
		got, err := prepareOpenAIWSHTTPBridgeBody(nil, payload)
		require.Equal(t, originalErr != nil, err != nil)
		require.True(t, bytes.Equal(want, got))
	}
}

func TestOpenAIWSImageReplayOwnership(t *testing.T) {
	frame := make([]byte, 2<<20)
	item := json.RawMessage(frame[200 : len(frame)-20])
	shared := retainWSBridgeItems([]json.RawMessage{item}, frame)
	require.True(t, &item[0] == &shared[0][0])
	require.Equal(t, len(item), cap(shared[0]))
	for _, items := range [][]json.RawMessage{{item[:100]}, {item[:1<<20]}, {item, frame[:100]}} {
		cloned := retainWSBridgeItems(items, frame)
		for i := range items {
			require.False(t, &cloned[i][0] == &items[i][0])
			require.True(t, bytes.Equal(items[i], cloned[i]))
		}
	}
}

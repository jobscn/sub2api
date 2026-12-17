package handler

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/cachediag"
	"github.com/stretchr/testify/require"
)

func testOpenAIWSTurnBodiesRetry(t *testing.T) {
	s := cachediag.SiteWide()
	first := s.Begin(77, 12, t.Name(), time.Now())
	b := newOpenAIWSTurnBodies(first)
	payload := []byte("first")
	b.reset(payload)
	payload[0] = 'x'
	body, ticket, exact := b.take(1, true)
	require.Equal(t, "first", string(body))
	require.Equal(t, first, ticket)
	require.True(t, exact)

	b.reset([]byte("first"))
	_, ticket, exact = b.take(1, false)
	require.Equal(t, first, ticket)
	require.True(t, exact)

	second := s.Begin(77, 12, t.Name(), time.Now())
	b.turns[2] = openAIWSTurnBody{body: []byte("second"), ticket: second}
	b.noteExact(2, true)
	b.noteExact(3, true)
	b.take(2, true)
	b.reset([]byte("reconstructed"))
	require.Len(t, b.turns, 1)
	body, ticket, exact = b.take(1, true)
	require.Equal(t, "reconstructed", string(body))
	require.Equal(t, second, ticket)
	require.False(t, exact)

	b.reset([]byte("reconstructed"))
	_, ticket, exact = b.take(1, false)
	require.Equal(t, second, ticket)
	require.False(t, exact)
	require.Empty(t, b.turns)
	require.Nil(t, b.failed)
}

package handler

import (
	"bytes"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/cachediag"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type openAIWSTurnBody struct {
	body   []byte
	ticket cachediag.Ticket
	exact  bool
}

type openAIWSTurnBodies struct {
	mu     sync.Mutex
	turns  map[int]openAIWSTurnBody
	failed *openAIWSTurnBody
}

func newOpenAIWSTurnBodies(first cachediag.Ticket) *openAIWSTurnBodies {
	return &openAIWSTurnBodies{turns: map[int]openAIWSTurnBody{1: {ticket: first, exact: true}}}
}

// A new proxy attempt renumbers the failed turn to 1. Preserve its original
// ticket so a retry does not start a second cache observation for the same turn.
func (b *openAIWSTurnBodies) reset(payload []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.turns[1]
	if b.failed != nil {
		t = *b.failed
		b.failed = nil
	}
	clear(b.turns)
	// Reconstructed continuation requests are valid for policy checks, but
	// only byte-identical client messages can be archived as originals.
	if t.body != nil {
		t.exact = t.exact && bytes.Equal(t.body, payload)
	}
	t.body = bytes.Clone(payload)
	b.turns[1] = t
}

func (b *openAIWSTurnBodies) noteExact(turn int, exact bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.turns[turn]
	t.exact = exact
	b.turns[turn] = t
}

func (b *openAIWSTurnBodies) set(turn int, payload []byte, c *gin.Context, apiKey *service.APIKey) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.turns[turn]
	if t.body == nil {
		t.ticket = beginPromptCache(c, apiKey)
	}
	t.body = bytes.Clone(payload)
	b.turns[turn] = t
}

func (b *openAIWSTurnBodies) take(turn int, failed bool) ([]byte, cachediag.Ticket, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.turns[turn]
	delete(b.turns, turn)
	if failed && ok {
		b.failed = &t
	}
	return t.body, t.ticket, t.exact
}

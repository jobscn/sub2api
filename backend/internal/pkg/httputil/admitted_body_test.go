package httputil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type admittedReaderProbe struct {
	source  io.Reader
	largest int
}

func (p *admittedReaderProbe) Read(dst []byte) (int, error) {
	p.largest = max(p.largest, len(dst))
	return p.source.Read(dst)
}
func TestAdmittedBodyReadsUntilEOF(t *testing.T) {
	const size = 4 << 20
	for _, tt := range []struct {
		name      string
		size      int
		announced int64
		promoted  bool
	}{
		{"exact", size, size, true}, {"short", size - 37, size, true}, {"overrun", size + 11, size, true},
		{"untrusted long", size, 300 << 20, false}, {"unknown", size, -1, false}, {"first chunk incomplete", 817, 60 << 20, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := bytes.Repeat([]byte("A"), tt.size)
			probe := &admittedReaderProbe{source: bytes.NewReader(data)}
			req := httptest.NewRequest("POST", "/v1/responses", probe)
			req.ContentLength = tt.announced
			budget := NewBodyMemoryBudget(24 << 20)
			ctx, done := WithRequestBodyMemoryBudget(req.Context(), budget)
			req = req.WithContext(ctx)
			AllowAdmittedBodyBuffer(req)
			got, err := ReadRequestBodyWithPrealloc(req)
			require.NoError(t, err)
			require.True(t, bytes.Equal(data, got))
			require.Equal(t, tt.promoted, probe.largest > requestBodyReadMaxInitCap)
			require.Equal(t, int64(cap(got)), requestBodyBudgetUsed(budget))
			done()
			require.Zero(t, requestBodyBudgetUsed(budget))
		})
	}
}

func TestAdmittedBodyRetainsLimitsAndRefunds(t *testing.T) {
	for _, tt := range []struct {
		name        string
		budget      int64
		socketLimit int64
		cancel      bool
	}{
		{"hard request cap", 16 << 20, 2 << 20, false},
		{"insufficient reservation", 3 << 20, 8 << 20, false},
		{"cancel", 16 << 20, 8 << 20, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(make([]byte, 4<<20)))
			req.Body = http.MaxBytesReader(httptest.NewRecorder(), req.Body, tt.socketLimit)
			b := NewBodyMemoryBudget(tt.budget)
			base, cancel := context.WithCancel(req.Context())
			defer cancel()
			ctx, done := WithRequestBodyMemoryBudget(base, b)
			defer done()
			req = req.WithContext(ctx)
			AllowAdmittedBodyBuffer(req)
			if tt.cancel {
				cancel()
			}
			_, err := ReadRequestBodyWithPrealloc(req)
			require.Error(t, err)
			var tooLarge *http.MaxBytesError
			switch {
			case tt.cancel:
				require.ErrorIs(t, err, context.Canceled)
			case tt.budget < 4<<20:
				require.ErrorIs(t, err, ErrRequestBodyMemoryBudget)
			default:
				require.True(t, errors.As(err, &tooLarge))
				require.Equal(t, tt.socketLimit, tooLarge.Limit)
			}
			require.Zero(t, requestBodyBudgetUsed(b))
		})
	}
}

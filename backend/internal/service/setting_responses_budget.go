package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	SettingKeyResponsesBudget = "gateway_responses_body_budget_v1"
	responsesRefresh          = 30 * time.Second
)

// Zero inherits the startup configuration, including an explicitly disabled
// limiter. Never interpret an absent database row as an instruction to enable it.
type ResponsesBudgetOptions struct {
	BudgetMiB int64 `json:"budget_mib"`
	BufferMiB int64 `json:"buffer_mib"`
}

func (v ResponsesBudgetOptions) Validate() error {
	if v.BudgetMiB != 0 && (v.BudgetMiB < 8 || v.BudgetMiB > 4096) {
		return errors.New("budget_mib must be 0 (inherit) or 8 to 4096")
	}
	if v.BufferMiB != 0 && (v.BufferMiB < 16 || v.BufferMiB > 32768) {
		return errors.New("buffer_mib must be 0 (inherit) or 16 to 32768")
	}
	return nil
}

// Per-instance estimates. The rolling window stores counts and sizes only.
type ResponsesBudgetStats struct {
	QueueFull          int64   `json:"queue_full"`
	TimedOut           int64   `json:"timed_out"`
	RetiringReserveMiB int64   `json:"retiring_reserve_mib"`
	DefaultMiB         int64   `json:"default_mib"`
	EffectiveMiB       int64   `json:"effective_mib"`
	UsedMiB            int64   `json:"used_mib"`
	SmallUsedMiB       float64 `json:"small_used_mib"`
	SmallReserveMiB    int64   `json:"small_reserve_mib"`
	DefaultBufferBytes int64   `json:"default_buffer_bytes"`
	BufferLimitBytes   int64   `json:"buffer_limit_bytes"`
	BufferUsedBytes    int64   `json:"buffer_used_bytes"`
	WaitSeconds        int64   `json:"wait_seconds"`
	Pending            int     `json:"pending"`
	CapacityMiB        int64   `json:"capacity_mib"`
	AvailableMiB       *int64  `json:"available_mib"`
	WindowMinutes      int     `json:"window_minutes"`
	Requests           int64   `json:"requests"`
	Queued             int64   `json:"queued"`
	Rejected           int64   `json:"rejected"`
	P95WeightMiB       int64   `json:"p95_weight_mib"`
	MaxWaitMs          int64   `json:"max_wait_ms"`
	LowMiB             *int64  `json:"low_mib"`
	RecommendedMiB     int64   `json:"recommended_mib"`
	Recommendation     string  `json:"recommendation"`
}

type ResponsesBudgetState struct {
	ResponsesBudgetOptions
	ResponsesBudgetStats
}

type ResponsesBudgetController interface {
	SetResponsesBudget(ResponsesBudgetOptions)
	ResponsesBudgetStats() ResponsesBudgetStats
}

type responsesBudgetBinding struct {
	mu         sync.Mutex
	controller ResponsesBudgetController
	saved      ResponsesBudgetOptions
	next       atomic.Int64
}

// The service holds this lock over database reads/writes to prevent an older
// refresh from undoing a local save. Request admission never takes this lock.
func (s *SettingService) BindResponsesBudget(c ResponsesBudgetController) {
	b := &s.responsesBudget
	b.mu.Lock()
	defer b.mu.Unlock()
	b.controller = c
	if s.settingRepo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.loadResponsesBudgetLocked(ctx); err != nil {
		b.next.Store(time.Now().Add(5 * time.Second).UnixNano())
		slog.Warn("Responses budget unavailable at startup, keeping configured values", "error", err)
	}
}

func (s *SettingService) loadResponsesBudgetLocked(ctx context.Context) error {
	b := &s.responsesBudget
	text, err := s.settingRepo.GetValue(ctx, SettingKeyResponsesBudget)
	if err != nil && !errors.Is(err, ErrSettingNotFound) {
		return fmt.Errorf("read request budget: %w", err)
	}
	var opts ResponsesBudgetOptions
	if err == nil && strings.TrimSpace(text) != "" {
		if err := json.Unmarshal([]byte(text), &opts); err != nil {
			return fmt.Errorf("decode request budget: %w", err)
		}
		if err := opts.Validate(); err != nil {
			return err
		}
	}
	b.applyLocked(opts)
	return nil
}

func (b *responsesBudgetBinding) applyLocked(opts ResponsesBudgetOptions) {
	if b.controller != nil {
		b.controller.SetResponsesBudget(opts)
	}
	b.saved = opts
	b.next.Store(time.Now().Add(responsesRefresh).UnixNano())
}

func (s *SettingService) RefreshResponsesBudgetIfDue() {
	if s == nil || s.settingRepo == nil {
		return
	}
	b := &s.responsesBudget
	due := b.next.Load()
	if due == 0 || time.Now().UnixNano() < due || !b.next.CompareAndSwap(due, 0) {
		return
	}
	go func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.next.Load() != 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := s.loadResponsesBudgetLocked(ctx); err != nil {
			b.next.Store(time.Now().Add(5 * time.Second).UnixNano())
			slog.Warn("Responses budget refresh failed, retaining last good values", "error", err)
		}
	}()
}

func (b *responsesBudgetBinding) snapshotLocked() ResponsesBudgetState {
	state := ResponsesBudgetState{ResponsesBudgetOptions: b.saved}
	if b.controller != nil {
		state.ResponsesBudgetStats = b.controller.ResponsesBudgetStats()
	}
	return state
}

func (s *SettingService) GetResponsesBudget(ctx context.Context) (ResponsesBudgetState, error) {
	b := &s.responsesBudget
	b.mu.Lock()
	defer b.mu.Unlock()
	if s.settingRepo == nil || b.controller == nil {
		return ResponsesBudgetState{}, errors.New("request admission is not initialized")
	}
	if err := s.loadResponsesBudgetLocked(ctx); err != nil {
		return ResponsesBudgetState{}, err
	}
	return b.snapshotLocked(), nil
}

func (s *SettingService) UpdateResponsesBudget(ctx context.Context, opts ResponsesBudgetOptions) (ResponsesBudgetState, error) {
	if err := opts.Validate(); err != nil {
		return ResponsesBudgetState{}, err
	}
	raw, err := json.Marshal(opts)
	if err != nil {
		return ResponsesBudgetState{}, err
	}
	b := &s.responsesBudget
	b.mu.Lock()
	defer b.mu.Unlock()
	if s.settingRepo == nil || b.controller == nil {
		return ResponsesBudgetState{}, errors.New("request admission is not initialized")
	}
	if err := s.settingRepo.Set(ctx, SettingKeyResponsesBudget, string(raw)); err != nil {
		return ResponsesBudgetState{}, fmt.Errorf("save request budget: %w", err)
	}
	b.applyLocked(opts)
	return b.snapshotLocked(), nil
}

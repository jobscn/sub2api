//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type budgetControllerTest struct{ current ResponsesBudgetOptions }

func (c *budgetControllerTest) SetResponsesBudget(o ResponsesBudgetOptions) { c.current = o }
func (c *budgetControllerTest) ResponsesBudgetStats() ResponsesBudgetStats {
	return ResponsesBudgetStats{EffectiveMiB: c.current.BudgetMiB, BufferLimitBytes: c.current.BufferMiB << 20}
}

type failedBudgetSave struct{ *panelRateLimitSettingRepo }

func (failedBudgetSave) Set(context.Context, string, string) error { return errors.New("save aborted") }

func TestResponsesBudgetPersistLiveAndInherit(t *testing.T) {
	repo := &panelRateLimitSettingRepo{}
	first := NewSettingService(repo, &config.Config{})
	b := &budgetControllerTest{}
	first.BindResponsesBudget(b)
	require.Zero(t, b.current)
	for _, o := range []ResponsesBudgetOptions{{7, 0}, {4097, 0}, {-1, 64}, {0, 15}, {0, 32769}, {0, -1}} {
		_, err := first.UpdateResponsesBudget(t.Context(), o)
		require.Error(t, err)
	}
	require.Empty(t, repo.values)
	custom := ResponsesBudgetOptions{104, 480}
	st, err := first.UpdateResponsesBudget(t.Context(), custom)
	require.NoError(t, err)
	require.Equal(t, custom, b.current)
	require.EqualValues(t, 104, st.EffectiveMiB)
	second := NewSettingService(repo, &config.Config{})
	c := &budgetControllerTest{}
	second.BindResponsesBudget(c)
	require.Equal(t, custom, c.current)
	broken := NewSettingService(failedBudgetSave{repo}, &config.Config{})
	other := &budgetControllerTest{}
	broken.BindResponsesBudget(other)
	_, err = broken.UpdateResponsesBudget(t.Context(), ResponsesBudgetOptions{16, 16})
	require.Error(t, err)
	require.Equal(t, custom, other.current)
	_, err = first.UpdateResponsesBudget(t.Context(), ResponsesBudgetOptions{})
	require.NoError(t, err)
	require.Zero(t, b.current)
	second.responsesBudget.next.Store(1)
	second.RefreshResponsesBudgetIfDue()
	require.Eventually(t, func() bool {
		second.responsesBudget.mu.Lock()
		defer second.responsesBudget.mu.Unlock()
		return c.current == (ResponsesBudgetOptions{})
	}, 3*time.Second, time.Millisecond)
}

func TestResponsesBudgetRefreshErrorRetainsGoodValue(t *testing.T) {
	repo := &panelRateLimitSettingRepo{}
	svc := NewSettingService(repo, &config.Config{})
	c := &budgetControllerTest{}
	svc.BindResponsesBudget(c)
	saved := ResponsesBudgetOptions{96, 256}
	_, err := svc.UpdateResponsesBudget(t.Context(), saved)
	require.NoError(t, err)
	for range 500 {
		svc.RefreshResponsesBudgetIfDue()
	}
	require.Equal(t, 1, repo.getValueCalls)
	repo.getValueErr = errors.New("database offline")
	_, err = svc.GetResponsesBudget(t.Context())
	require.Error(t, err)
	require.Equal(t, saved, c.current)
	repo.getValueErr = nil
	repo.values[SettingKeyResponsesBudget] = "broken"
	_, err = svc.GetResponsesBudget(t.Context())
	require.Error(t, err)
	require.Equal(t, saved, c.current)
}

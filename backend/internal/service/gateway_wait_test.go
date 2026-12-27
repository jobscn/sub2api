//go:build unit

package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGatewayWaitUsageFields(t *testing.T) {
	raw := 276
	for _, tc := range []struct {
		name        string
		measurement GatewayTimes
		wait, first int
	}{
		{"immediate", GatewayTimes{First: time.Second}, 0, 0},
		{"no token", GatewayTimes{Body: 124 * time.Millisecond}, 124, 0},
		{"sub millisecond", GatewayTimes{User: time.Microsecond, First: time.Millisecond}, 1, 1},
		{"user account and memory", GatewayTimes{User: time.Second, Account: 885 * time.Millisecond, Body: 2 * time.Second, First: 18872 * time.Millisecond}, 3885, 18872},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := UsageLog{FirstTokenMs: &raw}
			tc.measurement.applyTo(&l)
			require.Same(t, &raw, l.FirstTokenMs)
			if tc.wait == 0 {
				require.Nil(t, l.SystemWaitMs)
			} else {
				require.NotNil(t, l.SystemWaitMs)
				require.Equal(t, tc.wait, *l.SystemWaitMs)
			}
			if tc.first == 0 {
				require.Nil(t, l.GatewayFirstTokenMs)
			} else {
				require.NotNil(t, l.GatewayFirstTokenMs)
				require.Equal(t, tc.first, *l.GatewayFirstTokenMs)
			}
		})
	}
}

func TestGatewayWaitFallbackAnchorsToFinalAttempt(t *testing.T) {
	now := time.Now()
	clk := &GatewayWaitClock{start: now, times: GatewayTimes{Account: 400 * time.Millisecond}}
	ms := 25
	got := clk.UsageTimes(now.Add(time.Second), &ms)
	require.Equal(t, 1025*time.Millisecond, got.First)
	require.Equal(t, 400*time.Millisecond, got.Waiting())
	require.Zero(t, clk.UsageTimes(now.Add(time.Second), nil).First)
	clk.times.First = time.Second
	require.Equal(t, time.Second, clk.UsageTimes(now.Add(time.Second), &ms).First)
	var absent *GatewayWaitClock
	require.Zero(t, absent.UsageTimes(now, &ms))
}

func TestGatewayWaitDoesNotChangeBillingOrSchedulerTTFT(t *testing.T) {
	repo := &openAIRecordUsageLogRepoStub{inserted: true}
	billing := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
	svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(repo, billing, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	ms := 450
	result := &OpenAIForwardResult{RequestID: "timed-usage", Model: "gpt-5.1", FirstTokenMs: &ms, Duration: time.Second}
	err := svc.RecordUsage(t.Context(), &OpenAIRecordUsageInput{
		Result: result,
		APIKey: &APIKey{ID: 1, Group: &Group{RateMultiplier: 1}},
		User:   &User{ID: 2}, Account: &Account{ID: 3, Type: AccountTypeAPIKey},
		GatewayTimes: GatewayTimes{Body: 2 * time.Second, User: 100 * time.Millisecond, Account: 50 * time.Millisecond, First: 2700 * time.Millisecond},
	})
	require.NoError(t, err)
	require.Equal(t, 1, billing.calls)
	require.Equal(t, 1, repo.calls)
	require.NotNil(t, repo.lastLog)
	require.Equal(t, 450, *repo.lastLog.FirstTokenMs)
	require.Equal(t, 450, *result.FirstTokenMs)
	require.Equal(t, 1000, *repo.lastLog.DurationMs)
	require.Equal(t, 2700, *repo.lastLog.GatewayFirstTokenMs)
	require.Equal(t, 2150, *repo.lastLog.SystemWaitMs)
}

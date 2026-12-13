//go:build unit

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestUpdateCacheUsesRepositoryNamespace(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := NewUpdateCache(client)

	require.NoError(t, client.Set(ctx, "update:latest", "old-default-value", 0).Err())
	_, err := cache.GetUpdateInfo(ctx, service.DefaultUpdateRepository)
	require.ErrorIs(t, err, redis.Nil)

	require.NoError(t, cache.SetUpdateInfo(ctx, service.DefaultUpdateRepository, "fork", time.Minute))
	require.NoError(t, cache.SetUpdateInfo(ctx, service.OfficialUpdateRepository, "official", time.Minute))
	fork, err := cache.GetUpdateInfo(ctx, service.DefaultUpdateRepository)
	require.NoError(t, err)
	require.Equal(t, "fork", fork)
	official, err := cache.GetUpdateInfo(ctx, service.OfficialUpdateRepository)
	require.NoError(t, err)
	require.Equal(t, "official", official)

	server.FastForward(time.Minute)
	_, err = cache.GetUpdateInfo(ctx, service.DefaultUpdateRepository)
	require.ErrorIs(t, err, redis.Nil)
}

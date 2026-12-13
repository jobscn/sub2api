package repository

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

const updateCacheKeyPrefix = "update:latest:"

type updateCache struct {
	rdb *redis.Client
}

func NewUpdateCache(rdb *redis.Client) service.UpdateCache {
	return &updateCache{rdb: rdb}
}

func (c *updateCache) GetUpdateInfo(ctx context.Context, repository string) (string, error) {
	return c.rdb.Get(ctx, updateCacheKeyPrefix+repository).Result()
}

func (c *updateCache) SetUpdateInfo(ctx context.Context, repository, data string, ttl time.Duration) error {
	return c.rdb.Set(ctx, updateCacheKeyPrefix+repository, data, ttl).Err()
}

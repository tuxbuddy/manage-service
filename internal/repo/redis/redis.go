// Package redis 封装 oekit/redisx 客户端（Close(ctx) 由 bootstrap 托管）。
package redis

import (
	"context"
	"fmt"
	"time"

	"github.com/oekit/logx"
	"github.com/oekit/redisx"
	"github.com/tuxbuddy/manage-service/internal/conf"
)

var client *redisx.Client

// Init 连接并 Ping；失败返回 error（fail-fast）。
func Init(cfg *conf.RedisConfig) error {
	c, err := redisx.NewClientFromAddr(cfg.Addr(), cfg.Password, cfg.DB)
	if err != nil {
		return fmt.Errorf("failed to connect redis: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		_ = c.Close(context.Background())
		return fmt.Errorf("failed to ping redis: %w", err)
	}
	client = c
	logx.Info("redis connected", "addr", cfg.Addr())
	return nil
}

// GetClient 返回 *redisx.Client；未初始化时为 nil。
func GetClient() *redisx.Client {
	return client
}

// Close 关闭连接（bootstrap 已托管；保留给测试）。
func Close(ctx context.Context) error {
	if client != nil {
		err := client.Close(ctx)
		client = nil
		return err
	}
	return nil
}

// --- 常用便捷方法（委托 redisx；原生 go-redis 走 GetClient().Client()）---

func Set(ctx context.Context, key string, value interface{}, expiration time.Duration) error {
	return client.Set(ctx, key, value, expiration).Err()
}

func Get(ctx context.Context, key string) (string, error) {
	return client.Get(ctx, key).Result()
}

func Del(ctx context.Context, keys ...string) error {
	return client.Del(ctx, keys...).Err()
}

func Exists(ctx context.Context, keys ...string) (int64, error) {
	return client.Exists(ctx, keys...).Result()
}

func Expire(ctx context.Context, key string, expiration time.Duration) error {
	return client.Expire(ctx, key, expiration).Err()
}

func TTL(ctx context.Context, key string) (time.Duration, error) {
	return client.Client().TTL(ctx, key).Result()
}

func Incr(ctx context.Context, key string) (int64, error) {
	return client.Incr(ctx, key).Result()
}

func Decr(ctx context.Context, key string) (int64, error) {
	return client.Decr(ctx, key).Result()
}

func HSet(ctx context.Context, key string, values ...interface{}) error {
	return client.HSet(ctx, key, values...).Err()
}

func HGet(ctx context.Context, key, field string) (string, error) {
	return client.HGet(ctx, key, field).Result()
}

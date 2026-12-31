// Package redis 封装 oekit/redisx 客户端与降级熔断（Close(ctx) 由 bootstrap 托管）。
//
// 降级策略（Redis 是加速/共享层，不是强依赖）：
//   - 启动期 Redis 不可达不阻断服务：保留 client（go-redis 会自动重连），记 Warn，
//     业务走 DB 回落；
//   - 所有便捷操作经 oekit/concurrency/breaker 熔断：连续失败（默认 1 次）即开闸，
//     冷却期（5s）内直接快速失败，调用方回落 DB / 本地内存，不再每个请求等超时；
//   - 冷却后半开探活，Redis 恢复自动重新启用缓存。
package redis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/logx"
	"github.com/oekit/redisx"
	goredis "github.com/redis/go-redis/v9"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

var (
	client     *redisx.Client
	opBreaker  = newRedisBreaker()
	errNoRedis = errors.New("redis client not initialized")
)

func newRedisBreaker() breaker.Breaker {
	return breaker.NewBreaker("manage-redis",
		breaker.WithCooldown(5*time.Second),
		breaker.WithProbeTimeout(2*time.Second),
		breaker.WithConsecutiveFailures(1))
}

// Init 创建客户端并 Ping：Ping 失败不返回 error（降级运行，业务回落 DB），
// 仅保留 client 让 go-redis 自动重连 + breaker 冷却后半开探活。
func Init(cfg *conf.RedisConfig) error {
	var (
		c    *redisx.Client
		err  error
		addr string
	)
	if cfg.UseSentinel() {
		addr = strings.Join(cfg.SentinelAddrs, ",") + " master=" + cfg.MasterName
		c, err = redisx.NewClient(&goredis.UniversalOptions{
			Addrs:      cfg.SentinelAddrs,
			MasterName: cfg.MasterName,
			Password:   cfg.Password,
			DB:         cfg.DB,
		})
	} else {
		addr = cfg.Addr()
		c, err = redisx.NewClientFromAddr(cfg.Addr(), cfg.Password, cfg.DB)
	}
	if err != nil {
		return fmt.Errorf("failed to connect redis: %w", err)
	}
	client = c
	opBreaker = newRedisBreaker()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		logx.Warn("redis unavailable; running degraded (DB fallback)",
			"addr", addr, logx.ErrKey, err)
		return nil
	}
	logx.Info("redis connected", "addr", addr)
	return nil
}

// ResetBreakerForTest 重置熔断器（测试隔离：降级用例开闸后恢复 closed）。
func ResetBreakerForTest() {
	opBreaker = newRedisBreaker()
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
		opBreaker = newRedisBreaker()
		return err
	}
	return nil
}

// run 统一走熔断器执行一次 Redis 操作：nil 客户端/熔断开闸快速失败；
// 读命令的 key miss 由 redisx.GetString/HGetString 归一为合法负回复
// （found=false, err=nil），不触发熔断——无需直接依赖 go-redis 的 Nil 哨兵。
func run(ctx context.Context, fn func(*redisx.Client) error) error {
	c := client
	if c == nil {
		return errNoRedis
	}
	if ctx == nil {
		ctx = context.Background()
	}
	promise, err := opBreaker.Allow(ctx)
	if err != nil {
		return err
	}
	err = fn(c)
	if err != nil {
		promise.Fail()
		return err
	}
	promise.Pass()
	return nil
}

// --- 常用便捷方法（委托 redisx；统一经熔断器）---

func Set(ctx context.Context, key string, value interface{}, expiration time.Duration) error {
	return run(ctx, func(c *redisx.Client) error {
		return c.Set(ctx, key, value, expiration).Err()
	})
}

// Get 读取字符串 key：key miss 返回 ("", nil) 且不触发熔断。
// 走 redisx.GetString 的 key miss 归一语义（found=false, err=nil），
// 业务层无需直接依赖 go-redis 判 redis.Nil。
func Get(ctx context.Context, key string) (string, error) {
	var out string
	err := run(ctx, func(c *redisx.Client) error {
		v, _, err := c.GetString(ctx, key)
		if err != nil {
			return err
		}
		out = v
		return nil
	})
	return out, err
}

func Del(ctx context.Context, keys ...string) error {
	return run(ctx, func(c *redisx.Client) error {
		return c.Del(ctx, keys...).Err()
	})
}

func Exists(ctx context.Context, keys ...string) (int64, error) {
	var n int64
	err := run(ctx, func(c *redisx.Client) error {
		v, err := c.Exists(ctx, keys...).Result()
		if err != nil {
			return err
		}
		n = v
		return nil
	})
	return n, err
}

func Expire(ctx context.Context, key string, expiration time.Duration) error {
	return run(ctx, func(c *redisx.Client) error {
		return c.Expire(ctx, key, expiration).Err()
	})
}

func SetNX(ctx context.Context, key, value string, expiration time.Duration) (bool, error) {
	var ok bool
	err := run(ctx, func(c *redisx.Client) error {
		v, err := c.SetNX(ctx, key, value, expiration).Result()
		if err != nil {
			return err
		}
		ok = v
		return nil
	})
	return ok, err
}

func TTL(ctx context.Context, key string) (time.Duration, error) {
	var d time.Duration
	err := run(ctx, func(c *redisx.Client) error {
		v, err := c.Client().TTL(ctx, key).Result()
		if err != nil {
			return err
		}
		d = v
		return nil
	})
	return d, err
}

func Incr(ctx context.Context, key string) (int64, error) {
	var n int64
	err := run(ctx, func(c *redisx.Client) error {
		v, err := c.Incr(ctx, key).Result()
		if err != nil {
			return err
		}
		n = v
		return nil
	})
	return n, err
}

func Decr(ctx context.Context, key string) (int64, error) {
	var n int64
	err := run(ctx, func(c *redisx.Client) error {
		v, err := c.Decr(ctx, key).Result()
		if err != nil {
			return err
		}
		n = v
		return nil
	})
	return n, err
}

func SAdd(ctx context.Context, key string, members ...interface{}) error {
	return run(ctx, func(c *redisx.Client) error {
		return c.SAdd(ctx, key, members...).Err()
	})
}

func SMembers(ctx context.Context, key string) ([]string, error) {
	var out []string
	err := run(ctx, func(c *redisx.Client) error {
		v, err := c.SMembers(ctx, key).Result()
		if err != nil {
			return err
		}
		out = v
		return nil
	})
	return out, err
}

func HSet(ctx context.Context, key string, values ...interface{}) error {
	return run(ctx, func(c *redisx.Client) error {
		return c.HSet(ctx, key, values...).Err()
	})
}

// HGet 读取 hash 字段：字段不存在返回 ("", nil)，语义同 Get。
func HGet(ctx context.Context, key, field string) (string, error) {
	var out string
	err := run(ctx, func(c *redisx.Client) error {
		v, _, err := c.HGetString(ctx, key, field)
		if err != nil {
			return err
		}
		out = v
		return nil
	})
	return out, err
}

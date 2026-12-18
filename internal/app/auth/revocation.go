// revocation.go JWT 吊销存储（issue #32）。
//
// 形态：进程内内存为权威底座（单副本 / 未配 Redis 零依赖；会话本身已存
// 数据库 user_sessions 共享，可跨副本即时吊销），Redis 可用时写穿共享——
// 多副本部署下登出/改密/禁用的 JWT 吊销动作对所有副本即时可见。
//
//   - 黑名单键 auth:jwt:revoked:<jti>：TTL = 令牌剩余有效期（SETNX EX，
//     已存在的吊销不被后来者覆盖缩短）；键到期自动释放（此时令牌本身也
//     已过期，无观测差异）。
//   - 用户索引 auth:jwt:jtis:<uid>：登录签发时 SADD，供「改密/禁用/角色
//     变更」批量吊销枚举该用户名下全部 jti。
//   - Redis 故障 fail-open：校验路径短超时（redisCheckTimeout）后放行，
//     单副本内存仍权威——把 Redis 抖动变成全面认证中断的代价更高；故障
//     窗口内吊销语义退化为「仅执行吊销的副本本地生效」。
package auth

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oekit/logx"

	"github.com/tuxbuddy/manage-service/internal/repo/redis"
)

const (
	// redisRevokedPrefix 黑名单键前缀：jti → 吊销标记（EX = 剩余有效期）。
	redisRevokedPrefix = "auth:jwt:revoked:"
	// redisUserJtisPrefix 用户 jti 索引键前缀：uid → 该用户名下 jti 集合。
	redisUserJtisPrefix = "auth:jwt:jtis:"

	// redisCheckTimeout 校验路径的 Redis 短超时：Redis 卡死时认证路径
	// 最多多等这么久，随后 fail-open 放行。
	redisCheckTimeout = 200 * time.Millisecond
	// redisOpTimeout 写路径（登记/登出/批量吊销）的超时；写失败只影响
	// 多副本共享，本副本内存已生效。
	redisOpTimeout = 500 * time.Millisecond
	// revocationSweepEvery 每 N 次 register 顺带清扫一次过期条目。
	revocationSweepEvery = 256
	// redisWarnInterval Redis 故障告警节流（每分钟至多一条）。
	redisWarnInterval = time.Minute
)

// newJTI 生成令牌唯一标识（UUID v4 形态，128 位随机）。crypto/rand 在
// 现代 Go 上不返回错误；不引入第三方 uuid 依赖。
func newJTI() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 理论不可达：退化为时间戳派生值，仍保证进程内唯一（非密码学用途）。
		now := uint64(time.Now().UnixNano())
		for i := range b {
			b[i] = byte(now >> (uint(i%8) * 8))
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// revocationStore 吊销存储：内存 map + Redis 写穿（见包头注释）。
type revocationStore struct {
	mu sync.Mutex
	// revoked jti → 黑名单过期时刻（= 该令牌自身过期时刻）。
	revoked map[string]time.Time
	// userJtis uid → (jti → 令牌过期时刻)：登录签发时登记，批量吊销枚举用。
	userJtis map[uint64]map[string]time.Time
	// registered register 计数，按节奏顺带清扫过期条目。
	registered int
	// lastRedisWarn Redis 故障告警节流时钟。
	lastRedisWarn atomic.Int64
}

func newRevocationStore() *revocationStore {
	return &revocationStore{
		revoked:  make(map[string]time.Time),
		userJtis: make(map[uint64]map[string]time.Time),
	}
}

func revokedKey(jti string) string  { return redisRevokedPrefix + jti }
func userJtisKey(uid uint64) string { return fmt.Sprintf("%s%d", redisUserJtisPrefix, uid) }

// register 登录签发时登记用户 jti 索引（内存 + Redis 尽力而为）。
// 只有登录签发的持久令牌入索引；cookie 逐请求现签的令牌客户端不持有、
// 无需联动吊销，不登记。
func (st *revocationStore) register(ctx context.Context, jti string, uid uint64, expiresAt time.Time) {
	if jti == "" || uid == 0 {
		return
	}
	now := time.Now()
	st.mu.Lock()
	if st.userJtis[uid] == nil {
		st.userJtis[uid] = make(map[string]time.Time)
	}
	st.userJtis[uid][jti] = expiresAt
	st.registered++
	if st.registered%revocationSweepEvery == 0 {
		st.sweepLocked(now)
	}
	st.mu.Unlock()

	if remaining := time.Until(expiresAt); remaining > 0 {
		st.redisWrite(ctx, func(rctx context.Context) {
			key := userJtisKey(uid)
			// SADD + 刷新集合 TTL（取该令牌剩余有效期；集合比单枚 token 活得
			// 久无害——批量吊销枚举到已过期 jti 也只是空操作）。
			_ = redis.GetClient().SAdd(rctx, key, jti).Err()
			_ = redis.GetClient().Expire(rctx, key, remaining).Err()
		})
	}
}

// revoke 吊销单枚令牌：内存立即生效，Redis SETNX EX（剩余有效期）共享。
func (st *revocationStore) revoke(ctx context.Context, jti string, uid uint64, expiresAt time.Time) {
	if jti == "" {
		return
	}
	now := time.Now()
	if !expiresAt.After(now) {
		return // 令牌已过期，无需吊销
	}
	st.mu.Lock()
	if prev, ok := st.revoked[jti]; !ok || expiresAt.After(prev) {
		st.revoked[jti] = expiresAt
	}
	if uid != 0 {
		if idx := st.userJtis[uid]; idx != nil {
			delete(idx, jti) // 已吊销，索引不再需要
		}
	}
	st.mu.Unlock()

	st.redisWrite(ctx, func(rctx context.Context) {
		// SETNX EX：先到的吊销生效，不被后来的（剩余有效期只会更短）覆盖。
		_ = redis.GetClient().SetNX(rctx, revokedKey(jti), "1", time.Until(expiresAt)).Err()
	})
}

// revokeUser 批量吊销某用户名下全部在册令牌，返回吊销数量。
// Redis 侧枚举用户集合逐枚 SETNX（EX = maxTTL——集合成员的逐枚剩余有效期
// 不可得，按满 TTL 吊销：多吊的窗口内该 jti 对应令牌本就已过期，无观测差异）。
func (st *revocationStore) revokeUser(ctx context.Context, uid uint64, maxTTL time.Duration) int {
	if uid == 0 {
		return 0
	}
	now := time.Now()
	revoked := make(map[string]struct{})

	st.mu.Lock()
	for jti, expiresAt := range st.userJtis[uid] {
		if !expiresAt.After(now) {
			continue
		}
		if prev, ok := st.revoked[jti]; !ok || expiresAt.After(prev) {
			st.revoked[jti] = expiresAt
		}
		revoked[jti] = struct{}{}
	}
	delete(st.userJtis, uid)
	st.mu.Unlock()

	st.redisWrite(ctx, func(rctx context.Context) {
		key := userJtisKey(uid)
		members, err := redis.GetClient().SMembers(rctx, key).Result()
		if err != nil {
			st.warnRedis("load user token index", err)
			return
		}
		for _, jti := range members {
			if _, done := revoked[jti]; done {
				continue
			}
			_ = redis.GetClient().SetNX(rctx, revokedKey(jti), "1", maxTTL).Err()
			revoked[jti] = struct{}{}
		}
		_ = redis.GetClient().Del(rctx, key).Err()
	})
	return len(revoked)
}

// isRevoked 判定 jti 是否已吊销：先查本副本内存（登出/改密在本副本立即
// 生效），未命中再查 Redis（其它副本的吊销动作）。Redis 不可用时 fail-open
// （见包头注释）。
func (st *revocationStore) isRevoked(ctx context.Context, jti string) bool {
	if jti == "" {
		return false
	}
	now := time.Now()
	st.mu.Lock()
	expiresAt, ok := st.revoked[jti]
	if ok {
		if now.Before(expiresAt) {
			st.mu.Unlock()
			return true
		}
		delete(st.revoked, jti) // 已过期：顺带回收
	}
	st.mu.Unlock()

	if redis.GetClient() == nil {
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, redisCheckTimeout)
	defer cancel()
	n, err := redis.GetClient().Exists(rctx, revokedKey(jti)).Result()
	if err != nil {
		st.warnRedis("check revoked token", err)
		return false // fail-open
	}
	return n > 0
}

// sweepLocked 清扫过期黑名单与索引条目（持锁调用）。
func (st *revocationStore) sweepLocked(now time.Time) {
	for jti, expiresAt := range st.revoked {
		if !now.Before(expiresAt) {
			delete(st.revoked, jti)
		}
	}
	for uid, idx := range st.userJtis {
		for jti, expiresAt := range idx {
			if !now.Before(expiresAt) {
				delete(idx, jti)
			}
		}
		if len(idx) == 0 {
			delete(st.userJtis, uid)
		}
	}
}

// redisWrite 在 Redis 可用时同步执行写操作（短超时），不可用即跳过。
func (st *revocationStore) redisWrite(ctx context.Context, fn func(rctx context.Context)) {
	if redis.GetClient() == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rctx, cancel := context.WithTimeout(ctx, redisOpTimeout)
	defer cancel()
	fn(rctx)
}

// warnRedis 节流告警：Redis 故障期间每分钟至多一条，避免刷屏。
func (st *revocationStore) warnRedis(op string, err error) {
	now := time.Now().UnixNano()
	last := st.lastRedisWarn.Load()
	if now-last < int64(redisWarnInterval) || !st.lastRedisWarn.CompareAndSwap(last, now) {
		return
	}
	logx.Warn("redis unavailable; token revocation degraded to in-memory only",
		"op", op, "err", err)
}

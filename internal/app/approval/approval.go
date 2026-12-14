// Package approval 实现高危动作的一次性审批凭证（manage-service#48）：
//
//   - 签发 Grant：绑定 (action, target=project/agent/template, 执行参数哈希,
//     过期时刻)，返回一次性随机 token（库内只存 SHA-256 哈希）；
//   - 消费 Consume：校验绑定 → 单行 UPDATE 原子占位（并发至多一个赢家）。
//     重放（已消费）/换参数（哈希不符）/过期/换目标一律结构化拒绝；
//   - 补偿 Refund：任务创建失败时撤销消费（fail closed：补偿失败则凭证
//     保持已消费，宁可重签也不放任重复执行）；
//   - 覆盖率度量：granted/consumed/rejected/expired 计数 + 高危动作
//     approval_coverage_ratio 仪表（判据 3「可出报告」，Prometheus 抓取面）。
//
// 凭证与执行参数的绑定是本包存在的理由（capability-contract：审批载体
// 不再是布尔位——「批的是什么参数」由哈希固化，重放/篡改风险闭合）。
package approval

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"github.com/prometheus/client_golang/prometheus"

	ekitmetrics "github.com/oekit/metrics"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 动作枚举（凭证 Action 绑定；低基数 label）。
const (
	// ActionDiagnosisCreate 远程内核诊断任务创建。
	ActionDiagnosisCreate = "diagnosis.create"
)

// 拒绝原因（稳定枚举：rejected 计数 label 与回执文案共用，低基数）。
const (
	ReasonNotFound       = "not_found"       // token 不存在
	ReasonExpired        = "expired"         // 已过期
	ReasonConsumed       = "consumed"        // 已被消费（重放）
	ReasonParamsMismatch = "params_mismatch" // 执行参数哈希不符（判据 1）
	ReasonTargetMismatch = "target_mismatch" // 项目/节点/模板不符
	ReasonActionMismatch = "action_mismatch" // 动作不符
	ReasonMissing        = "missing"         // 高危执行未携带凭证
)

// DefaultTTL 凭证缺省有效期：审批与执行之间的窗口要短——够 UI/自动化
// 走完两步，短到不足以让「批过的参数」被搁置遗忘后误用。
const DefaultTTL = 10 * time.Minute

// tokenBytes 凭证随机串长度（256 bit，猜测空间足够大）。
const tokenBytes = 32

// RejectedError 结构化拒绝：Reason 是稳定原因码，Message 可直接进回执。
type RejectedError struct {
	Reason string
	Detail string
}

func (e *RejectedError) Error() string {
	if e.Detail == "" {
		return "approval rejected: " + e.Reason
	}
	return fmt.Sprintf("approval rejected: %s: %s", e.Reason, e.Detail)
}

// IsRejected 判定是否结构化拒绝（区分数据库错误）。
func IsRejected(err error) bool {
	var rejected *RejectedError
	return errors.As(err, &rejected)
}

// ---------------------------------------------------------------------------
// 执行参数哈希（凭证 ↔ 参数绑定）
// ---------------------------------------------------------------------------

// ParamsHash 计算执行参数哈希：canonical({"duration_sec":N,"params":{...}})
// → SHA-256 hex。
//
// 规范化消除表述差异：JSON 对象重排键序（encoding/json 对 map 按键排序）、
// 数字归一、空白归一——「同一批参数」得到同一哈希；任一取值变化（含
// duration_sec）哈希即变。params 缺省/空按 {}（与创建路径
// 「空参数补 {}」同口径）。非法 JSON 返回错误（调用方已做形态校验，此处
// 是二次防线）。
func ParamsHash(durationSec int, params json.RawMessage) (string, error) {
	parsed := map[string]any{}
	trimmed := bytes.TrimSpace(params)
	if len(trimmed) > 0 {
		if err := json.Unmarshal(trimmed, &parsed); err != nil {
			return "", fmt.Errorf("params must be a JSON object: %w", err)
		}
	}
	canonical, err := json.Marshal(map[string]any{
		"duration_sec": durationSec,
		"params":       parsed,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

func trimSpace(raw json.RawMessage) []byte {
	// bytes.TrimSpace 的内联版（避免为一处调用引入 bytes 包语义争议）。
	out := raw
	for len(out) > 0 {
		c := out[0]
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			break
		}
		out = out[1:]
	}
	for len(out) > 0 {
		c := out[len(out)-1]
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			break
		}
		out = out[:len(out)-1]
	}
	return out
}

// ---------------------------------------------------------------------------
// 签发 / 消费 / 补偿
// ---------------------------------------------------------------------------

// GrantInput 签发入参（调用方已完成模板白名单 / 角色 / 目标 / 高危超管
// 校验——本包只负责绑定与落库）。
type GrantInput struct {
	Action        string
	ProjectID     uint64
	AgentID       uint64
	Template      string
	DurationSec   int
	Params        json.RawMessage
	RiskLevel     string
	GrantedByID   uint64
	GrantedByName string
	// TTL 0 = DefaultTTL。
	TTL time.Duration
}

// Credential 是签发结果：Token 原文只在此返回一次（库内仅存哈希）。
type Credential struct {
	Token      string    `json:"token"`
	Action     string    `json:"action"`
	ParamsHash string    `json:"params_hash"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// Grant 签发一次性审批凭证：生成随机 token → 存哈希与绑定 → 返回原文。
func Grant(ctx context.Context, in GrantInput) (*Credential, error) {
	if in.Action == "" {
		return nil, errors.New("approval grant requires action")
	}
	ttl := in.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	paramsHash, err := ParamsHash(in.DurationSec, in.Params)
	if err != nil {
		return nil, err
	}
	raw := make([]byte, tokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("generate approval token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	now := time.Now().UTC()
	cred := &model.ApprovalCredential{
		TokenHash:     hex.EncodeToString(sum[:]),
		Action:        in.Action,
		ProjectID:     in.ProjectID,
		AgentID:       in.AgentID,
		Template:      in.Template,
		ParamsHash:    paramsHash,
		RiskLevel:     in.RiskLevel,
		GrantedByID:   in.GrantedByID,
		GrantedByName: in.GrantedByName,
		ExpiresAt:     now.Add(ttl),
		CreatedAt:     now,
	}
	if err := dao.NewApprovalRepository().Create(ctx, cred); err != nil {
		return nil, fmt.Errorf("store approval credential: %w", err)
	}
	GrantedCounter(in.Action)
	return &Credential{
		Token: token, Action: in.Action, ParamsHash: paramsHash,
		ExpiresAt: cred.ExpiresAt,
	}, nil
}

// ConsumeInput 消费入参：凭证原文 + 执行时的绑定字段（执行请求自带）。
type ConsumeInput struct {
	Token       string
	Action      string
	ProjectID   uint64
	AgentID     uint64
	Template    string
	DurationSec int
	Params      json.RawMessage
}

// Consume 校验并原子消费：绑定不符/过期/重放 → *RejectedError；成功返回
// 凭证行（供回链任务 ID）。校验顺序：形态 → 存在 → 绑定 → 过期 → 原子占位。
func Consume(ctx context.Context, in ConsumeInput) (*model.ApprovalCredential, error) {
	reject := func(reason, detail string) (*model.ApprovalCredential, error) {
		RejectedCounter(in.Action, reason)
		return nil, &RejectedError{Reason: reason, Detail: detail}
	}
	token := strings.TrimSpace(in.Token)
	if token == "" {
		return reject(ReasonMissing, "approval credential is required")
	}
	sum := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(sum[:])
	repo := dao.NewApprovalRepository()
	cred, err := repo.GetByTokenHash(ctx, tokenHash)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return reject(ReasonNotFound, "unknown approval credential")
		}
		return nil, fmt.Errorf("load approval credential: %w", err)
	}
	if cred.Action != in.Action {
		return reject(ReasonActionMismatch,
			fmt.Sprintf("credential action %q != %q", cred.Action, in.Action))
	}
	if cred.ProjectID != in.ProjectID || cred.AgentID != in.AgentID ||
		cred.Template != in.Template {
		return reject(ReasonTargetMismatch, "credential target differs from request")
	}
	paramsHash, err := ParamsHash(in.DurationSec, in.Params)
	if err != nil {
		return reject(ReasonParamsMismatch, err.Error())
	}
	if paramsHash != cred.ParamsHash {
		return reject(ReasonParamsMismatch,
			"execution params differ from the approved params hash")
	}
	now := time.Now().UTC()
	// 原子占位：单行 UPDATE ... WHERE consumed_at IS NULL，重放/并发
	// 竞争同一凭证时至多一个赢家（判据 2）。
	affected, err := repo.Consume(ctx, tokenHash, now)
	if err != nil {
		return nil, fmt.Errorf("consume approval credential: %w", err)
	}
	if affected == 0 {
		// 区分「已消费」与「已过期」给出可诊断原因（再次读取行）。
		fresh, ferr := repo.GetByTokenHash(ctx, tokenHash)
		if ferr != nil {
			if errors.Is(ferr, gorm.ErrRecordNotFound) {
				return reject(ReasonNotFound, "unknown approval credential")
			}
			return nil, fmt.Errorf("reload approval credential: %w", ferr)
		}
		if fresh.ConsumedAt != nil {
			return reject(ReasonConsumed, "approval credential already used")
		}
		return reject(ReasonExpired, "approval credential expired at "+
			fresh.ExpiresAt.Format(time.RFC3339))
	}
	ConsumedCounter(in.Action)
	return cred, nil
}

// BindTask 消费成功且任务已创建：回链任务 ID。
func BindTask(ctx context.Context, cred *model.ApprovalCredential, taskID uint64) error {
	return dao.NewApprovalRepository().BindTask(ctx, cred.ID, taskID)
}

// Refund 任务创建失败的补偿：撤销消费（尽力而为，失败即保持已消费）。
func Refund(ctx context.Context, cred *model.ApprovalCredential) error {
	return dao.NewApprovalRepository().Refund(ctx, cred.ID)
}

// ---------------------------------------------------------------------------
// 审批覆盖率度量（判据 3）
// ---------------------------------------------------------------------------

var (
	// GrantedCounter 凭证签发数。
	grantedCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "approval_credential_granted_total",
		Help: "一次性审批凭证签发数（按 action）",
	}, []string{"action"})
	// consumedCounter 凭证成功消费数（= 经凭证执行的高危动作）。
	consumedCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "approval_credential_consumed_total",
		Help: "一次性审批凭证成功消费数（按 action）",
	}, []string{"action"})
	// rejectedCounter 凭证拒绝数（reason ∈ not_found/expired/consumed/
	// params_mismatch/target_mismatch/action_mismatch/missing/invalid_token）。
	rejectedCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "approval_credential_rejected_total",
		Help: "一次性审批凭证拒绝数（按 action、稳定 reason 码）",
	}, []string{"action", "reason"})
	// expiredCounter 命中过期凭证的消费尝试数（惰性判定，无需后台清扫）。
	expiredCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "approval_credential_expired_total",
		Help: "过期一次性审批凭证被出示的次数（按 action）",
	}, []string{"action"})
	// coverageGauge 高危动作审批覆盖率：经一次性凭证执行的高危动作 /
	// 全部已执行高危动作（门槛 100%）。
	coverageGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "approval_coverage_ratio",
		Help: "高危动作审批覆盖率：经一次性凭证（绑定 params 哈希）执行的占比（门槛 100%）",
	}, []string{"action", "risk"})
)

var registerOnce sync.Once

func registerMetrics() {
	registerOnce.Do(func() {
		ekitmetrics.Registry.MustRegister(grantedCounter, consumedCounter,
			rejectedCounter, expiredCounter, coverageGauge)
	})
}

// 度量写入的原子分母/分子（覆盖率 = covered/total，惰性推进）。
var (
	coverageTotal   atomic.Uint64
	coverageCovered atomic.Uint64
)

// GrantedCounter 记录一次签发。
func GrantedCounter(action string) {
	registerMetrics()
	grantedCounter.WithLabelValues(action).Inc()
}

// ConsumedCounter 记录一次成功消费。
func ConsumedCounter(action string) {
	registerMetrics()
	consumedCounter.WithLabelValues(action).Inc()
}

// RejectedCounter 记录一次结构化拒绝（reason 低基数稳定码）。
func RejectedCounter(action, reason string) {
	registerMetrics()
	rejectedCounter.WithLabelValues(action, reason).Inc()
	if reason == ReasonExpired {
		expiredCounter.WithLabelValues(action).Inc()
	}
}

// RecordCoverage 记录一次高危动作执行并推进覆盖率仪表：
// covered=true 表示该次执行经一次性凭证授权。
func RecordCoverage(action string, covered bool) {
	registerMetrics()
	total := coverageTotal.Add(1)
	if covered {
		coverageCovered.Add(1)
	}
	coveredCount := coverageCovered.Load()
	coverageGauge.WithLabelValues(action, model.DiagnosisRiskHigh).
		Set(float64(coveredCount) / float64(total))
}

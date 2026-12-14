package approval

// approval_test.go 一次性审批凭证测试（manage-service#48）：
//   - ParamsHash 规范化（同参同哈希 / 异参异哈希——判据 1 的绑定基础）；
//   - Grant → Consume 生命周期：正常消费、重放拒绝（判据 2）、换参数
//     拒绝（判据 1）、换目标/换动作拒绝、过期拒绝；
//   - 覆盖率度量（判据 3）：granted/consumed/rejected/expired 计数与
//     approval_coverage_ratio 仪表可读（Prometheus 抓取面同源）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// setup 每用例独立内存库。
func setup(t *testing.T) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

func TestParamsHashCanonical(t *testing.T) {
	hashOf := func(duration int, params string) string {
		t.Helper()
		got, err := ParamsHash(duration, json.RawMessage(params))
		if err != nil {
			t.Fatalf("hash(%d, %q): %v", duration, params, err)
		}
		return got
	}
	// 等价类：同一批执行参数的不同表述 → 同一哈希。
	equivalent := [][]string{
		{`{"pid":123}`, ` {"pid": 123} `, `{"pid":123}`},
		{`{"a":1,"b":2}`, `{"b":2,"a":1}`, `{ "b" : 2 , "a" : 1 }`},
		{"", "{}"},
	}
	seen := map[string]string{}
	for _, group := range equivalent {
		first := ""
		for _, variant := range group {
			got := hashOf(60, variant)
			if first == "" {
				first = got
			} else if got != first {
				t.Fatalf("同参不同哈希: %q vs %q (params=%q)", got, first, variant)
			}
			if prev, ok := seen[got]; ok && prev != group[0] {
				t.Fatalf("不同参数组撞哈希: %q ( %q vs %q )", got, prev, group[0])
			}
			seen[got] = group[0]
		}
	}
	// 异参异哈希（判据 1 的绑定基础）：值变 / 时长变 / 键集变。
	base := hashOf(60, `{"pid":123}`)
	for _, other := range []struct {
		duration int
		params   string
	}{
		{60, `{"pid":124}`},
		{120, `{"pid":123}`},
		{60, `{"pid":123,"cgroup":"/a"}`},
		{60, `{}`},
	} {
		if hashOf(other.duration, other.params) == base {
			t.Fatalf("异参同哈希: duration=%d params=%q", other.duration, other.params)
		}
	}
	// 非法 JSON 拒绝（二次防线）。
	if _, err := ParamsHash(60, json.RawMessage(`[1,2]`)); err == nil {
		t.Fatal("数组参数应被拒绝")
	}
}

// grantFor 测试辅助：签发一张绑定给定参数的凭证。
func grantFor(t *testing.T, params string, duration int, ttl time.Duration,
) *Credential {
	t.Helper()
	cred, err := Grant(context.Background(), GrantInput{
		Action: ActionDiagnosisCreate, ProjectID: 1, AgentID: 7,
		Template: model.DiagnosisTemplateNetPath, DurationSec: duration,
		Params: json.RawMessage(params), RiskLevel: model.DiagnosisRiskHigh,
		GrantedByID: 42, GrantedByName: "root", TTL: ttl,
	})
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	return cred
}

// consumeFor 测试辅助：以给定参数消费。
func consumeFor(t *testing.T, token, params string, duration int,
) error {
	t.Helper()
	_, err := Consume(context.Background(), ConsumeInput{
		Token: token, Action: ActionDiagnosisCreate,
		ProjectID: 1, AgentID: 7,
		Template: model.DiagnosisTemplateNetPath, DurationSec: duration,
		Params: json.RawMessage(params),
	})
	return err
}

func TestGrantConsumeLifecycle(t *testing.T) {
	setup(t)

	cred := grantFor(t, `{"iface":"eth0"}`, 60, 0)
	if cred.Token == "" || len(cred.ParamsHash) != 64 {
		t.Fatalf("credential = %+v", cred)
	}

	// 正常消费：同参数 → 成功，返回绑定信息。
	rec, err := Consume(context.Background(), ConsumeInput{
		Token: cred.Token, Action: ActionDiagnosisCreate,
		ProjectID: 1, AgentID: 7, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{"iface":"eth0"}`),
	})
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if rec.GrantedByID != 42 {
		t.Fatalf("record = %+v（审批人应回链签发人）", rec)
	}
	// 落库行已置 consumed_at（原子占位生效）。
	sum := sha256.Sum256([]byte(cred.Token))
	stored, err := dao.NewApprovalRepository().GetByTokenHash(ctxBackground(),
		hex.EncodeToString(sum[:]))
	if err != nil || stored.ConsumedAt == nil {
		t.Fatalf("stored consumed_at = %+v err=%v", stored, err)
	}

	// 判据 2：同一凭证二次使用被拒（reason=consumed）。
	err = consumeFor(t, cred.Token, `{"iface":"eth0"}`, 60)
	assertRejected(t, err, ReasonConsumed)

	// 判据 1：换参数的凭证被拒（reason=params_mismatch），且不产生消费。
	cred2 := grantFor(t, `{"iface":"eth0"}`, 60, 0)
	err = consumeFor(t, cred2.Token, `{"iface":"eth1"}`, 60)
	assertRejected(t, err, ReasonParamsMismatch)
	// 换时长同样是换执行参数。
	err = consumeFor(t, cred2.Token, `{"iface":"eth0"}`, 120)
	assertRejected(t, err, ReasonParamsMismatch)
	// 拒绝不烧凭证：原参数仍可消费一次。
	if _, err := Consume(context.Background(), ConsumeInput{
		Token: cred2.Token, Action: ActionDiagnosisCreate,
		ProjectID: 1, AgentID: 7, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{"iface":"eth0"}`),
	}); err != nil {
		t.Fatalf("参数校验拒绝不应消费凭证: %v", err)
	}

	// 换目标（节点）/ 换动作 → 拒绝。
	cred3 := grantFor(t, `{}`, 60, 0)
	_, err = Consume(context.Background(), ConsumeInput{
		Token: cred3.Token, Action: ActionDiagnosisCreate,
		ProjectID: 1, AgentID: 8, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{}`),
	})
	assertRejected(t, err, ReasonTargetMismatch)
	_, err = Consume(context.Background(), ConsumeInput{
		Token: cred3.Token, Action: "ops.create",
		ProjectID: 1, AgentID: 7, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{}`),
	})
	assertRejected(t, err, ReasonActionMismatch)

	// 未知 token / 空 token。
	_, err = Consume(context.Background(), ConsumeInput{
		Token: "no-such-token", Action: ActionDiagnosisCreate,
		ProjectID: 1, AgentID: 7, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{}`),
	})
	assertRejected(t, err, ReasonNotFound)
	_, err = Consume(context.Background(), ConsumeInput{
		Token: "  ", Action: ActionDiagnosisCreate,
		ProjectID: 1, AgentID: 7, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{}`),
	})
	assertRejected(t, err, ReasonMissing)
}

func TestConsumeExpired(t *testing.T) {
	setup(t)
	cred := grantFor(t, `{}`, 60, time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	err := consumeFor(t, cred.Token, `{}`, 60)
	assertRejected(t, err, ReasonExpired)
	// 过期计数同步推进（判据 3 的 expired 分量）。
	if got := testutil.ToFloat64(expiredCounter.WithLabelValues(ActionDiagnosisCreate)); got < 1 {
		t.Fatalf("expired counter = %v, want >= 1", got)
	}
}

func TestRefundRestoresCredential(t *testing.T) {
	setup(t)
	cred := grantFor(t, `{}`, 60, 0)
	rec, err := Consume(context.Background(), ConsumeInput{
		Token: cred.Token, Action: ActionDiagnosisCreate,
		ProjectID: 1, AgentID: 7, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	// 任务创建失败 → 补偿退款 → 凭证恢复可用（一次）。
	if err := Refund(context.Background(), rec); err != nil {
		t.Fatalf("refund: %v", err)
	}
	if _, err := Consume(context.Background(), ConsumeInput{
		Token: cred.Token, Action: ActionDiagnosisCreate,
		ProjectID: 1, AgentID: 7, Template: model.DiagnosisTemplateNetPath,
		DurationSec: 60, Params: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("退款后应可再消费: %v", err)
	}
	// 但仍然只是一次性的。
	assertRejected(t, consumeFor(t, cred.Token, `{}`, 60), ReasonConsumed)
}

func TestCoverageMetrics(t *testing.T) {
	setup(t)
	// 判据 3：granted/consumed/rejected 与覆盖率仪表可出报告。
	beforeGranted := testutil.ToFloat64(grantedCounter.WithLabelValues(ActionDiagnosisCreate))
	beforeConsumed := testutil.ToFloat64(consumedCounter.WithLabelValues(ActionDiagnosisCreate))
	beforeRejected := testutil.ToFloat64(rejectedCounter.WithLabelValues(ActionDiagnosisCreate, ReasonParamsMismatch))

	cred := grantFor(t, `{"pid":1}`, 60, 0)
	if got := testutil.ToFloat64(grantedCounter.WithLabelValues(ActionDiagnosisCreate)); got != beforeGranted+1 {
		t.Fatalf("granted = %v, want %v", got, beforeGranted+1)
	}
	// 换参数拒绝 → rejected 计数 +1。
	if err := consumeFor(t, cred.Token, `{"pid":2}`, 60); !IsRejected(err) {
		t.Fatalf("expected rejection, got %v", err)
	}
	if got := testutil.ToFloat64(rejectedCounter.WithLabelValues(ActionDiagnosisCreate, ReasonParamsMismatch)); got != beforeRejected+1 {
		t.Fatalf("rejected(params_mismatch) = %v, want %v", got, beforeRejected+1)
	}
	// 原参数消费 → consumed 计数 +1。
	if err := consumeFor(t, cred.Token, `{"pid":1}`, 60); err != nil {
		t.Fatalf("consume: %v", err)
	}
	if got := testutil.ToFloat64(consumedCounter.WithLabelValues(ActionDiagnosisCreate)); got != beforeConsumed+1 {
		t.Fatalf("consumed = %v, want %v", got, beforeConsumed+1)
	}
	// 覆盖率仪表：两次高危执行（一覆盖一未覆盖语义由调用方判定），
	// RecordCoverage 推进分子/分母。
	RecordCoverage(ActionDiagnosisCreate, true)
	RecordCoverage(ActionDiagnosisCreate, true)
	gauge := coverageGauge.WithLabelValues(ActionDiagnosisCreate, model.DiagnosisRiskHigh)
	if got := testutil.ToFloat64(gauge); got != 1 {
		t.Fatalf("coverage ratio = %v, want 1（门槛 100%%）", got)
	}
}

func assertRejected(t *testing.T, err error, reason string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expect rejection reason=%s, got nil", reason)
	}
	var rejected *RejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("expect *RejectedError, got %T: %v", err, err)
	}
	if rejected.Reason != reason {
		t.Fatalf("reason = %q, want %q (err=%v)", rejected.Reason, reason, err)
	}
	if !strings.Contains(err.Error(), reason) {
		t.Fatalf("error text %q missing reason %q", err.Error(), reason)
	}
}

// ctxBackground 测试内的默认上下文。
func ctxBackground() context.Context { return context.Background() }

// csv_guard_test.go issue #72 期望 3：源头校验——agent 注册与资产导入的
// hostname / maintainer 拒绝公式风险首字符（与导出侧 csvx 中和同判据）。
package agent

import (
	"context"
	"testing"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// TestRegisterRejectsFormulaHostname 注册面：hostname 以 = 开头直接 400，
// 脏数据进不了库（issue #72 期望 3）。
func TestRegisterRejectsFormulaHostname(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	in := sampleInput()
	in.Hostname = "=cmd|' /C calc'!A0"
	_, err := svc.Register(ctx, in)
	if err == nil {
		t.Fatal("register with formula hostname must fail")
	}
	assertBizError(t, err, apperrors.CodeBadRequest)
}

// TestManualInputRejectsFormulaFields 批量导入 / 资产更新同口径。
func TestManualInputRejectsFormulaFields(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ManualInput)
	}{
		{"hostname", func(in *ManualInput) { in.Hostname = "=1+1" }},
		{"maintainer", func(in *ManualInput) { in.Maintainer = "+cmd|' /C calc'" }},
		{"maintainer_bak", func(in *ManualInput) { in.MaintainerBak = "@SUM(A1)" }},
		{"whitespace+formula", func(in *ManualInput) { in.Hostname = " =1+1" }},
	}
	base := ManualInput{
		Hostname: "node-a", IP: "10.0.0.11", MAC: "AA:BB:CC:DD:EE:01",
		ServerSubType: "physical",
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := base
			c.mutate(&in)
			if err := validateManualInput(in); err == nil {
				t.Fatalf("validateManualInput(%+v) must reject formula prefix", in)
			}
		})
	}
	// 干净输入放行。
	if err := validateManualInput(base); err != nil {
		t.Fatalf("clean input rejected: %v", err)
	}

	// 资产更新（指针字段）同判据。
	host := "=evil"
	if err := validateAssetUpdate(AssetUpdate{Hostname: &host}); err == nil {
		t.Fatal("validateAssetUpdate must reject formula hostname")
	}
	clean := "node-a"
	if err := validateAssetUpdate(AssetUpdate{Hostname: &clean}); err != nil {
		t.Fatalf("clean asset update rejected: %v", err)
	}
}

package parity

import (
	"context"
	"math"

	"github.com/cloudwego/hertz/pkg/app"
	alertapp "github.com/tuxbuddy/manage-service/internal/app/alert"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// getDutyWeek 汇总项目从 start 起连续七个 UTC 日的告警和交班。kind 为 signal 或 handoff，before 只影响明细，limit 默认 20、最大 100。
func getDutyWeek(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	var q struct {
		Start  string `query:"start,required"`
		Kind   string `query:"kind"`
		Before string `query:"before"`
		Limit  string `query:"limit"`
	}
	if err := c.BindQuery(&q); err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid week filter"))
		return
	}
	if q.Kind == "" {
		q.Kind = "signal"
	}
	before, err := dutyQueryID(q.Before)
	if err != nil || before > math.MaxInt64 {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid weekly cursor"))
		return
	}
	limit := uint64(20)
	if q.Limit != "" {
		limit, err = strconvParseUint(q.Limit)
		if err != nil || limit > 100 {
			resp.Fail(ctx, c, apperrors.BadRequest("invalid weekly limit"))
			return
		}
	}
	data, err := S().Alert.DutyWeek(ctx, u, p, q.Start, q.Kind, before, int(limit))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, data)
}

// reviewDutyItem 由项目管理员以个人身份记录人工抽查。携带原始 occurred_at、version 和结论。告警需显式填写 first_evidence_utc，空字符串表示未确认。
func reviewDutyItem(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	var in alertapp.DutyReviewInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	data, err := S().Alert.ReviewDutyItem(ctx, u, p, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, data)
}

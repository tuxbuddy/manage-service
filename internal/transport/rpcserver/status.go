package rpcserver

import (
	"context"
	"errors"

	"github.com/cloudwego/kitex/pkg/endpoint"
	"github.com/cloudwego/kitex/pkg/kerrors"
	"github.com/cloudwego/kitex/pkg/rpcinfo"
	"github.com/oekit/kitex/kitexmeta"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// typedStatus 只有显式声明可读取 TTHeader biz-status 的调用方才切换错误通道。
// 旧 rpcx 未安装 ClientTTHeaderHandler，直接切换会使旧调用方收到 (nil, nil)。
// 只返回稳定的业务码和公开描述，避免把底层存储/上游错误发给服务客户端。
func typedStatus(next endpoint.Endpoint) endpoint.Endpoint {
	return func(ctx context.Context, req, resp any) error {
		err := next(ctx, req, resp)
		if err == nil {
			return nil
		}
		if v, _ := kitexmeta.Meta(ctx, "x-manage-biz-status"); v != "1" {
			return err
		}
		var app *apperrors.AppError
		if !errors.As(err, &app) || app == nil || app.BizCode <= 0 {
			return err
		}
		ri := rpcinfo.GetRPCInfo(ctx)
		if ri == nil {
			return err
		}
		setter, ok := ri.Invocation().(rpcinfo.InvocationSetter)
		if !ok {
			return err
		}
		setter.SetBizStatusErr(kerrors.NewBizStatusError(int32(app.BizCode), apperrors.GetMessage(app.BizCode)))
		return nil
	}
}

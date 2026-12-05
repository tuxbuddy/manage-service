// Package logger 提供 logx 门面的薄封装，保持业务调用点稳定。
// 实际后端由 oekit/logx 提供；LOG_LEVEL 环境变量统一生效。
package logger

import (
	"context"

	"github.com/oekit/logx"
)

// Init 初始化默认 logger（服务名）。配置中的文件输出可通过 logx sink 扩展。
func Init(serviceName string) logx.Logger {
	l := logx.NewSlogLogger(serviceName)
	logx.SetDefault(l)
	return l
}

// Debug / Info / Warn / Error 转发到 logx 默认 logger。
// kv 结构化：logx.Info("msg", "key", val)；错误字段用 logx.ErrKey。
func Debug(msg string, kv ...any) { logx.Debug(msg, kv...) }
func Info(msg string, kv ...any)  { logx.Info(msg, kv...) }
func Warn(msg string, kv ...any)  { logx.Warn(msg, kv...) }
func Error(msg string, kv ...any) { logx.Error(msg, kv...) }

// Ctx* 自动携带 trace_id。
func CtxDebug(ctx context.Context, msg string, kv ...any) { logx.CtxDebug(ctx, msg, kv...) }
func CtxInfo(ctx context.Context, msg string, kv ...any)  { logx.CtxInfo(ctx, msg, kv...) }
func CtxWarn(ctx context.Context, msg string, kv ...any)  { logx.CtxWarn(ctx, msg, kv...) }
func CtxError(ctx context.Context, msg string, kv ...any) { logx.CtxError(ctx, msg, kv...) }

// Sync 刷新日志后端（logx 默认 stdout 后端通常无需 flush，保留调用位兼容旧代码）。
func Sync() {}

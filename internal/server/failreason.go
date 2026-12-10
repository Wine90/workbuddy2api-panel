// failreason.go 把「这次请求为什么失败」收敛成 reqlog 的脱敏短码。
//
// 单一事实来源：分类规则全在这里，handler / 搜索路径只做赋值，不各自拼字符串——
// 否则同一类失败在 chat 与搜索两条路上会写出不同的码，台账就失去了可聚合性。
// 短码枚举本身在 internal/reqlog/reason.go（含「非枚举值一律收敛成 unknown」的闸门）。
package server

import (
	"errors"
	"net/http"

	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// reasonForKind 上游 ErrKind → 原因码。
//
// 判定口径与「罚不罚账号」保持一致：同一种 Kind 在冷却策略与台账里必须是同一个
// 名字，否则运维对着台账调冷却参数时会发现两边对不上。
func reasonForKind(kind upstream.ErrKind) string {
	switch kind {
	case upstream.ErrUpstreamBusy:
		return reqlog.ReasonUpstreamBusy
	case upstream.ErrModelBlocked:
		return reqlog.ReasonModelBlocked
	case upstream.ErrSessionDead, upstream.ErrAccountFault:
		return reqlog.ReasonUpstreamAuth
	case upstream.ErrSoftRate:
		return reqlog.ReasonUpstreamRate
	case upstream.ErrHardCredit:
		return reqlog.ReasonUpstreamCredit
	case upstream.ErrContentBlocked:
		return reqlog.ReasonContentBlocked
	case upstream.ErrBadParams:
		return reqlog.ReasonBadParams
	case upstream.ErrPromptTooLong:
		return reqlog.ReasonPromptTooLong
	case upstream.ErrImageInvalid:
		return reqlog.ReasonImageInvalid
	case upstream.ErrWafBlock:
		return reqlog.ReasonWafBlocked
	case upstream.ErrServer, upstream.ErrClient, upstream.ErrNotFound, upstream.ErrChannelRefused:
		return reqlog.ReasonUpstreamError
	default:
		// ErrNone：上游既没报错也没给可分类的信封。不猜，落 unknown。
		return reqlog.ReasonUnknown
	}
}

// reasonForUpstreamError 在上游信封上再叠一层「状态码」口径：401 一律归
// upstream_auth（凭据失效），即便 body 没带 12153 之类的业务码——运维看到 401
// 要查的是 token / 账号状态，而不是「上游返回了个错误」。
func reasonForUpstreamError(ue *upstream.Error) string {
	if ue == nil {
		return reqlog.ReasonUnknown
	}
	if ue.Status == http.StatusUnauthorized {
		return reqlog.ReasonUpstreamAuth
	}
	return reasonForKind(ue.Kind)
}

// reasonForError 任意错误的兜底归类：上游信封 → Kind 口径；超时哨兵 →
// upstream_timeout；其余 → 传输层分类器（DNS / 拒连 / 重置 / TLS / 其它）。
func reasonForError(err error) string {
	if err == nil {
		return reqlog.ReasonUnknown
	}
	if errors.Is(err, errUpstreamTimeout) {
		return reqlog.ReasonUpstreamTimeout
	}
	var ue *upstream.Error
	if errors.As(err, &ue) {
		return reasonForUpstreamError(ue)
	}
	if code := reqlog.ClassifyTransport(err); code != "" {
		return code
	}
	return reqlog.ReasonUnknown
}

// reasonForTerminal 轮转结束时的最终原因码：记**这次请求的最终成因**。
//
// 优先级：模型级阻塞（选号侧结论）> 最后一次上游 / 传输层错误 > 没号可用 >
// 客户端断连。绝大多数情况下与响应体 error.code 一一对应；「轮转耗尽」（每个号都
// 失败过、池子最终选不出号）时响应体仍是粗粒度的 no_healthy_account，而台账记下
// 最后一次真实成因（如 upstream_credit）——这正是巡检需要的区分：是号都欠费了，
// 还是号都被占满了。
func reasonForTerminal(lastErr error, modelBlock pool.ModelBlockStatus, hadAccount bool) string {
	if modelBlock.Blocked {
		return reqlog.ReasonModelBlocked
	}
	if lastErr != nil {
		return reasonForError(lastErr)
	}
	if hadAccount {
		// 有号被打过却没有任何错误对象：只可能是客户端中途断连终止了轮转。
		return reqlog.ReasonClientCanceled
	}
	return reqlog.ReasonNoHealthyAccount
}

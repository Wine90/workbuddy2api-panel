// reason.go 失败原因的**脱敏短码**（固定枚举）。
//
// 为什么需要：归档此前只记 outcome + status，客户端拿到的 error.code 与
// gateway_hint 只出现在响应体里。运维巡检看到「连续 7 次 503、每次轮换 3 个账号」
// 时，无法判断是上游 queue.full 满载、选号耗尽、模型级阻塞，还是 DNS / 拒连 /
// 重置 / 超时——四种完全不同的处置方向被同一个 503 抹平。
//
// 为什么用固定枚举而不是上游原文：归档是长期留盘的台账，err.Error() 里可能带
// 主机名、IP、token、账号 uid 或上游响应片段。本文件只允许写下面这些常量，
// 任何外来字符串一律收敛成 ReasonUnknown（见 NormalizeReason），因此「分类失败
// 就把原文塞进台账」这条路在类型层面就走不通。
package reqlog

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
)

// 失败原因短码。**新增码必须同时加进 reasonCodes 与 README 的原因码表**，
// 否则 NormalizeReason 会把它当未知值收敛成 unknown（单测 reason_test.go 会拦）。
const (
	// 上游业务语义（来自 upstream.Classify 的 ErrKind）。
	ReasonUpstreamBusy    = "upstream_busy"         // 6021 queue.full.title 渠道级容量满载
	ReasonUpstreamTimeout = "upstream_timeout"      // 上游超时 / 停滞（不罚号、不轮换）
	ReasonUpstreamAuth    = "upstream_auth"         // 上游鉴权 / 凭据失效（401、12153 session dead、11140/14017）
	ReasonUpstreamRate    = "upstream_rate_limited" // 429 软限流（账号级冷却）
	ReasonUpstreamCredit  = "upstream_credit"       // 余额 / 积分不足（长冷却）
	ReasonUpstreamError   = "upstream_error"        // 其余上游返回的错误（5xx / 4xx 未细分）
	ReasonUpstreamParse   = "upstream_parse"        // 上游流解析失败 / 200 空流

	// 本地调度语义（没有上游原文）。
	ReasonNoHealthyAccount = "no_healthy_account" // 选号为空且非模型级阻塞
	ReasonModelBlocked     = "model_blocked"      // 模型级冷却（11102 / 11158 / 6004）
	ReasonModelHidden      = "model_hidden"       // 网关配置的 models.hidden 黑名单

	// 传输层（网络）故障：只区分「哪一类网络问题」，不含任何地址信息。
	ReasonTransportDNS     = "transport_dns"     // 域名解析失败（含 IsNotFound）
	ReasonTransportRefused = "transport_refused" // 连接被拒（ECONNREFUSED）
	ReasonTransportReset   = "transport_reset"   // 连接被重置 / 管道断开（ECONNRESET、EPIPE）
	ReasonTransportTLS     = "transport_tls"     // TLS 握手 / 证书校验失败
	ReasonTransportOther   = "transport_other"   // 其余网络层错误（不可细分的兜底）

	// 请求级 / 客户端侧。
	ReasonClientAuth     = "client_auth"     // 网关侧鉴权失败（API key 缺失 / 错误）
	ReasonClientCanceled = "client_canceled" // 客户端断连（ctx 取消、写回失败）
	ReasonBadParams      = "bad_params"      // 请求体解析失败（11101 等）
	ReasonPromptTooLong  = "prompt_too_long" // 11115 上下文超限
	ReasonImageInvalid   = "image_invalid"   // 图片格式 / 数据无效
	ReasonContentBlocked = "content_blocked" // 上游内容防火墙拦截
	ReasonWafBlocked     = "waf_blocked"     // WAF 403（账号或 IP 级）

	// 未知：分类失败时的**显式**兜底值。失败请求绝不留空——空串在台账里既
	// 无法与「旧归档没有该字段」区分，也无法与「忘了填」区分。
	ReasonUnknown = "unknown"
)

// reasonCodes 固定枚举全集（NormalizeReason 的白名单）。
var reasonCodes = map[string]struct{}{
	ReasonUpstreamBusy:     {},
	ReasonUpstreamTimeout:  {},
	ReasonUpstreamAuth:     {},
	ReasonUpstreamRate:     {},
	ReasonUpstreamCredit:   {},
	ReasonUpstreamError:    {},
	ReasonUpstreamParse:    {},
	ReasonNoHealthyAccount: {},
	ReasonModelBlocked:     {},
	ReasonModelHidden:      {},
	ReasonTransportDNS:     {},
	ReasonTransportRefused: {},
	ReasonTransportReset:   {},
	ReasonTransportTLS:     {},
	ReasonTransportOther:   {},
	ReasonClientAuth:       {},
	ReasonClientCanceled:   {},
	ReasonBadParams:        {},
	ReasonPromptTooLong:    {},
	ReasonImageInvalid:     {},
	ReasonContentBlocked:   {},
	ReasonWafBlocked:       {},
	ReasonUnknown:          {},
}

// Reasons 返回固定枚举全集（供文档 / 面板下拉 / 测试遍历）。
// 顺序与常量声明一致，调用方不得依赖顺序做业务判断。
func Reasons() []string {
	return []string{
		ReasonUpstreamBusy,
		ReasonUpstreamTimeout,
		ReasonUpstreamAuth,
		ReasonUpstreamRate,
		ReasonUpstreamCredit,
		ReasonUpstreamError,
		ReasonUpstreamParse,
		ReasonNoHealthyAccount,
		ReasonModelBlocked,
		ReasonModelHidden,
		ReasonTransportDNS,
		ReasonTransportRefused,
		ReasonTransportReset,
		ReasonTransportTLS,
		ReasonTransportOther,
		ReasonClientAuth,
		ReasonClientCanceled,
		ReasonBadParams,
		ReasonPromptTooLong,
		ReasonImageInvalid,
		ReasonContentBlocked,
		ReasonWafBlocked,
		ReasonUnknown,
	}
}

// NormalizeReason 把任意字符串收敛到固定枚举：空串保持空串（成功请求没有原因），
// 已知短码原样返回，其余一律 ReasonUnknown。
//
// 这是「不把上游原文写进台账」的最后一道闸：即使将来有人在调用点顺手塞了
// err.Error()（可能含主机名 / IP / token / 账号 uid），落到归档里的也只会是
// unknown，而不是把凭证细节留盘。
func NormalizeReason(reason string) string {
	s := strings.TrimSpace(reason)
	if s == "" {
		return ""
	}
	if _, ok := reasonCodes[s]; ok {
		return s
	}
	return ReasonUnknown
}

// ClassifyTransport 把传输层（网络）错误归类成固定短码。
//
// 只按**错误类型与 errno** 判定，绝不回写 err.Error() 的任何片段——这是与
// 参考实现（dsh-connect-workbuddy 的 describeFetchError 把短码追加到文案后）
// 的关键差异：归档要长期留盘，文案里可能带主机名 / IP / 端口，短码才是可聚合
// 的维度。分类失败（认不出的错误）落 transport_other，不落原文。
//
// err 为 nil 时返回空串（没有失败就没有原因）。
func ClassifyTransport(err error) string {
	if err == nil {
		return ""
	}
	// 顺序有意义：先判「确定性成因」（DNS / 拒连 / 重置 / TLS），再判超时，
	// 最后才是兜底。超时类错误常常同时是 DNS 错误（解析超时），先判 DNS
	// 才能保留「解析卡住」这个更有价值的排查方向。
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return ReasonTransportDNS
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return ReasonTransportRefused
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) {
		return ReasonTransportReset
	}
	if isTLSError(err) {
		return ReasonTransportTLS
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout()) {
		return ReasonUpstreamTimeout
	}
	// 客户端自己断连：不是上游故障，也不是网络故障，单列一码，免得把
	// 「人走了」统计成「上游连不上」。
	if errors.Is(err, context.Canceled) {
		return ReasonClientCanceled
	}
	return ReasonTransportOther
}

// isTLSError 判定 TLS 握手 / 证书校验类错误（覆盖 Go 标准库里可判型的几种）。
func isTLSError(err error) bool {
	var recordErr *tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return true
	}
	var alertErr tls.AlertError
	if errors.As(err, &alertErr) {
		return true
	}
	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &verifyErr) {
		return true
	}
	var unknownAuth x509.UnknownAuthorityError
	if errors.As(err, &unknownAuth) {
		return true
	}
	var certInvalid x509.CertificateInvalidError
	if errors.As(err, &certInvalid) {
		return true
	}
	var hostErr x509.HostnameError
	if errors.As(err, &hostErr) {
		return true
	}
	return false
}

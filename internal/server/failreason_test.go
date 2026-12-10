// failreason_test.go 失败原因码的**接线断言**（wiring assertions）。
//
// 为什么必须写在 handler 层：分类器与映射表（internal/server/failreason.go、
// internal/reqlog/reason.go）单测全绿，也可能出现「helper 写好了但调用点漏用」——
// 台账里照样一片空白。这些用例走 handler 真实路径（ServeHTTP → 轮转 → 归档
// 事件 / 进程内计数），把「归档 Event.Reason 与 Snapshot.FailuresByReason 真的
// 被写入」钉死。
//
// 核心场景（同一 503，两种完全不同的成因必须能区分）：
//   - 上游 6021 queue.full → upstream_busy
//   - 选号为空且非模型级阻塞 → no_healthy_account
package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// newFailingUpstream 返回一个「RoundTrip 直接报网络错误」的 upstream.Client，
// 模拟 DNS 解析失败 / 连接被拒 / 连接重置这类传输层故障（不打真实网络）。
func newFailingUpstream(t *testing.T, err error) *upstream.Client {
	t.Helper()
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, err
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
}

// TestFailureReasonQueueFullWiring 上游 6021 queue.full → 503，归档事件必须带
// upstream_busy，进程内按原因计数也必须记到同一桶。
func TestFailureReasonQueueFullWiring(t *testing.T) {
	dir := t.TempDir()
	rec := reqlog.New(reqlog.Config{Enabled: true, Dir: dir, RetentionDays: 7})
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		return 429, `{"code":6021,"msg":"queue.full.title","requestId":"b1bc87ea3a771e835e388328713d47cf"}`, false
	})
	h := NewHandler(Config{
		Pool:       testPoolWith(&auth.Auth{UID: "busy1", AccessToken: "at-busy1", ExpiresAt: 9999999999}),
		Upstream:   up,
		RequestLog: rec,
	})
	out := httptest.NewRecorder()
	h.ServeHTTP(out, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[]}`)))
	if out.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d body=%s (want 503)", out.Code, out.Body)
	}

	s := rec.Snapshot()
	if len(s.Recent) != 1 {
		t.Fatalf("recent = %+v", s.Recent)
	}
	if got := s.Recent[0].Reason; got != reqlog.ReasonUpstreamBusy {
		t.Fatalf("归档事件 reason = %q, want %q（helper 写了但调用点漏用会落到这里）",
			got, reqlog.ReasonUpstreamBusy)
	}
	if got := s.FailuresByReason[reqlog.ReasonUpstreamBusy]; got != 1 {
		t.Fatalf("FailuresByReason[upstream_busy] = %d, want 1（全部 %+v）", got, s.FailuresByReason)
	}
	if _, wrong := s.FailuresByReason[reqlog.ReasonNoHealthyAccount]; wrong {
		t.Fatalf("渠道满载被记成账号耗尽: %+v", s.FailuresByReason)
	}

	// JSONL 归档同样要带 reason（面板「运行日志」的筛选读的就是它）。
	rec.Close()
	rows, err := rec.ReadArchive(10, reqlog.Filter{Reason: reqlog.ReasonUpstreamBusy})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Status != http.StatusServiceUnavailable || rows[0].OK {
		t.Fatalf("按 upstream_busy 过滤归档 = %+v", rows)
	}
}

// TestFailureReasonNoHealthyAccountWiring 池子没有可用号（非模型级阻塞）→ 503，
// 原因码必须是 no_healthy_account——与 queue.full 同为 503，但运维处置完全不同。
func TestFailureReasonNoHealthyAccountWiring(t *testing.T) {
	rec := reqlog.New(reqlog.Config{})
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		return 200, sseOK, true
	})
	h := NewHandler(Config{Pool: testPoolWith(), Upstream: up, RequestLog: rec})
	out := httptest.NewRecorder()
	h.ServeHTTP(out, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[]}`)))
	if out.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d body=%s (want 503)", out.Code, out.Body)
	}
	s := rec.Snapshot()
	if len(s.Recent) != 1 {
		t.Fatalf("recent = %+v", s.Recent)
	}
	if got := s.Recent[0].Reason; got != reqlog.ReasonNoHealthyAccount {
		t.Fatalf("归档事件 reason = %q, want %q", got, reqlog.ReasonNoHealthyAccount)
	}
	if got := s.FailuresByReason[reqlog.ReasonNoHealthyAccount]; got != 1 {
		t.Fatalf("FailuresByReason[no_healthy_account] = %d, want 1（全部 %+v）", got, s.FailuresByReason)
	}
	if _, wrong := s.FailuresByReason[reqlog.ReasonUpstreamBusy]; wrong {
		t.Fatalf("选号为空被记成渠道满载: %+v", s.FailuresByReason)
	}
}

// TestFailureReasonTransportWiring 传输层故障（DNS 解析失败 / 连接被拒）→ 503，
// 原因码按网络故障类型落到 transport_* 且**不含**任何主机名 / IP。
func TestFailureReasonTransportWiring(t *testing.T) {
	const secretHost = "upstream-secret-host.example.internal"
	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "DNS 解析失败",
			err:  &net.DNSError{Err: "no such host", Name: secretHost, IsNotFound: true},
			want: reqlog.ReasonTransportDNS,
		},
		{
			name: "连接被拒",
			err: &net.OpError{
				Op:   "dial",
				Net:  "tcp",
				Addr: &net.TCPAddr{IP: net.ParseIP("203.0.113.99"), Port: 443},
				Err:  os.NewSyscallError("connect", syscall.ECONNREFUSED),
			},
			want: reqlog.ReasonTransportRefused,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := reqlog.New(reqlog.Config{})
			h := NewHandler(Config{
				Pool:       testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
				Upstream:   newFailingUpstream(t, c.err),
				RequestLog: rec,
				MaxRotate:  1, // 一轮即止，避免退避等待拖慢用例
			})
			out := httptest.NewRecorder()
			h.ServeHTTP(out, httptest.NewRequest("POST", "/v1/chat/completions",
				strings.NewReader(`{"model":"glm-5.2","messages":[]}`)))
			if out.Code != http.StatusServiceUnavailable {
				t.Fatalf("code=%d body=%s (want 503)", out.Code, out.Body)
			}
			s := rec.Snapshot()
			if len(s.Recent) != 1 {
				t.Fatalf("recent = %+v", s.Recent)
			}
			got := s.Recent[0].Reason
			if got != c.want {
				t.Fatalf("归档事件 reason = %q, want %q", got, c.want)
			}
			if n := s.FailuresByReason[c.want]; n != 1 {
				t.Fatalf("FailuresByReason[%s] = %d, want 1（全部 %+v）", c.want, n, s.FailuresByReason)
			}
			// 脱敏：台账里只有短码，不会出现上游主机名 / IP。
			if strings.Contains(got, secretHost) || strings.Contains(got, "203.0.113.99") ||
				strings.Contains(got, ":443") {
				t.Fatalf("原因码泄漏了原始地址信息: %q", got)
			}
		})
	}
}

// TestFailureReasonUnknownDefault 失败但无法确定原因时，Reason 保留明确的
// unknown（不留空、不猜成某个具体原因）；成功请求则不带原因码。
func TestFailureReasonUnknownDefault(t *testing.T) {
	// 出口闸门：失败事件没被任何分支赋值 → unknown。
	tr := &requestTrace{id: "req-x", start: time.Now(), path: "/v1/chat/completions",
		stat: &chatStat{start: time.Now(), toks: -1, status: http.StatusInternalServerError,
			outcome: reqlog.OutcomeHTTPError}}
	if e := tr.event(http.StatusInternalServerError); e.Reason != reqlog.ReasonUnknown {
		t.Fatalf("未分类失败事件 reason = %q, want %q", e.Reason, reqlog.ReasonUnknown)
	}
	// 就算有人把原始文案塞进 trace.reason，落盘的也只能是 unknown。
	tr2 := &requestTrace{id: "req-y", start: time.Now(), path: "/v1/chat/completions",
		reason: "dial tcp 203.0.113.99:443: i/o timeout"}
	if e := tr2.event(http.StatusServiceUnavailable); e.Reason != reqlog.ReasonUnknown {
		t.Fatalf("原始文案未被收敛: %q", e.Reason)
	}
	// 成功事件不带 reason（成功没有「失败原因」这一维度）。
	tr3 := &requestTrace{id: "req-z", start: time.Now(), path: "/v1/chat/completions",
		reason: reqlog.ReasonUpstreamBusy,
		stat:   &chatStat{start: time.Now(), toks: 1, status: http.StatusOK, outcome: reqlog.OutcomeSuccess}}
	if e := tr3.event(http.StatusOK); e.Reason != "" {
		t.Fatalf("成功事件不该带 reason: %q", e.Reason)
	}
}

// TestSuccessPathHasNoReason 正常路径不受影响：成功请求不写 reason，也不进
// FailuresByReason（「不改变成功路径」的接线断言）。
func TestSuccessPathHasNoReason(t *testing.T) {
	rec := reqlog.New(reqlog.Config{})
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	h := NewHandler(Config{
		Pool:       testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream:   up,
		RequestLog: rec,
	})
	out := httptest.NewRecorder()
	h.ServeHTTP(out, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`)))
	if out.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", out.Code, out.Body)
	}
	s := rec.Snapshot()
	if len(s.Recent) != 1 || !s.Recent[0].OK {
		t.Fatalf("recent = %+v", s.Recent)
	}
	if s.Recent[0].Reason != "" {
		t.Fatalf("成功事件 reason = %q, want 空", s.Recent[0].Reason)
	}
	if len(s.FailuresByReason) != 0 {
		t.Fatalf("成功请求不该进失败原因计数: %+v", s.FailuresByReason)
	}
}

// TestReasonForKindCoversEveryKind 枚举映射必须闭合：每个 upstream.ErrKind 都映射到
// reqlog 固定枚举里的短码（新增 Kind 忘了登记会红），且 401 一律归 upstream_auth。
func TestReasonForKindCoversEveryKind(t *testing.T) {
	allowed := map[string]bool{}
	for _, code := range reqlog.Reasons() {
		allowed[code] = true
	}
	for kind := upstream.ErrNone; kind <= upstream.ErrClient; kind++ {
		code := reasonForKind(kind)
		if !allowed[code] {
			t.Fatalf("ErrKind %s 映射到非枚举码 %q", kind, code)
		}
	}
	if got := reasonForKind(upstream.ErrUpstreamBusy); got != reqlog.ReasonUpstreamBusy {
		t.Fatalf("ErrUpstreamBusy → %q", got)
	}
	if got := reasonForKind(upstream.ErrSessionDead); got != reqlog.ReasonUpstreamAuth {
		t.Fatalf("ErrSessionDead → %q, want upstream_auth", got)
	}
	// 401 即便没带业务码也归 upstream_auth（凭据失效的排查方向）。
	if got := reasonForUpstreamError(&upstream.Error{Kind: upstream.ErrClient, Status: http.StatusUnauthorized}); got != reqlog.ReasonUpstreamAuth {
		t.Fatalf("401 → %q, want upstream_auth", got)
	}
	// 末端口径：模型级阻塞优先于「最后一次上游错误」。
	if got := reasonForTerminal(
		&upstream.Error{Kind: upstream.ErrSoftRate, Status: http.StatusTooManyRequests},
		pool.ModelBlockStatus{Blocked: true}, true); got != reqlog.ReasonModelBlocked {
		t.Fatalf("modelBlock 分支 → %q, want model_blocked", got)
	}
	if got := reasonForTerminal(nil, pool.ModelBlockStatus{}, false); got != reqlog.ReasonNoHealthyAccount {
		t.Fatalf("无号可用 → %q, want no_healthy_account", got)
	}
	if got := reasonForTerminal(errUpstreamTimeout, pool.ModelBlockStatus{}, true); got != reqlog.ReasonUpstreamTimeout {
		t.Fatalf("超时 → %q, want upstream_timeout", got)
	}
}

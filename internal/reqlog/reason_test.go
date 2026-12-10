package reqlog

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stubTimeout 模拟 net.Error 超时（不依赖真实网络）。
type stubTimeout struct{}

func (stubTimeout) Error() string   { return "stub timeout dialing upstream.example.invalid:443" }
func (stubTimeout) Timeout() bool   { return true }
func (stubTimeout) Temporary() bool { return true }

// TestClassifyTransport 分类器单测：每种网络故障落到固定短码，且结果里**不出现**
// 任何原始地址 / 主机名 / 令牌片段（归档长期留盘，短码才是可聚合的维度）。
func TestClassifyTransport(t *testing.T) {
	const (
		secretHost  = "upstream-secret-host.example.internal"
		secretIP    = "203.0.113.99"
		secretToken = "at-SECRET-TOKEN-123456"
	)
	dnsNotFound := &net.OpError{
		Op:   "dial",
		Net:  "tcp",
		Addr: &net.TCPAddr{IP: net.ParseIP(secretIP), Port: 443},
		Err: &net.DNSError{
			Err:        "no such host",
			Name:       secretHost,
			Server:     secretIP,
			IsNotFound: true,
		},
	}
	refused := &net.OpError{
		Op:   "dial",
		Net:  "tcp",
		Addr: &net.TCPAddr{IP: net.ParseIP(secretIP), Port: 443},
		Err:  os.NewSyscallError("connect", syscall.ECONNREFUSED),
	}
	reset := &net.OpError{
		Op:  "read",
		Net: "tcp",
		Err: os.NewSyscallError("read", syscall.ECONNRESET),
	}
	brokenPipe := fmt.Errorf("write frame: %w", os.NewSyscallError("write", syscall.EPIPE))
	deadline := fmt.Errorf("await headers: %w", context.DeadlineExceeded)
	netTimeout := &net.OpError{Op: "read", Net: "tcp", Err: stubTimeout{}}
	tlsHandshake := &tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake " + secretHost}
	certUnknown := &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
	wafAlert := tls.AlertError(40)
	opaque := errors.New("weird failure talking to " + secretHost + " with " + secretToken)

	cases := []struct {
		name string
		err  error
		want string
	}{
		{"DNS 解析失败（IsNotFound）", dnsNotFound, ReasonTransportDNS},
		{"连接被拒", refused, ReasonTransportRefused},
		{"连接重置", reset, ReasonTransportReset},
		{"管道断开", brokenPipe, ReasonTransportReset},
		{"显式 deadline 超时", deadline, ReasonUpstreamTimeout},
		{"net.Error 超时", netTimeout, ReasonUpstreamTimeout},
		{"TLS 握手失败", tlsHandshake, ReasonTransportTLS},
		{"证书校验失败", certUnknown, ReasonTransportTLS},
		{"TLS alert", wafAlert, ReasonTransportTLS},
		{"认不出的错误 → transport_other", opaque, ReasonTransportOther},
		{"客户端断连", fmt.Errorf("stream aborted: %w", context.Canceled), ReasonClientCanceled},
		{"nil", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ClassifyTransport(c.err)
			if got != c.want {
				t.Fatalf("ClassifyTransport(%v) = %q, want %q", c.err, got, c.want)
			}
			// 脱敏断言：短码是固定枚举，绝不可能带出主机名 / IP / 令牌。
			if got != "" {
				if _, ok := reasonCodes[got]; !ok {
					t.Fatalf("ClassifyTransport returned non-enum code %q", got)
				}
				for _, leak := range []string{secretHost, secretIP, secretToken, "upstream.example.invalid"} {
					if strings.Contains(got, leak) {
						t.Fatalf("classified reason leaks raw detail %q: %q", leak, got)
					}
				}
			}
		})
	}
}

// TestNormalizeReasonRejectsRawText 是「脱敏」的类型层保证：任何不是固定枚举的
// 字符串（上游原文、地址、令牌）一律收敛成 unknown，落盘路径不可能写出原文。
func TestNormalizeReasonRejectsRawText(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"   ", ""},
		{ReasonUpstreamBusy, ReasonUpstreamBusy},
		{ReasonTransportDNS, ReasonTransportDNS},
		{" upstream_timeout ", ReasonUpstreamTimeout},
		{"upstream 429 queue.full.title", ReasonUnknown},
		{"dial tcp 203.0.113.99:443: connect: connection refused", ReasonUnknown},
		{"Bearer at-SECRET-TOKEN-123456", ReasonUnknown},
		{"89374120", ReasonUnknown},
	}
	for _, c := range cases {
		if got := NormalizeReason(c.in); got != c.want {
			t.Fatalf("NormalizeReason(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestReasonsEnumIsClosed 枚举表必须闭合：Reasons() 与白名单一致、无重复、
// 每个值都能通过 NormalizeReason（防止新增常量忘了登记白名单，被静默收敛成 unknown）。
func TestReasonsEnumIsClosed(t *testing.T) {
	list := Reasons()
	if len(list) != len(reasonCodes) {
		t.Fatalf("Reasons() 有 %d 项，白名单有 %d 项（必须一一对应）", len(list), len(reasonCodes))
	}
	seen := map[string]bool{}
	for _, code := range list {
		if seen[code] {
			t.Fatalf("枚举重复: %q", code)
		}
		seen[code] = true
		if NormalizeReason(code) != code {
			t.Fatalf("枚举 %q 未登记进 reasonCodes（会被收敛成 unknown）", code)
		}
		if strings.TrimSpace(code) != code || code == "" {
			t.Fatalf("枚举值必须是非空、无首尾空白的短码: %q", code)
		}
	}
	// 任务要求的十类必须有对应短码（防止将来重构时删掉其中之一）。
	required := []string{
		ReasonUpstreamBusy, ReasonUpstreamTimeout, ReasonTransportDNS, ReasonTransportRefused,
		ReasonTransportReset, ReasonTransportTLS, ReasonTransportOther, ReasonNoHealthyAccount,
		ReasonModelBlocked, ReasonUpstreamAuth,
	}
	for _, code := range required {
		if !seen[code] {
			t.Fatalf("缺少必需的原因码 %q", code)
		}
	}
}

// TestSnapshotCountsFailuresByReason 进程内计数：失败按原因码分桶，成功不计数，
// 且快照是副本（改快照不会污染记录器）。
func TestSnapshotCountsFailuresByReason(t *testing.T) {
	r := New(Config{})
	r.Record(Event{RequestID: "ok", Status: 200, OK: true, Outcome: OutcomeSuccess})
	r.Record(Event{RequestID: "busy1", Status: 503, OK: false, Reason: ReasonUpstreamBusy})
	r.Record(Event{RequestID: "busy2", Status: 503, OK: false, Reason: ReasonUpstreamBusy})
	r.Record(Event{RequestID: "dns", Status: 503, OK: false, Reason: ReasonTransportDNS})
	// 成功事件带原因码也要被清掉（成功没有失败原因这一维度）。
	r.Record(Event{RequestID: "ok2", Status: 200, OK: true, Reason: ReasonUpstreamBusy})
	// 原始文案必须被收敛成 unknown，不能原样进台账。
	r.Record(Event{RequestID: "raw", Status: 500, OK: false, Reason: "dial tcp 10.0.0.1:443: i/o timeout"})

	s := r.Snapshot()
	want := map[string]int64{ReasonUpstreamBusy: 2, ReasonTransportDNS: 1, ReasonUnknown: 1}
	if len(s.FailuresByReason) != len(want) {
		t.Fatalf("FailuresByReason = %+v, want %+v", s.FailuresByReason, want)
	}
	for k, v := range want {
		if s.FailuresByReason[k] != v {
			t.Fatalf("FailuresByReason[%q] = %d, want %d（全部 %+v）", k, s.FailuresByReason[k], v, s.FailuresByReason)
		}
	}
	if s.Recent[0].Reason != ReasonUnknown {
		t.Fatalf("recent 里的原始文案未被收敛: %+v", s.Recent[0])
	}
	// 快照是副本：外部改动不影响记录器。
	s.FailuresByReason[ReasonUpstreamBusy] = 999
	if got := r.Snapshot().FailuresByReason[ReasonUpstreamBusy]; got != 2 {
		t.Fatalf("snapshot 未做副本，记录器被外部改动污染: %d", got)
	}
}

// TestArchiveFilterByReason 归档按原因码精确筛选；老条目（无 reason）不会被
// 非空 reason 条件误命中，也不会因为不筛 reason 而丢失。
func TestArchiveFilterByReason(t *testing.T) {
	dir := t.TempDir()
	r := New(Config{Enabled: true, Dir: dir, MaxBytes: 1 << 20, RetentionDays: 7})
	rows := []Event{
		{RequestID: "busy", Status: 503, OK: false, Outcome: OutcomeHTTPError, Reason: ReasonUpstreamBusy},
		{RequestID: "dns", Status: 503, OK: false, Outcome: OutcomeHTTPError, Reason: ReasonTransportDNS},
		{RequestID: "old", Status: 503, OK: false, Outcome: OutcomeHTTPError},
		{RequestID: "ok", Status: 200, OK: true, Outcome: OutcomeSuccess},
	}
	for _, e := range rows {
		r.Record(e)
	}
	r.Close()

	got, err := r.ReadArchive(10, Filter{Reason: ReasonUpstreamBusy})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].RequestID != "busy" {
		t.Fatalf("reason filter = %+v", got)
	}
	// 大小写不敏感（手写 URL / 面板输入容错）。
	got, err = r.ReadArchive(10, Filter{Reason: "TRANSPORT_DNS"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].RequestID != "dns" {
		t.Fatalf("reason filter (case-insensitive) = %+v", got)
	}
	// 不筛 reason 时老条目照常返回（向后兼容）。
	all, err := r.ReadArchive(10, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 {
		t.Fatalf("unfiltered rows = %d, want 4", len(all))
	}
}

// TestReadArchiveToleratesLegacyRowsWithoutReason 旧归档兼容：读入不含 reason
// 字段的历史 JSONL，读取成功、Reason 为空、其它字段与语义不变。
func TestReadArchiveToleratesLegacyRowsWithoutReason(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"time":"2026-10-15T15:42:07+08:00","request_id":"req-legacy","path":"/v1/chat/completions","account":"账号(89374120)","model":"glm-5.3","status":503,"ok":false,"outcome":"http_error","duration_ms":812,"attempts":3,"credit_known":false,"client_ip":"203.0.113.7","user_agent":"python-requests/2.31.0"}` + "\n"
	if err := os.WriteFile(dir+string(os.PathSeparator)+"requests-2026-10-15.jsonl", []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	r := New(Config{Enabled: true, Dir: dir, RetentionDays: 7})
	rows, err := r.ReadArchive(10, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("legacy rows = %+v", rows)
	}
	e := rows[0]
	if e.Reason != "" {
		t.Fatalf("旧归档不该凭空补出原因码: %q", e.Reason)
	}
	if e.RequestID != "req-legacy" || e.Status != 503 || e.OK || e.Outcome != OutcomeHTTPError ||
		e.Account != "账号(89374120)" || e.Model != "glm-5.3" || e.Attempts != 3 ||
		e.ClientIP != "203.0.113.7" || e.UserAgent != "python-requests/2.31.0" || e.DurationMs != 812 {
		t.Fatalf("旧归档字段读取漂移: %+v", e)
	}
	// 旧条目仍可被既有条件筛到（reason 空 = 不参与 reason 过滤）。
	rows, err = r.ReadArchive(10, Filter{Outcome: OutcomeHTTPError, Model: "glm"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].RequestID != "req-legacy" {
		t.Fatalf("旧归档既有筛选失效: %+v", rows)
	}
	// 写盘：成功事件的 reason 省略（omitempty），失败事件才带 reason。
	r.Record(Event{RequestID: "new-ok", Status: 200, OK: true, Outcome: OutcomeSuccess})
	r.Record(Event{RequestID: "new-bad", Status: 503, OK: false, Outcome: OutcomeHTTPError, Reason: ReasonUpstreamBusy})
	r.Close()
	raw, err := os.ReadFile(filepath.Join(dir, "requests-"+time.Now().Format("2006-01-02")+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var sawOK, sawBad bool
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("归档行不是 JSON: %v (%s)", err, line)
		}
		switch row["request_id"] {
		case "new-ok":
			sawOK = true
			if _, has := row["reason"]; has {
				t.Fatalf("成功事件不该写 reason 字段: %s", line)
			}
		case "new-bad":
			sawBad = true
			if row["reason"] != ReasonUpstreamBusy {
				t.Fatalf("失败事件必须写 reason: %s", line)
			}
		}
	}
	if !sawOK || !sawBad {
		t.Fatalf("新写入的事件缺失: ok=%v bad=%v (%s)", sawOK, sawBad, raw)
	}
}

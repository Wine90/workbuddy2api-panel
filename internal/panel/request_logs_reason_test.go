// request_logs_reason_test.go 面板侧的原因码筛选与计数：`/panel/api/request_logs?reason=`
// 与 `/panel/api/request_metrics` 的 failures_by_reason 是运维巡检的唯一入口，
// 归档侧筛得再准，接口不转发参数、不暴露计数，面板上照样看不到。
package panel

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
)

func TestRequestLogsFiltersByReason(t *testing.T) {
	rec := reqlog.New(reqlog.Config{Enabled: true, Dir: t.TempDir(), MaxBytes: 1 << 20, RetentionDays: 7})
	base := time.Now().Add(-time.Minute)
	rec.Record(reqlog.Event{Time: base, RequestID: "busy", Model: "glm-5.3", Status: 503,
		OK: false, Outcome: reqlog.OutcomeHTTPError, Reason: reqlog.ReasonUpstreamBusy})
	rec.Record(reqlog.Event{Time: base.Add(time.Second), RequestID: "noacct", Model: "glm-5.3", Status: 503,
		OK: false, Outcome: reqlog.OutcomeHTTPError, Reason: reqlog.ReasonNoHealthyAccount})
	// 老归档：没有 reason 字段（该功能上线前写入）。
	rec.Record(reqlog.Event{Time: base.Add(2 * time.Second), RequestID: "legacy", Model: "glm-5.3", Status: 503,
		OK: false, Outcome: reqlog.OutcomeHTTPError})
	rec.Record(reqlog.Event{Time: base.Add(3 * time.Second), RequestID: "ok", Model: "glm-5.3", Status: 200,
		OK: true, Outcome: reqlog.OutcomeSuccess})
	rec.Close()

	p := New(Config{Version: "test", APIKey: "k", Pool: pool.New(""), RequestLog: rec})
	get := func(query string) (int, []reqlog.Event) {
		t.Helper()
		req := httptest.NewRequest("GET", "/panel/api/request_logs"+query, nil)
		req.Header.Set("Authorization", "Bearer k")
		rr := httptest.NewRecorder()
		p.ServeHTTP(rr, req)
		var out struct {
			Entries []reqlog.Event `json:"entries"`
		}
		if rr.Code == 200 {
			if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
				t.Fatalf("响应不是 JSON: %v (%s)", err, rr.Body)
			}
		}
		return rr.Code, out.Entries
	}

	// 两个都是 503，原因码必须能分开——这正是本次改动的目的。
	code, rows := get("?reason=upstream_busy")
	if code != 200 {
		t.Fatalf("code=%d", code)
	}
	if len(rows) != 1 || rows[0].RequestID != "busy" || rows[0].Reason != reqlog.ReasonUpstreamBusy {
		t.Fatalf("reason=upstream_busy 命中 %+v", rows)
	}
	_, rows = get("?reason=no_healthy_account")
	if len(rows) != 1 || rows[0].RequestID != "noacct" {
		t.Fatalf("reason=no_healthy_account 命中 %+v", rows)
	}
	// 老条目（无 reason）不会被非空 reason 条件误命中。
	_, rows = get("?reason=unknown")
	if len(rows) != 0 {
		t.Fatalf("reason=unknown 不该命中没有 reason 的老条目: %+v", rows)
	}
	// 不传 reason 时全部返回（含老条目），向后兼容。
	_, rows = get("")
	if len(rows) != 4 {
		t.Fatalf("无 reason 过滤应返回全部 4 条: %+v", rows)
	}
}

func TestRequestMetricsExposesFailuresByReason(t *testing.T) {
	rec := reqlog.New(reqlog.Config{})
	rec.Record(reqlog.Event{RequestID: "busy", Status: 503, OK: false, Reason: reqlog.ReasonUpstreamBusy})
	rec.Record(reqlog.Event{RequestID: "busy2", Status: 503, OK: false, Reason: reqlog.ReasonUpstreamBusy})
	rec.Record(reqlog.Event{RequestID: "dns", Status: 503, OK: false, Reason: reqlog.ReasonTransportDNS})

	p := New(Config{Version: "test", APIKey: "k", Pool: pool.New(""), RequestLog: rec})
	req := httptest.NewRequest("GET", "/panel/api/request_metrics", nil)
	req.Header.Set("Authorization", "Bearer k")
	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body)
	}
	var out struct {
		Failed           int64            `json:"failed"`
		FailuresByReason map[string]int64 `json:"failures_by_reason"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Failed != 3 {
		t.Fatalf("failed = %d, want 3", out.Failed)
	}
	if out.FailuresByReason[reqlog.ReasonUpstreamBusy] != 2 || out.FailuresByReason[reqlog.ReasonTransportDNS] != 1 {
		t.Fatalf("failures_by_reason = %+v", out.FailuresByReason)
	}
}

// 面板静态资源必须真的带上原因码的筛选与列（go:embed 的文件 Go 编译器不校验，
// 漏改 index.html / app.js 时接口再对，页面也筛不了）。
func TestPanelHTMLHasReasonFilterAndColumn(t *testing.T) {
	p := newTestPanel()
	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, httptest.NewRequest("GET", "/panel/", nil))
	if rr.Code != 200 {
		t.Fatalf("code=%d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{
		`id="reqReason"`,
		`value="upstream_busy"`,
		`value="no_healthy_account"`,
		`value="transport_dns"`,
		`<th>原因</th>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("index.html 缺少 %s（面板筛不了原因码）", want)
		}
	}
	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	for _, want := range []string{
		"function reqReasonTag",
		`colspan="11"`,
		"reqFilter.reason",
		"$('reqReason').onchange",
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("app.js 缺少 %s", want)
		}
	}
}

// 面板下拉里的原因码必须与 reqlog 固定枚举**完全一致**：枚举新增/删除时漏改
// index.html，运维就会在面板上筛不到（或筛出一个永远空结果的码）。
func TestReasonFilterOptionsMatchEnum(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	block := reasonSelectBlock(string(html))
	if block == "" {
		t.Fatal("index.html 里找不到 #reqReason 下拉")
	}
	got := map[string]bool{}
	for _, m := range regexp.MustCompile(`value="([^"]*)"`).FindAllStringSubmatch(block, -1) {
		if m[1] != "" { // 第一项是「全部原因」（空值 = 不筛）
			got[m[1]] = true
		}
	}
	want := map[string]bool{}
	for _, code := range reqlog.Reasons() {
		want[code] = true
	}
	for code := range want {
		if !got[code] {
			t.Fatalf("面板原因下拉缺少枚举值 %q", code)
		}
	}
	for code := range got {
		if !want[code] {
			t.Fatalf("面板原因下拉有非枚举值 %q（reqlog.Reasons() 里没有）", code)
		}
	}
}

// reasonSelectBlock 截出 #reqReason 下拉的 HTML 片段（含全部 option）。
func reasonSelectBlock(html string) string {
	start := strings.Index(html, `id="reqReason"`)
	if start < 0 {
		return ""
	}
	rest := html[start:]
	end := strings.Index(rest, "</select>")
	if end < 0 {
		return ""
	}
	return rest[:end]
}

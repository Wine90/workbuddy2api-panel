package panel

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

const panelCatalogHistoryTTL = 24 * time.Hour

// 只供面板显示。历史快照不进入 /v1/models、账号调度或计费缓存。
type panelCatalogSnapshot struct {
	mu sync.Mutex
	// One snapshot per realm, only reusable by the same account.
	account *auth.Auth
	started time.Time
	readAt  time.Time
	rows    []map[string]any
}

type panelCatalogStatus struct {
	State      string     `json:"state"`
	LastReadAt *time.Time `json:"last_read_at,omitempty"`
}

func (s *panelCatalogSnapshot) record(account *auth.Auth, started, now time.Time, rows []map[string]any) ([]map[string]any, panelCatalogStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(rows) > 0 {
		// 如果请求乱序完成，不让更早发起的查询覆盖新快照。
		if !started.Before(s.started) {
			s.account, s.started, s.readAt = account, started, now
			s.rows = make([]map[string]any, 0, len(rows))
			for _, row := range rows {
				history := make(map[string]any, len(row))
				for k, v := range row {
					// 旧牌价和旧促销均不可用于当前价格展示或筛选。
					if k != "credits" && !strings.HasPrefix(k, "promo_") {
						history[k] = v
					}
				}
				history["catalog_stale"] = true
				s.rows = append(s.rows, history)
			}
		}
		return rows, panelCatalogStatus{State: "ok", LastReadAt: &now}
	}
	if s.account == account && len(s.rows) > 0 && now.Sub(s.readAt) < panelCatalogHistoryTTL {
		at := s.readAt
		return s.rows, panelCatalogStatus{State: "stale", LastReadAt: &at}
	}
	return nil, panelCatalogStatus{State: "upstream_unavailable"}
}

func (p *Panel) loadPanelCatalog(realm string, snapshot *panelCatalogSnapshot) ([]map[string]any, panelCatalogStatus) {
	client := p.cfg.Upstream
	if client == nil || p.cfg.Pool == nil {
		return nil, panelCatalogStatus{State: "no_account"}
	}
	if realm == "global" && !client.GlobalEnabled {
		return nil, panelCatalogStatus{State: "disabled"}
	}
	uids := p.cfg.Pool.AvailableUIDsForRealm(realm)
	if len(uids) == 0 {
		return nil, panelCatalogStatus{State: "no_account"}
	}
	account := p.cfg.Pool.AuthByUID(uids[0])
	if account == nil {
		return nil, panelCatalogStatus{State: "no_account"}
	}

	started := time.Now()
	var rows []map[string]any
	if realm == "global" {
		infos := client.FetchGlobalModelInfos(account)
		efforts, defaults := client.GlobalEffortSnapshot()
		for _, mi := range infos {
			rows = append(rows, panelModelEntry(realm, mi, efforts[mi.ID], defaults[mi.ID], client.HTTP))
		}
	} else if infos, err := client.FetchModels(account); err == nil {
		for _, mi := range infos {
			rows = append(rows, panelModelEntry(realm, mi, mi.Efforts, mi.DefaultEffort, client.HTTP))
		}
	}
	return snapshot.record(account, started, time.Now(), rows)
}

// 保留原有 models 字段和无可用目录时的 HTTP 状态；另附分域状态，
// 部分失败时仍展示成功分域。上游原始错误体不发给浏览器。
func (p *Panel) models(w http.ResponseWriter, r *http.Request) {
	cn, cnStatus := p.loadPanelCatalog("cn", &p.cnCatalog)
	global, globalStatus := p.loadPanelCatalog("global", &p.globalCatalog)
	out := make([]map[string]any, 0, len(cn)+len(global))
	out = append(out, cn...)
	out = append(out, global...)
	body := map[string]any{
		"ok":      len(out) > 0,
		"models":  out,
		"catalog": map[string]panelCatalogStatus{"cn": cnStatus, "global": globalStatus},
	}
	status := http.StatusOK
	if len(out) == 0 {
		status = http.StatusServiceUnavailable
		body["error"] = "没有可用账号：请检查账号池后再查询"
		if cnStatus.State == "upstream_unavailable" || globalStatus.State == "upstream_unavailable" {
			status = http.StatusBadGateway
			body["error"] = "未能读取上游模型目录"
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, body)
}

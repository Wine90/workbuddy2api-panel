package panel

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

type catalogRoundTripper func(*http.Request) (*http.Response, error)

func (f catalogRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestPanelCatalogRefresh(t *testing.T) {
	var mode atomic.Int32
	client := upstream.New()
	client.GlobalEnabled = true
	client.HTTP = &http.Client{Transport: catalogRoundTripper(func(r *http.Request) (*http.Response, error) {
		if mode.Load() == 1 {
			return nil, fmt.Errorf("upstream diagnostic must not appear in response")
		}
		id := "old"
		if mode.Load() == 2 {
			id = "new"
		}
		body := fmt.Sprintf(`{"code":0,"data":{"models":[{"id":%q,"credits":"x0.79","maxInputTokens":1000000,"maxOutputTokens":48000}],"agents":[{"name":"cli","models":[%q]}]}}`, id, id)
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	pl := pool.New("")
	pl.Add(&auth.Auth{UID: "first", AccessToken: "test"})
	p := New(Config{Pool: pl, Upstream: client})

	fetch := func(wantCode int) ([]map[string]any, map[string]panelCatalogStatus) {
		t.Helper()
		w := httptest.NewRecorder()
		p.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/models", nil))
		if w.Code != wantCode || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status/cache headers: %d %v: %s", w.Code, w.Header(), w.Body.String())
		}
		if strings.Contains(w.Body.String(), "upstream diagnostic") {
			t.Fatalf("raw diagnostic in response: %s", w.Body.String())
		}
		var result struct {
			Models  []map[string]any
			Catalog map[string]panelCatalogStatus
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Models, result.Catalog
	}

	mode.Store(1)
	rows, statuses := fetch(http.StatusBadGateway)
	if len(rows) != 0 || statuses["cn"].State != "upstream_unavailable" || statuses["global"].State != "no_account" {
		t.Fatalf("cold failure: %+v %+v", rows, statuses)
	}

	mode.Store(0)
	rows, statuses = fetch(http.StatusOK)
	if len(rows) != 1 || rows[0]["id"] != "cn:old" || rows[0]["credits"] != "x0.79" || statuses["cn"].State != "ok" || statuses["cn"].LastReadAt == nil {
		t.Fatalf("fresh result: %+v %+v", rows, statuses)
	}
	firstRead := *statuses["cn"].LastReadAt

	mode.Store(1)
	rows, statuses = fetch(http.StatusOK)
	if len(rows) != 1 || rows[0]["id"] != "cn:old" || rows[0]["catalog_stale"] != true || statuses["cn"].State != "stale" ||
		statuses["cn"].LastReadAt == nil || !statuses["cn"].LastReadAt.Equal(firstRead) {
		t.Fatalf("fallback result: %+v %+v", rows, statuses)
	}
	if _, ok := rows[0]["credits"]; ok {
		t.Fatalf("fallback must not expose stale rate: %+v", rows)
	}

	mode.Store(2)
	rows, statuses = fetch(http.StatusOK)
	if len(rows) != 1 || rows[0]["id"] != "cn:new" || rows[0]["catalog_stale"] != nil || statuses["cn"].State != "ok" {
		t.Fatalf("recovered result: %+v %+v", rows, statuses)
	}

	pl.Pause("first")
	rows, statuses = fetch(http.StatusServiceUnavailable)
	if len(rows) != 0 || statuses["cn"].State != "no_account" {
		t.Fatalf("paused account must not expose history: %+v %+v", rows, statuses)
	}
	pl.Add(&auth.Auth{UID: "second", AccessToken: "test"})
	mode.Store(1)
	rows, statuses = fetch(http.StatusBadGateway)
	if len(rows) != 0 || statuses["cn"].State != "upstream_unavailable" {
		t.Fatalf("different account must not reuse history: %+v %+v", rows, statuses)
	}
}

func TestPanelCatalogSnapshotProtectsRatesAndExpires(t *testing.T) {
	var snapshot panelCatalogSnapshot
	now := time.Now()
	account := &auth.Auth{}
	rows := []map[string]any{{
		"id": "cn:a", "credits": "x1.0", "promo_factor": 0, "promo_label": "限时免费",
		"promo_credits": "x0.0", "promo_note": "today",
	}}
	snapshot.record(account, now, now, rows)
	snapshot.record(account, now.Add(-time.Second), now.Add(time.Second), []map[string]any{{"id": "cn:older"}})
	history, status := snapshot.record(account, now.Add(time.Minute), now.Add(time.Minute), nil)
	if len(history) != 1 || status.State != "stale" || history[0]["id"] != "cn:a" || history[0]["catalog_stale"] != true {
		t.Fatalf("snapshot changed by old response: %+v %+v", history, status)
	}
	for key := range history[0] {
		if key == "credits" || strings.HasPrefix(key, "promo_") {
			t.Errorf("history contains stale pricing field %q", key)
		}
	}
	if rows[0]["credits"] != "x1.0" || rows[0]["catalog_stale"] != nil {
		t.Fatal("creating a snapshot changed the live response")
	}
	if got, status := snapshot.record(account, now.Add(panelCatalogHistoryTTL), now.Add(panelCatalogHistoryTTL), nil); len(got) != 0 || status.State != "upstream_unavailable" {
		t.Fatalf("expired snapshot returned: %+v %+v", got, status)
	}
}

func TestPanelCatalogPartialFailure(t *testing.T) {
	client := upstream.New()
	client.GlobalEnabled = true
	client.HTTP = &http.Client{Transport: catalogRoundTripper(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Hostname(), ".workbuddy.ai") {
			return nil, fmt.Errorf("CN endpoint unavailable")
		}
		body := `{"code":0,"data":{"models":[{"id":"global-model","maxInputTokens":1000000,"maxOutputTokens":48000}]}}`
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	pl := pool.New("")
	pl.Add(&auth.Auth{UID: "cn", AccessToken: "test-cn"})
	pl.Add(&auth.Auth{UID: "global", AccessToken: "test-global", Domain: "www.workbuddy.ai"})
	p := New(Config{Pool: pl, Upstream: client})

	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/models", nil))
	var result struct {
		Models  []map[string]any
		Catalog map[string]panelCatalogStatus
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || len(result.Models) != 1 || result.Models[0]["id"] != "global:global-model" ||
		result.Catalog["cn"].State != "upstream_unavailable" || result.Catalog["global"].State != "ok" {
		t.Fatalf("partial failure: %d %s", w.Code, w.Body.String())
	}
}

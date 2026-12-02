package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/testkit"
)

func TestSourceRunStatusInAPIAndAdminPage(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()

	aiID := mustCreateInterest(t, h, owner, map[string]any{"name": "AI", "slug": "ai", "visibility": "public"})

	okFeedURL := h.HandleExternalXML("/feeds/status-ok.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>状态跟踪测试资料</title>
  <link>https://example.com/status-ok-1</link>
  <description>正常入库的正文</description>
</item></channel></rss>`)

	failFeedURL := h.HandleExternal("/feeds/status-fail.xml", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream overloaded", http.StatusServiceUnavailable)
	})

	okSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "正常 RSS 信源",
		"kind":         "rss",
		"url":          okFeedURL,
		"tier":         1,
		"interest_ids": []int64{aiID},
	})
	failSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "故障 RSS 信源",
		"kind":         "rss",
		"url":          failFeedURL,
		"tier":         3,
		"interest_ids": []int64{aiID},
	})

	// Collect healthy source at 08:00.
	r1, b1 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", okSrcID), nil)
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 collecting healthy source, got %d: %s", r1.StatusCode, string(b1))
	}

	// Advance clock and collect failing source at 08:15.
	h.Clock.Advance(15 * time.Minute)
	r2, _ := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", failSrcID), nil)
	if r2.StatusCode == http.StatusOK {
		t.Fatalf("expected non-200 collecting failing source, got 200")
	}

	// Verify GET /admin/api/sources reports last_collected_at, last_inserted_count, last_error.
	listResp, listBody := h.DoJSON(owner, http.MethodGet, "/admin/api/sources", nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 listing sources, got %d", listResp.StatusCode)
	}
	var sources []domain.Source
	if err := json.Unmarshal(listBody, &sources); err != nil {
		t.Fatalf("unmarshal sources: %v", err)
	}
	byID := make(map[int64]domain.Source, len(sources))
	for _, src := range sources {
		byID[src.ID] = src
	}

	okSrc := byID[okSrcID]
	if okSrc.LastCollectedAt == nil || okSrc.LastCollectedAt.Format("2006-01-02 15:04") != "2026-12-02 08:00" {
		t.Fatalf("expected ok source last_collected_at at 2026-12-02 08:00, got %+v", okSrc.LastCollectedAt)
	}
	if okSrc.LastInsertedCount != 1 || okSrc.LastError != "" {
		t.Fatalf("expected ok source last_inserted_count=1 and empty last_error, got count=%d err=%q", okSrc.LastInsertedCount, okSrc.LastError)
	}

	failSrc := byID[failSrcID]
	if failSrc.LastCollectedAt == nil || failSrc.LastCollectedAt.Format("2006-01-02 15:04") != "2026-12-02 08:15" {
		t.Fatalf("expected fail source last_collected_at at 2026-12-02 08:15, got %+v", failSrc.LastCollectedAt)
	}
	if failSrc.LastInsertedCount != 0 || !strings.Contains(failSrc.LastError, "503") {
		t.Fatalf("expected fail source last_inserted_count=0 and 503 error, got count=%d err=%q", failSrc.LastInsertedCount, failSrc.LastError)
	}

	// Verify /admin SSR page renders last collected time, inserted count, and last error.
	adminResp, adminHTML := h.GetHTML(owner, "/admin")
	if adminResp.StatusCode != http.StatusOK {
		t.Fatalf("expected GET /admin 200, got %d", adminResp.StatusCode)
	}
	for _, want := range []string{"2026-12-02 08:00", "2026-12-02 08:15", "入库 1 条", "503"} {
		if !strings.Contains(adminHTML, want) {
			t.Fatalf("GET /admin missing expected run status fragment %q", want)
		}
	}
}

func TestWebListSourcePreviewCollectAndJinaReader(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()

	chinaID := mustCreateInterest(t, h, owner, map[string]any{"name": "中国新闻", "slug": "china", "visibility": "public"})

	listURL := h.HandleExternalHTML("/news/list", `<!doctype html>
<html><body>
  <header><a href="/home">首页导航</a></header>
  <ul class="news-list">
    <li><a href="/news/article-1?utm_source=list">政策发布：算力基础设施建设指南</a></li>
    <li><a href="/news/article-2">产业动态：新型储能并网规范落地</a></li>
  </ul>
</body></html>`)

	h.HandleExternalHTML("/news/article-1", `<!doctype html>
<html><head><title>政策发布</title></head><body>
  <nav>顶栏噪声菜单</nav>
  <script>console.log("secret_script_noise")</script>
  <style>.hidden { display:none; }</style>
  <article>
    <h1>政策发布：算力基础设施建设指南</h1>
    <p>第一段核心正文：全国一体化算力网加速推进。</p>
    <p>第二段补充条款：强调绿色供电与低时延互联。</p>
  </article>
  <footer>底部版权噪声</footer>
</body></html>`)

	h.HandleExternalHTML("/news/article-2", `<!doctype html>
<html><body>
  <main>
    <p>新型储能项目并网调度细则明确峰谷响应标准。</p>
  </main>
</body></html>`)

	// 1. Dry-run preview extracts links via CSS selector and clean article body, without persisting.
	prevResp, prevBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources/preview", map[string]any{
		"kind": "web_list",
		"url":  listURL,
		"config": map[string]any{
			"list_selector": ".news-list li a",
		},
	})
	if prevResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 preview web_list, got %d: %s", prevResp.StatusCode, string(prevBody))
	}
	var previewItems []domain.PreviewMaterial
	if err := json.Unmarshal(prevBody, &previewItems); err != nil {
		t.Fatalf("unmarshal web_list preview: %v", err)
	}
	if len(previewItems) != 2 {
		t.Fatalf("expected 2 preview items, got %d: %+v", len(previewItems), previewItems)
	}
	if previewItems[0].Title != "政策发布：算力基础设施建设指南" ||
		!strings.Contains(previewItems[0].Body, "全国一体化算力网加速推进") ||
		!strings.Contains(previewItems[0].Body, "绿色供电与低时延互联") {
		t.Fatalf("unexpected first preview item: %+v", previewItems[0])
	}
	for _, noise := range []string{"顶栏噪声菜单", "secret_script_noise", "底部版权噪声"} {
		if strings.Contains(previewItems[0].Body, noise) {
			t.Fatalf("extracted body leaked noise %q: %q", noise, previewItems[0].Body)
		}
	}

	// Verify preview persisted ZERO materials.
	_, matHTMLBefore := h.GetHTML(owner, "/materials")
	if strings.Contains(matHTMLBefore, "政策发布：算力基础设施建设指南") {
		t.Fatalf("web_list preview must not persist materials")
	}

	// 2. Direct collection (use_jina_reader=false) fetches directly without hitting /jina/.
	h.ResetExternalRequests()
	directSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "政策发布直连列表",
		"kind":         "web_list",
		"url":          listURL,
		"tier":         1,
		"interest_ids": []int64{chinaID},
		"config": map[string]any{
			"list_selector":   ".news-list li a",
			"use_jina_reader": false,
		},
	})

	c1, cb1 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", directSrcID), nil)
	if c1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 direct web_list collect, got %d: %s", c1.StatusCode, string(cb1))
	}
	var res1 domain.CollectResult
	_ = json.Unmarshal(cb1, &res1)
	if res1.Fetched != 2 || res1.Inserted != 2 || res1.Duplicate != 0 {
		t.Fatalf("expected fetched=2 inserted=2 duplicate=0, got %+v", res1)
	}
	for _, req := range h.ExternalRequests() {
		if strings.Contains(req, "/jina/") {
			t.Fatalf("direct web_list source must not call Jina Reader, saw %q", req)
		}
	}

	// Repeat collection is idempotent.
	c2, cb2 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", directSrcID), nil)
	if c2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 repeat collect, got %d", c2.StatusCode)
	}
	var res2 domain.CollectResult
	_ = json.Unmarshal(cb2, &res2)
	if res2.Inserted != 0 || res2.Duplicate != 2 {
		t.Fatalf("expected inserted=0 duplicate=2 on repeat web_list collect, got %+v", res2)
	}

	// 3. Jina Reader toggle (use_jina_reader=true) routes requests through configured Jina Reader base URL.
	spaListURL := h.HandleExternalHTML("/spa/list", `<html><body><div id="root">Loading JS...</div></body></html>`)
	spaArticleURL := h.ExternalMock.URL + "/spa/article-99"

	h.HandleExternalPrefix("/jina/", func(w http.ResponseWriter, r *http.Request) {
		target := strings.TrimPrefix(r.URL.RequestURI(), "/jina/")
		switch target {
		case spaListURL:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body><div class="spa-items"><a class="item-link" href="` + spaArticleURL + `">动态渲染专题：跨境支付新通道</a></div></body></html>`))
		case spaArticleURL:
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("Jina 远程渲染正文：多边央行数字货币桥进入试运行阶段。"))
		default:
			http.NotFound(w, r)
		}
	})

	h.ResetExternalRequests()
	jinaSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "动态站点 Jina 列表",
		"kind":         "web_list",
		"url":          spaListURL,
		"tier":         2,
		"interest_ids": []int64{chinaID},
		"config": map[string]any{
			"list_selector":   ".spa-items a.item-link",
			"use_jina_reader": true,
		},
	})

	cj, cbj := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", jinaSrcID), nil)
	if cj.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 jina web_list collect, got %d: %s", cj.StatusCode, string(cbj))
	}
	var resJ domain.CollectResult
	_ = json.Unmarshal(cbj, &resJ)
	if resJ.Fetched != 1 || resJ.Inserted != 1 {
		t.Fatalf("expected fetched=1 inserted=1 via Jina Reader, got %+v", resJ)
	}

	var sawJinaList, sawJinaArticle bool
	for _, req := range h.ExternalRequests() {
		if req == "GET /spa/list" {
			t.Fatalf("Jina-enabled source must not directly hit /spa/list")
		}
		if strings.Contains(req, "/jina/"+spaListURL) {
			sawJinaList = true
		}
		if strings.Contains(req, "/jina/"+spaArticleURL) {
			sawJinaArticle = true
		}
	}
	if !sawJinaList || !sawJinaArticle {
		t.Fatalf("expected Jina Reader calls for list and article, got requests: %v", h.ExternalRequests())
	}

	_, matHTMLAfter := h.GetHTML(owner, "/materials")
	for _, want := range []string{"政策发布：算力基础设施建设指南", "全国一体化算力网加速推进", "动态渲染专题：跨境支付新通道", "多边央行数字货币桥进入试运行阶段"} {
		if !strings.Contains(matHTMLAfter, want) {
			t.Fatalf("GET /materials missing expected web_list content %q", want)
		}
	}
}

func TestJSONAPISourcePreviewAndCollection(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()

	aiID := mustCreateInterest(t, h, owner, map[string]any{"name": "AI", "slug": "ai", "visibility": "public"})

	// 1. Nested object list JSON API.
	apiURL := h.HandleExternalJSON("/api/research.json", `{
  "data": {
    "entries": [
      {
        "headline": "开源代码模型推理延迟降低 45%",
        "meta": {"link": "https://example.com/json-1/?utm_campaign=api"},
        "summary": "<p>采用投机解码与 KV 量化结合方案。</p>",
        "published_at": "2026-12-02T07:10:00+08:00"
      },
      {
        "headline": "轻量化 SQLite 向量检索实测报告",
        "meta": {"link": "https://example.com/json-2"},
        "summary": "单机 2GB 内存无压运行。",
        "published_at": "2026-12-02T07:20:00+08:00"
      }
    ]
  }
}`)

	prevResp, prevBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources/preview", map[string]any{
		"kind": "json",
		"url":  apiURL,
		"config": map[string]any{
			"items_path":      "data.entries",
			"title_field":     "headline",
			"url_field":       "meta.link",
			"body_field":      "summary",
			"published_field": "published_at",
		},
	})
	if prevResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 preview json, got %d: %s", prevResp.StatusCode, string(prevBody))
	}
	var previewItems []domain.PreviewMaterial
	if err := json.Unmarshal(prevBody, &previewItems); err != nil {
		t.Fatalf("unmarshal json preview: %v", err)
	}
	if len(previewItems) != 2 {
		t.Fatalf("expected 2 json preview items, got %d", len(previewItems))
	}
	if previewItems[0].Title != "开源代码模型推理延迟降低 45%" ||
		previewItems[0].CanonicalURL != "https://example.com/json-1" ||
		!strings.Contains(previewItems[0].Body, "投机解码与 KV 量化结合方案") {
		t.Fatalf("unexpected json preview item: %+v", previewItems[0])
	}

	// Preview must not persist anything.
	_, matBefore := h.GetHTML(owner, "/materials")
	if strings.Contains(matBefore, "开源代码模型推理延迟降低 45%") {
		t.Fatalf("json preview must not persist materials")
	}

	srcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "研究快讯 JSON",
		"kind":         "json",
		"url":          apiURL,
		"tier":         3,
		"interest_ids": []int64{aiID},
		"config": map[string]any{
			"items_path":      "data.entries",
			"title_field":     "headline",
			"url_field":       "meta.link",
			"body_field":      "summary",
			"published_field": "published_at",
		},
	})

	c1, cb1 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if c1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 collect json source, got %d: %s", c1.StatusCode, string(cb1))
	}
	var res1 domain.CollectResult
	_ = json.Unmarshal(cb1, &res1)
	if res1.Fetched != 2 || res1.Inserted != 2 || res1.Duplicate != 0 {
		t.Fatalf("expected fetched=2 inserted=2 duplicate=0, got %+v", res1)
	}

	// Repeat collection must deduplicate.
	c2, cb2 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if c2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 repeat json collect, got %d", c2.StatusCode)
	}
	var res2 domain.CollectResult
	_ = json.Unmarshal(cb2, &res2)
	if res2.Inserted != 0 || res2.Duplicate != 2 {
		t.Fatalf("expected inserted=0 duplicate=2 on repeat json collect, got %+v", res2)
	}

	// 2. Hacker News style ID array + item_url_template detail JSON fetch.
	hnListURL := h.HandleExternalJSON("/hn/topstories.json", `[9001, 9002]`)
	h.HandleExternalJSON("/hn/item/9001.json", `{"id": 9001, "title": "Show HN: 纯 Go 单二进制资讯聚合站", "url": "https://example.com/hn-9001", "text": "单进程加 SQLite，常驻内存低于 150MB。", "time": 1796166000}`)
	h.HandleExternalJSON("/hn/item/9002.json", `{"id": 9002, "title": "Ask HN: 为什么边缘部署重回 SQLite", "url": "https://example.com/hn-9002", "text": "零网络跳数与简单备份策略。", "time": 1796169600}`)

	hnSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "Hacker News 热门",
		"kind":         "json",
		"url":          hnListURL,
		"tier":         3,
		"interest_ids": []int64{aiID},
		"config": map[string]any{
			"item_url_template": h.ExternalMock.URL + "/hn/item/{id}.json",
			"title_field":       "title",
			"url_field":         "url",
			"body_field":        "text",
			"published_field":   "time",
		},
	})

	chn, cbhn := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", hnSrcID), nil)
	if chn.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 collect HN json source, got %d: %s", chn.StatusCode, string(cbhn))
	}
	var resHN domain.CollectResult
	_ = json.Unmarshal(cbhn, &resHN)
	if resHN.Fetched != 2 || resHN.Inserted != 2 || resHN.Duplicate != 0 {
		t.Fatalf("expected HN fetched=2 inserted=2 duplicate=0, got %+v", resHN)
	}

	_, matAfter := h.GetHTML(owner, "/materials")
	for _, want := range []string{"开源代码模型推理延迟降低 45%", "Show HN: 纯 Go 单二进制资讯聚合站", "单进程加 SQLite"} {
		if !strings.Contains(matAfter, want) {
			t.Fatalf("GET /materials missing expected JSON content %q", want)
		}
	}
}

func TestExternalPushAuthAndIdempotentDedup(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	aiID := mustCreateInterest(t, h, owner, map[string]any{"name": "AI", "slug": "ai", "visibility": "public"})

	// 1. Preview push payload without persistence.
	prevResp, prevBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources/preview", map[string]any{
		"kind": "push",
		"materials": []map[string]any{
			{
				"title": "试抓外部推送样本",
				"url":   "https://example.com/push-preview/?utm_source=test",
				"body":  "<p>试抓正文</p>",
			},
		},
	})
	if prevResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 preview push, got %d: %s", prevResp.StatusCode, string(prevBody))
	}
	var previewItems []domain.PreviewMaterial
	_ = json.Unmarshal(prevBody, &previewItems)
	if len(previewItems) != 1 || previewItems[0].CanonicalURL != "https://example.com/push-preview" {
		t.Fatalf("unexpected push preview: %+v", previewItems)
	}

	// 2. Create push source (no URL required; auto-generates push_token).
	createResp, createBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", map[string]any{
		"name":         "站主脚本推送",
		"kind":         "push",
		"tier":         2,
		"daily_limit":  3,
		"interest_ids": []int64{aiID},
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 creating push source, got %d: %s", createResp.StatusCode, string(createBody))
	}
	var pushSrc domain.Source
	if err := json.Unmarshal(createBody, &pushSrc); err != nil {
		t.Fatalf("unmarshal push source: %v", err)
	}
	if pushSrc.PushToken == "" {
		t.Fatalf("expected auto-generated push_token for push source, got empty")
	}

	doPush := func(token string, payload any) (*http.Response, []byte) {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal push payload: %v", err)
		}
		req, err := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(string(raw)))
		if err != nil {
			t.Fatalf("new push request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := guest.Do(req)
		if err != nil {
			t.Fatalf("POST /api/push: %v", err)
		}
		defer resp.Body.Close()
		var buf strings.Builder
		_, _ = buf.Write([]byte{})
		bodyBytes := make([]byte, 0)
		tmp := make([]byte, 4096)
		for {
			n, rerr := resp.Body.Read(tmp)
			if n > 0 {
				bodyBytes = append(bodyBytes, tmp[:n]...)
			}
			if rerr != nil {
				break
			}
		}
		return resp, bodyBytes
	}

	// 3. Missing token -> 401.
	noAuthResp, _ := doPush("", map[string]any{"title": "未鉴权推送", "url": "https://example.com/no-auth", "body": "x"})
	if noAuthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing push token, got %d", noAuthResp.StatusCode)
	}

	// 4. Invalid token -> 401.
	badAuthResp, _ := doPush("invalid-token-xyz", map[string]any{"title": "错误令牌", "url": "https://example.com/bad-auth", "body": "x"})
	if badAuthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid push token, got %d", badAuthResp.StatusCode)
	}

	// 5. Valid token pushes material -> persisted and deduplicated on repeat.
	okResp, okBody := doPush(pushSrc.PushToken, map[string]any{
		"title":        "脚本推送：自建推理集群基准测试",
		"url":          "https://example.com/push-1/?utm_source=cron",
		"body":         "<p>实测单机双卡吞吐提升 2.4 倍。</p>",
		"published_at": "2026-12-02T07:40:00+08:00",
	})
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 valid push, got %d: %s", okResp.StatusCode, string(okBody))
	}
	var res1 domain.CollectResult
	_ = json.Unmarshal(okBody, &res1)
	if res1.SourceID != pushSrc.ID || res1.Fetched != 1 || res1.Inserted != 1 || res1.Duplicate != 0 {
		t.Fatalf("unexpected first push result: %+v", res1)
	}

	// Duplicate by canonical URL & duplicate by content fingerprint + 2 new items + 1 over daily_limit (limit=3).
	batchResp, batchBody := doPush(pushSrc.PushToken, map[string]any{
		"materials": []map[string]any{
			{"title": "改标题但同规范链接", "url": "https://example.com/push-1#anchor", "body": "不同正文"},
			{"title": "脚本推送：自建推理集群基准测试", "url": "https://mirror.example.org/push-1-copy", "body": "实测单机双卡吞吐提升 2.4 倍。"},
			{"title": "批量推送新资料二", "url": "https://example.com/push-2", "body": "第二条正文"},
			{"title": "批量推送新资料三", "url": "https://example.com/push-3", "body": "第三条正文"},
			{"title": "超限推送资料四", "url": "https://example.com/push-4", "body": "超过每日上限3条不应入库"},
		},
	})
	if batchResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 batch push, got %d: %s", batchResp.StatusCode, string(batchBody))
	}
	var res2 domain.CollectResult
	_ = json.Unmarshal(batchBody, &res2)
	if res2.Fetched != 5 || res2.Inserted != 2 || res2.Duplicate != 2 || res2.SkippedByLimit != 1 {
		t.Fatalf("expected fetched=5 inserted=2 duplicate=2 skipped_by_limit=1, got %+v", res2)
	}

	// Verify /materials shows pushed materials and NOT the over-limit item or preview item.
	_, guestHTML := h.GetHTML(guest, "/materials")
	for _, want := range []string{"脚本推送：自建推理集群基准测试", "批量推送新资料二", "批量推送新资料三"} {
		if !strings.Contains(guestHTML, want) {
			t.Fatalf("GET /materials missing pushed material %q", want)
		}
	}
	for _, forbid := range []string{"试抓外部推送样本", "超限推送资料四"} {
		if strings.Contains(guestHTML, forbid) {
			t.Fatalf("GET /materials must not contain %q", forbid)
		}
	}

	// 6. Disabling push source invalidates its token.
	updResp, _ := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/sources/%d", pushSrc.ID), map[string]any{
		"name":         pushSrc.Name,
		"kind":         "push",
		"tier":         2,
		"daily_limit":  3,
		"enabled":      false,
		"push_token":   pushSrc.PushToken,
		"interest_ids": []int64{aiID},
	})
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 disabling push source, got %d", updResp.StatusCode)
	}
	disabledPushResp, _ := doPush(pushSrc.PushToken, map[string]any{"title": "停用后推送", "url": "https://example.com/disabled-push", "body": "x"})
	if disabledPushResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when pushing to disabled source, got %d", disabledPushResp.StatusCode)
	}
}

func TestRSSFullTextEnrichment(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()

	aiID := mustCreateInterest(t, h, owner, map[string]any{"name": "AI", "slug": "ai", "visibility": "public"})

	articleURL := h.HandleExternalHTML("/articles/rss-full-1", `<!doctype html>
<html><body>
  <nav>导航噪声</nav>
  <article>
    <h1>深度拆解：轻量级推理框架内存优化</h1>
    <p>完整原文第一段：通过预分配缓冲区将峰值内存压低至 380MB。</p>
    <p>完整原文第二段：同时保持 P99 响应稳定。</p>
  </article>
  <footer>页脚噪声</footer>
</body></html>`)

	summaryFeedURL := h.HandleExternalXML("/feeds/summary-only.xml", fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>深度拆解：轻量级推理框架内存优化</title>
  <link>%s</link>
  <description>仅含简短摘要，请点击原文阅读全文。</description>
</item></channel></rss>`, articleURL))

	// 1. Preview with fetch_full_text=false keeps summary and does NOT request article page.
	h.ResetExternalRequests()
	pOff, pbOff := h.DoJSON(owner, http.MethodPost, "/admin/api/sources/preview", map[string]any{
		"kind":   "rss",
		"url":    summaryFeedURL,
		"config": map[string]any{"fetch_full_text": false},
	})
	if pOff.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 preview rss without full text, got %d: %s", pOff.StatusCode, string(pbOff))
	}
	var offItems []domain.PreviewMaterial
	_ = json.Unmarshal(pbOff, &offItems)
	if len(offItems) != 1 || !strings.Contains(offItems[0].Body, "仅含简短摘要") {
		t.Fatalf("expected summary body when fetch_full_text=false, got %+v", offItems)
	}
	for _, req := range h.ExternalRequests() {
		if strings.Contains(req, "/articles/rss-full-1") {
			t.Fatalf("must not fetch article page when fetch_full_text=false, saw %q", req)
		}
	}

	// 2. Preview with fetch_full_text=true fetches article and extracts clean full text without persisting.
	h.ResetExternalRequests()
	pOn, pbOn := h.DoJSON(owner, http.MethodPost, "/admin/api/sources/preview", map[string]any{
		"kind":   "rss",
		"url":    summaryFeedURL,
		"config": map[string]any{"fetch_full_text": true},
	})
	if pOn.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 preview rss with full text, got %d: %s", pOn.StatusCode, string(pbOn))
	}
	var onItems []domain.PreviewMaterial
	_ = json.Unmarshal(pbOn, &onItems)
	if len(onItems) != 1 || !strings.Contains(onItems[0].Body, "峰值内存压低至 380MB") || strings.Contains(onItems[0].Body, "导航噪声") {
		t.Fatalf("expected clean full text body in preview, got %+v", onItems)
	}

	// 3. Formal collect with fetch_full_text=true stores full text; repeat collect skips refetching article.
	srcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "摘要 RSS 原文补抓源",
		"kind":         "rss",
		"url":          summaryFeedURL,
		"tier":         1,
		"interest_ids": []int64{aiID},
		"config":       map[string]any{"fetch_full_text": true},
	})

	h.ResetExternalRequests()
	c1, cb1 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if c1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 collecting full-text RSS, got %d: %s", c1.StatusCode, string(cb1))
	}
	var res1 domain.CollectResult
	_ = json.Unmarshal(cb1, &res1)
	if res1.Inserted != 1 {
		t.Fatalf("expected inserted=1, got %+v", res1)
	}

	_, matHTML := h.GetHTML(owner, "/materials")
	if !strings.Contains(matHTML, "峰值内存压低至 380MB") {
		t.Fatalf("expected /materials to display enriched full-text body")
	}

	h.ResetExternalRequests()
	c2, cb2 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if c2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 repeat full-text RSS collect, got %d", c2.StatusCode)
	}
	var res2 domain.CollectResult
	_ = json.Unmarshal(cb2, &res2)
	if res2.Inserted != 0 || res2.Duplicate != 1 {
		t.Fatalf("expected inserted=0 duplicate=1 on repeat, got %+v", res2)
	}
	for _, req := range h.ExternalRequests() {
		if strings.Contains(req, "/articles/rss-full-1") {
			t.Fatalf("repeat collect of already-stored item must not refetch article page, saw %q", req)
		}
	}
}

func TestResponseSizeCapAndConcurrencyLimit(t *testing.T) {
	h := testkit.NewHarness(t,
		testkit.WithMaxResponseBody(2048),
		testkit.WithMaxFetchConcurrency(2),
	)
	owner := h.LoginAsOwner()

	aiID := mustCreateInterest(t, h, owner, map[string]any{"name": "AI", "slug": "ai", "visibility": "public"})

	// 1. Oversize list/feed page must be rejected without blowing memory budget.
	oversizeBody := "<html><body>" + strings.Repeat("超长异常页面内容填充", 2000) + "</body></html>"
	oversizeURL := h.HandleExternalHTML("/oversize/list", oversizeBody)

	oversizeSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "异常大页面信源",
		"kind":         "web_list",
		"url":          oversizeURL,
		"tier":         3,
		"interest_ids": []int64{aiID},
		"config":       map[string]any{"list_selector": "a"},
	})

	respOver, bodyOver := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", oversizeSrcID), nil)
	if respOver.StatusCode == http.StatusOK {
		t.Fatalf("expected oversize page collect to fail, got 200: %s", string(bodyOver))
	}
	if !strings.Contains(string(bodyOver), "limit") {
		t.Fatalf("expected error mentioning limit, got: %s", string(bodyOver))
	}

	// Verify oversize article page linked from normal list page is also rejected.
	oversizeArticleURL := h.HandleExternalHTML("/oversize/article", oversizeBody)
	normalListURL := h.HandleExternalHTML("/oversize/normal-list", fmt.Sprintf(`<html><body><ul class="items"><li><a href="%s">超大正文页</a></li></ul></body></html>`, oversizeArticleURL))
	overArticleSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "超大正文页信源",
		"kind":         "web_list",
		"url":          normalListURL,
		"tier":         3,
		"interest_ids": []int64{aiID},
		"config":       map[string]any{"list_selector": ".items li a"},
	})
	respOverArt, bodyOverArt := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", overArticleSrcID), nil)
	if respOverArt.StatusCode == http.StatusOK {
		t.Fatalf("expected oversize article page collect to fail, got 200: %s", string(bodyOverArt))
	}

	// Verify last_error was persisted for oversize source.
	listResp, listBody := h.DoJSON(owner, http.MethodGet, "/admin/api/sources", nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 listing sources, got %d", listResp.StatusCode)
	}
	var srcs []domain.Source
	_ = json.Unmarshal(listBody, &srcs)
	foundOverErr := false
	for _, s := range srcs {
		if s.ID == oversizeSrcID && strings.Contains(s.LastError, "limit") {
			foundOverErr = true
		}
	}
	if !foundOverErr {
		t.Fatalf("expected oversize source to record last_error mentioning limit")
	}

	// 2. Concurrent fetches across 6 sources must never exceed configured MaxFetchConcurrency=2.
	var inFlight int32
	var maxInFlight int32
	sourceIDs := make([]int64, 0, 6)
	for i := 1; i <= 6; i++ {
		idx := i
		feedURL := h.HandleExternal(fmt.Sprintf("/slow/feed-%d.xml", idx), func(w http.ResponseWriter, r *http.Request) {
			cur := atomic.AddInt32(&inFlight, 1)
			for {
				prev := atomic.LoadInt32(&maxInFlight)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxInFlight, prev, cur) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)

			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><item><title>并发测试资料 %d</title><link>https://example.com/conc-%d</link><description>正文 %d</description></item></channel></rss>`, idx, idx, idx)
		})
		sid := mustCreateSource(t, h, owner, map[string]any{
			"name":         fmt.Sprintf("慢速信源-%d", idx),
			"kind":         "rss",
			"url":          feedURL,
			"tier":         3,
			"interest_ids": []int64{aiID},
		})
		sourceIDs = append(sourceIDs, sid)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(sourceIDs))
	for _, sid := range sourceIDs {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", id), nil)
			if resp.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("collect source %d failed: %d %s", id, resp.StatusCode, string(body))
			}
		}(sid)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	observedMax := atomic.LoadInt32(&maxInFlight)
	if observedMax > 2 {
		t.Fatalf("concurrency limit breached: observed %d simultaneous external fetches, cap is 2", observedMax)
	}
	if observedMax < 2 {
		t.Fatalf("expected concurrency up to 2, observed only %d", observedMax)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestSchedulerIntervalsDailyLimitAndAdminStatus(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()

	aiID := mustCreateInterest(t, h, owner, map[string]any{"name": "AI", "slug": "ai", "visibility": "public"})

	var hitsA, hitsB, hitsC, hitsD atomic.Int32

	feedA := h.HandleExternal("/sched/a.xml", func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item><title>限额测试资料一号</title><link>https://example.com/sched-a-1</link><description>正文一</description></item>
  <item><title>限额测试资料二号</title><link>https://example.com/sched-a-2</link><description>正文二</description></item>
  <item><title>限额测试资料三号</title><link>https://example.com/sched-a-3</link><description>正文三</description></item>
  <item><title>限额测试资料四号</title><link>https://example.com/sched-a-4</link><description>正文四</description></item>
</channel></rss>`))
	})

	feedB := h.HandleExternal("/sched/b.json", func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`[{"title":"长间隔 JSON 资料","url":"https://example.com/sched-b-1","body":"每小时巡检一次"}]`))
	})

	feedC := h.HandleExternal("/sched/c.xml", func(w http.ResponseWriter, r *http.Request) {
		hitsC.Add(1)
		http.Error(w, "upstream broken", http.StatusInternalServerError)
	})

	feedD := h.HandleExternal("/sched/d.xml", func(w http.ResponseWriter, r *http.Request) {
		hitsD.Add(1)
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><item><title>停用信源资料</title><link>https://example.com/sched-d-1</link></item></channel></rss>`))
	})

	srcAID := mustCreateSource(t, h, owner, map[string]any{
		"name":                   "高频限额信源 A",
		"kind":                   "rss",
		"url":                    feedA,
		"tier":                   1,
		"fetch_interval_minutes": 30,
		"daily_limit":            2,
		"interest_ids":           []int64{aiID},
	})
	srcBID := mustCreateSource(t, h, owner, map[string]any{
		"name":                   "长间隔信源 B",
		"kind":                   "json",
		"url":                    feedB,
		"tier":                   3,
		"fetch_interval_minutes": 60,
		"daily_limit":            10,
		"config":                 map[string]any{"title_field": "title", "url_field": "url", "body_field": "body"},
		"interest_ids":           []int64{aiID},
	})
	srcCID := mustCreateSource(t, h, owner, map[string]any{
		"name":                   "异常报错信源 C",
		"kind":                   "rss",
		"url":                    feedC,
		"tier":                   3,
		"fetch_interval_minutes": 30,
		"daily_limit":            5,
		"interest_ids":           []int64{aiID},
	})
	_ = mustCreateSource(t, h, owner, map[string]any{
		"name":                   "已停用信源 D",
		"kind":                   "rss",
		"url":                    feedD,
		"tier":                   3,
		"enabled":                false,
		"fetch_interval_minutes": 10,
		"daily_limit":            5,
		"interest_ids":           []int64{aiID},
	})

	getSourceMap := func() map[int64]domain.Source {
		resp, body := h.DoJSON(owner, http.MethodGet, "/admin/api/sources", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /admin/api/sources failed: %d", resp.StatusCode)
		}
		var list []domain.Source
		_ = json.Unmarshal(body, &list)
		m := make(map[int64]domain.Source, len(list))
		for _, s := range list {
			m[s.ID] = s
		}
		return m
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.App.StartScheduler(ctx, 15*time.Millisecond)

	// 1. Initial automatic run at 2026-12-02 08:00.
	waitUntil(t, 2*time.Second, "initial scheduler run for A, B, C", func() bool {
		m := getSourceMap()
		return m[srcAID].LastCollectedAt != nil && m[srcBID].LastCollectedAt != nil && m[srcCID].LastCollectedAt != nil
	})

	if hitsD.Load() != 0 {
		t.Fatalf("disabled source D must never be fetched by scheduler, got %d hits", hitsD.Load())
	}
	m0 := getSourceMap()
	if m0[srcAID].LastInsertedCount != 2 {
		t.Fatalf("expected source A daily_limit=2 to insert only 2 items, got %d", m0[srcAID].LastInsertedCount)
	}
	if !strings.Contains(m0[srcCID].LastError, "500") {
		t.Fatalf("expected source C to record 500 error, got %q", m0[srcCID].LastError)
	}

	_, matDay1 := h.GetHTML(owner, "/materials")
	if !strings.Contains(matDay1, "限额测试资料一号") || !strings.Contains(matDay1, "限额测试资料二号") {
		t.Fatalf("expected first 2 materials from source A to be persisted")
	}
	if strings.Contains(matDay1, "限额测试资料三号") || strings.Contains(matDay1, "限额测试资料四号") {
		t.Fatalf("source A exceeded daily_limit=2 on day 1")
	}

	// 2. Advance +35m (08:35): A & C are due (30m interval), B is NOT due (60m interval).
	// Source A has already hit daily_limit=2 for 2026-12-02, so 0 additional items may be inserted today.
	h.Clock.Advance(35 * time.Minute)
	waitUntil(t, 2*time.Second, "second scheduler run for A and C at 08:35", func() bool {
		m := getSourceMap()
		return m[srcAID].LastCollectedAt != nil && m[srcAID].LastCollectedAt.Format("15:04") == "08:35" &&
			m[srcCID].LastCollectedAt != nil && m[srcCID].LastCollectedAt.Format("15:04") == "08:35"
	})
	if hitsB.Load() != 1 {
		t.Fatalf("source B (60m interval) must not trigger at +35m, got %d hits", hitsB.Load())
	}
	_, matDay1Later := h.GetHTML(owner, "/materials")
	if strings.Contains(matDay1Later, "限额测试资料三号") {
		t.Fatalf("source A must stay capped at daily_limit=2 within same Asia/Shanghai day")
	}

	// 3. Advance +30m (09:05): B is now due (65m >= 60m).
	h.Clock.Advance(30 * time.Minute)
	waitUntil(t, 2*time.Second, "source B second run at 09:05", func() bool {
		return hitsB.Load() >= 2
	})

	// 4. Advance to next Asia/Shanghai calendar day (2026-12-03 08:00):
	// Source A's daily quota resets and remaining 2 materials are inserted.
	h.Clock.Set(time.Date(2026, 12, 3, 8, 0, 0, 0, h.Clock.Now().Location()))
	waitUntil(t, 2*time.Second, "next-day scheduler run for source A", func() bool {
		m := getSourceMap()
		return m[srcAID].LastCollectedAt != nil && m[srcAID].LastCollectedAt.Format("2006-01-02") == "2026-12-03"
	})
	mNext := getSourceMap()
	if mNext[srcAID].LastInsertedCount != 2 {
		t.Fatalf("expected source A to insert remaining 2 items on next day, got %d", mNext[srcAID].LastInsertedCount)
	}
	_, matDay2 := h.GetHTML(owner, "/materials")
	if !strings.Contains(matDay2, "限额测试资料三号") || !strings.Contains(matDay2, "限额测试资料四号") {
		t.Fatalf("expected remaining items 3 & 4 after daily quota reset on 2026-12-03")
	}

	// 5. Verify /admin page displays status & multi-kind UI controls.
	adminResp, adminHTML := h.GetHTML(owner, "/admin")
	if adminResp.StatusCode != http.StatusOK {
		t.Fatalf("expected GET /admin 200, got %d", adminResp.StatusCode)
	}
	for _, want := range []string{
		"高频限额信源 A",
		"2026-12-03 08:00:00",
		"入库 2 条",
		"异常报错信源 C",
		"500",
		"网页列表",
		"JSON 接口",
		"外部推送",
	} {
		if !strings.Contains(adminHTML, want) {
			t.Fatalf("GET /admin missing expected content %q", want)
		}
	}
}

func TestReviewRegressionGuards(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	aiID := mustCreateInterest(t, h, owner, map[string]any{"name": "AI", "slug": "ai", "visibility": "public"})

	// 1. Invalid push token with malformed JSON must return 401 (auth before body decode).
	badReq, _ := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader("{not-valid-json"))
	badReq.Header.Set("Authorization", "Bearer bad-token")
	badResp, err := guest.Do(badReq)
	if err != nil {
		t.Fatalf("POST /api/push invalid token: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid token even with malformed JSON, got %d", badResp.StatusCode)
	}

	// 2. Duplicate push_token must be rejected with 409 Conflict.
	sharedToken := "unique-fixed-push-token-123"
	pushSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "推送源甲",
		"kind":         "push",
		"tier":         2,
		"daily_limit":  3,
		"push_token":   sharedToken,
		"interest_ids": []int64{aiID},
	})
	dupResp, dupBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", map[string]any{
		"name":         "推送源乙",
		"kind":         "push",
		"tier":         2,
		"push_token":   sharedToken,
		"interest_ids": []int64{aiID},
	})
	if dupResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for duplicate push_token, got %d: %s", dupResp.StatusCode, string(dupBody))
	}

	// 3. Concurrent POST /api/push calls must strictly respect daily_limit=3.
	var wg sync.WaitGroup
	var totalInserted atomic.Int32
	for i := 1; i <= 8; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := fmt.Sprintf(`{"title":"并发推送 %d","url":"https://example.com/cpush-%d","body":"正文 %d"}`, idx, idx, idx)
			req, _ := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+sharedToken)
			resp, err := guest.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var res domain.CollectResult
				if json.NewDecoder(resp.Body).Decode(&res) == nil {
					totalInserted.Add(int32(res.Inserted))
				}
			}
		}()
	}
	wg.Wait()
	if got := totalInserted.Load(); got != 3 {
		t.Fatalf("concurrent push exceeded or missed daily_limit=3: totalInserted=%d", got)
	}

	// 4. Attempting to pull a push source returns 400 and does NOT clobber its last_error.
	pullPushResp, _ := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", pushSrcID), nil)
	if pullPushResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 pulling push source, got %d", pullPushResp.StatusCode)
	}
	_, listRaw := h.DoJSON(owner, http.MethodGet, "/admin/api/sources", nil)
	var srcs []domain.Source
	_ = json.Unmarshal(listRaw, &srcs)
	for _, s := range srcs {
		if s.ID == pushSrcID && s.LastError != "" {
			t.Fatalf("pulling push source must not clobber last_error, got %q", s.LastError)
		}
	}

	// 5. web_list skips mailto:/tel: links and isolates a single 404 article without starving healthy items.
	goodArticle := h.HandleExternalHTML("/mixed/good", `<html><body><article><p>健康资料正文内容。</p></article></body></html>`)
	mixedList := h.HandleExternalHTML("/mixed/list", fmt.Sprintf(`<html><body><ul class="l">
	  <li><a href="mailto:test@example.com">联系邮箱</a></li>
	  <li><a href="tel:123456">联系电话</a></li>
	  <li><a href="/mixed/missing-404">损坏链接</a></li>
	  <li><a href="%s">健康资料标题</a></li>
	</ul></body></html>`, goodArticle))
	mixedSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "容错网页列表",
		"kind":         "web_list",
		"url":          mixedList,
		"tier":         3,
		"interest_ids": []int64{aiID},
		"config":       map[string]any{"list_selector": ".l li a"},
	})
	mResp, mBody := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", mixedSrcID), nil)
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for partial-success web_list, got %d: %s", mResp.StatusCode, string(mBody))
	}
	var mRes domain.CollectResult
	_ = json.Unmarshal(mBody, &mRes)
	if mRes.Inserted != 1 {
		t.Fatalf("expected healthy item to be inserted despite 404 sibling, got %+v", mRes)
	}

	// 6. JSON item_url_template stops fetching detail endpoints once daily_limit is reached.
	var detailFetches atomic.Int32
	hnIDs := h.HandleExternalJSON("/hn-cap/ids.json", `[1, 2, 3, 4, 5]`)
	h.HandleExternalPrefix("/hn-cap/item/", func(w http.ResponseWriter, r *http.Request) {
		n := detailFetches.Add(1)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		fmt.Fprintf(w, `{"title":"限额详情 %d","url":"https://example.com/hn-cap-%d","text":"正文 %d"}`, n, n, n)
	})
	hnCapSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "限额 JSON 详情源",
		"kind":         "json",
		"url":          hnIDs,
		"tier":         3,
		"daily_limit":  2,
		"interest_ids": []int64{aiID},
		"config": map[string]any{
			"item_url_template": h.ExternalMock.URL + "/hn-cap/item/{id}.json",
			"title_field":       "title",
			"url_field":         "url",
			"body_field":        "text",
		},
	})
	capResp, capBody := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", hnCapSrcID), nil)
	if capResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 collecting capped JSON source, got %d: %s", capResp.StatusCode, string(capBody))
	}
	if got := detailFetches.Load(); got != 2 {
		t.Fatalf("expected JSON detail fetches to stop at daily_limit=2, got %d fetches", got)
	}
}

package app_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/testkit"
)

func TestStartupSQLiteWALAndRestart(t *testing.T) {
	h := testkit.NewHarness(t)

	mode, err := h.App.JournalMode()
	if err != nil {
		t.Fatalf("JournalMode returned error: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("expected SQLite journal_mode=wal, got %q", mode)
	}

	client := h.NewClient()
	resp, body := h.GetHTML(client, "/healthz")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected GET /healthz 200, got %d (%s)", resp.StatusCode, body)
	}

	// Verify idempotent startup and migration on restart against the same SQLite file.
	h.Restart()

	modeAfter, err := h.App.JournalMode()
	if err != nil {
		t.Fatalf("JournalMode after restart error: %v", err)
	}
	if !strings.EqualFold(modeAfter, "wal") {
		t.Fatalf("expected journal_mode=wal after restart, got %q", modeAfter)
	}
}

func TestOwnerAuthAndAccessControl(t *testing.T) {
	h := testkit.NewHarness(t)
	guest := h.NewClient()

	// 1. Unauthenticated access to admin page & API must be rejected.
	resp, body := h.GetHTML(guest, "/admin")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/login" {
		t.Fatalf("expected guest GET /admin redirect to /admin/login, got %d loc=%q body=%s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	apiResp, _ := h.DoJSON(guest, http.MethodGet, "/admin/api/interests", nil)
	if apiResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected guest GET /admin/api/interests 401, got %d", apiResp.StatusCode)
	}

	// 2. Wrong password must be rejected without setting a session cookie.
	badForm := url.Values{"password": {"wrong-password"}}
	badResp, err := guest.Post(h.Server.URL+"/admin/login", "application/x-www-form-urlencoded", strings.NewReader(badForm.Encode()))
	if err != nil {
		t.Fatalf("POST wrong login: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected wrong password 401, got %d", badResp.StatusCode)
	}
	for _, c := range badResp.Cookies() {
		if c.Name == "yao_hot_session" && c.Value != "" {
			t.Fatalf("wrong password must not issue session cookie, got %+v", c)
		}
	}

	// 3. Correct password sets HttpOnly signed cookie and grants access.
	owner := h.NewClient()
	goodForm := url.Values{"password": {h.AdminPassword}}
	goodResp, err := owner.Post(h.Server.URL+"/admin/login", "application/x-www-form-urlencoded", strings.NewReader(goodForm.Encode()))
	if err != nil {
		t.Fatalf("POST valid login: %v", err)
	}
	goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected valid login 303, got %d", goodResp.StatusCode)
	}
	var sessionCookie *http.Cookie
	for _, c := range goodResp.Cookies() {
		if c.Name == "yao_hot_session" {
			sessionCookie = c
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly || sessionCookie.Value == "" {
		t.Fatalf("expected HttpOnly yao_hot_session cookie, got %+v", sessionCookie)
	}

	adminResp, adminBody := h.GetHTML(owner, "/admin")
	if adminResp.StatusCode != http.StatusOK || !strings.Contains(adminBody, "关注领域") {
		t.Fatalf("expected authenticated GET /admin 200 with admin UI, got %d", adminResp.StatusCode)
	}
	apiOK, _ := h.DoJSON(owner, http.MethodGet, "/admin/api/interests", nil)
	if apiOK.StatusCode != http.StatusOK {
		t.Fatalf("expected authenticated GET /admin/api/interests 200, got %d", apiOK.StatusCode)
	}

	// 4. Tampered cookie must be rejected.
	tamperedReq, _ := http.NewRequest(http.MethodGet, h.Server.URL+"/admin/api/interests", nil)
	tamperedReq.AddCookie(&http.Cookie{Name: "yao_hot_session", Value: sessionCookie.Value + "tampered"})
	tamperedResp, err := h.NewClient().Do(tamperedReq)
	if err != nil {
		t.Fatalf("tampered request: %v", err)
	}
	tamperedResp.Body.Close()
	if tamperedResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected tampered cookie 401, got %d", tamperedResp.StatusCode)
	}

	// 5. Logout invalidates client session.
	logoutResp, err := owner.Post(h.Server.URL+"/admin/logout", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatalf("POST /admin/logout: %v", err)
	}
	logoutResp.Body.Close()
	afterLogout, _ := h.DoJSON(owner, http.MethodGet, "/admin/api/interests", nil)
	if afterLogout.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", afterLogout.StatusCode)
	}

	// 6. Session expires deterministically when FakeClock advances past TTL.
	owner2 := h.LoginAsOwner()
	h.Clock.Advance(8 * 24 * time.Hour)
	expiredResp, _ := h.DoJSON(owner2, http.MethodGet, "/admin/api/interests", nil)
	if expiredResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected expired session 401, got %d", expiredResp.StatusCode)
	}
}

func TestInterestCRUDDefaultsAndDisable(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()

	// 1. Create interest omitting visibility -> MUST default to private (私密).
	createResp, createBody := h.DoJSON(owner, http.MethodPost, "/admin/api/interests", map[string]any{
		"name":             "财经",
		"slug":             "finance",
		"selection_mode":   "per_item",
		"selection_prompt": "重点关注央行与监管政策变动、核心财报与产业链结构变化",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  76,
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 creating interest, got %d: %s", createResp.StatusCode, string(createBody))
	}
	var created domain.Interest
	if err := json.Unmarshal(createBody, &created); err != nil {
		t.Fatalf("unmarshal created interest: %v", err)
	}
	if created.ID == 0 || created.Visibility != domain.VisibilityPrivate || !created.Enabled {
		t.Fatalf("expected default visibility=private and enabled=true, got %+v", created)
	}
	if created.SelectionMode != domain.SelectionModePerItem || created.ThresholdTier1 != 60 || created.ThresholdTier2 != 65 || created.ThresholdTier3 != 76 {
		t.Fatalf("unexpected created interest fields: %+v", created)
	}

	// 2. Edit interest: switch visibility to public, mode to heat_driven, thresholds, and disable.
	updateResp, updateBody := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/interests/%d", created.ID), map[string]any{
		"name":             "国际新闻",
		"slug":             "world",
		"visibility":       "public",
		"selection_mode":   "heat_driven",
		"selection_prompt": "关注地缘政治与全球性事件",
		"threshold_tier1":  55,
		"threshold_tier2":  60,
		"threshold_tier3":  68,
		"enabled":          false,
	})
	if updateResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 updating interest, got %d: %s", updateResp.StatusCode, string(updateBody))
	}
	var updated domain.Interest
	if err := json.Unmarshal(updateBody, &updated); err != nil {
		t.Fatalf("unmarshal updated interest: %v", err)
	}
	if updated.Name != "国际新闻" || updated.Slug != "world" || updated.Visibility != domain.VisibilityPublic ||
		updated.SelectionMode != domain.SelectionModeHeatDriven || updated.ThresholdTier1 != 55 || updated.Enabled {
		t.Fatalf("unexpected updated interest: %+v", updated)
	}

	// 3. Verify persistence across full restart.
	h.Restart()
	owner = h.LoginAsOwner()

	listResp, listBody := h.DoJSON(owner, http.MethodGet, "/admin/api/interests", nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 listing interests after restart, got %d", listResp.StatusCode)
	}
	var listed []domain.Interest
	if err := json.Unmarshal(listBody, &listed); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != created.ID || listed[0].Enabled {
		t.Fatalf("expected 1 persisted disabled interest, got %+v", listed)
	}

	// 4. Delete interest.
	delResp, delBody := h.DoJSON(owner, http.MethodDelete, fmt.Sprintf("/admin/api/interests/%d", created.ID), nil)
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 deleting interest, got %d: %s", delResp.StatusCode, string(delBody))
	}
	listResp2, listBody2 := h.DoJSON(owner, http.MethodGet, "/admin/api/interests", nil)
	if listResp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 listing after delete, got %d", listResp2.StatusCode)
	}
	var afterDel []domain.Interest
	_ = json.Unmarshal(listBody2, &afterDel)
	if len(afterDel) != 0 {
		t.Fatalf("expected 0 interests after delete, got %+v", afterDel)
	}
}

func TestRSSSourceMountingAndDryRunPreview(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()

	// Create two interests: AI (public) and 财经 (private).
	aiID := mustCreateInterest(t, h, owner, map[string]any{"name": "AI", "slug": "ai", "visibility": "public"})
	finID := mustCreateInterest(t, h, owner, map[string]any{"name": "财经", "slug": "finance", "visibility": "private"})

	feedURL := h.HandleExternalXML("/feeds/shared.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <title>Shared Tech &amp; Finance Feed</title>
    <item>
      <title>OpenAI 发布企业算力定价新方案</title>
      <link>https://example.com/posts/pricing/?utm_source=rss#top</link>
      <pubDate>Wed, 02 Dec 2026 07:30:00 +0800</pubDate>
      <content:encoded><![CDATA[<p>首段正文内容：按吞吐量阶梯降价 30%。</p><p>第二段补充细节。</p>]]></content:encoded>
    </item>
  </channel>
</rss>`)

	// 1. Dry-run preview (试抓) before saving source -> returns parsed items & body, persists nothing.
	prevResp, prevBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources/preview", map[string]any{
		"kind": "rss",
		"url":  feedURL,
	})
	if prevResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 preview, got %d: %s", prevResp.StatusCode, string(prevBody))
	}
	var previewItems []domain.PreviewMaterial
	if err := json.Unmarshal(prevBody, &previewItems); err != nil {
		t.Fatalf("unmarshal preview: %v", err)
	}
	if len(previewItems) != 1 {
		t.Fatalf("expected 1 preview item, got %d", len(previewItems))
	}
	if previewItems[0].Title != "OpenAI 发布企业算力定价新方案" ||
		previewItems[0].CanonicalURL != "https://example.com/posts/pricing" ||
		!strings.Contains(previewItems[0].Body, "按吞吐量阶梯降价 30%") {
		t.Fatalf("unexpected preview item: %+v", previewItems[0])
	}

	// Verify dry-run persisted ZERO materials into /materials.
	matResp, matHTML := h.GetHTML(owner, "/materials")
	if matResp.StatusCode != http.StatusOK {
		t.Fatalf("expected GET /materials 200, got %d", matResp.StatusCode)
	}
	if strings.Contains(matHTML, "OpenAI 发布企业算力定价新方案") {
		t.Fatalf("dry-run preview must not persist materials to DB")
	}

	// 1b. Reject creating a source with zero mounted interests.
	emptyResp, _ := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", map[string]any{
		"name":         "无挂载信源",
		"kind":         "rss",
		"url":          feedURL,
		"tier":         1,
		"interest_ids": []int64{},
	})
	if emptyResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when creating source with empty interest_ids, got %d", emptyResp.StatusCode)
	}

	// 2. Create RSS source mounted to BOTH interests with tier 1.
	srcResp, srcBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", map[string]any{
		"name":         "综合一手信源",
		"kind":         "rss",
		"url":          feedURL,
		"tier":         1,
		"interest_ids": []int64{aiID, finID},
	})
	if srcResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 creating source, got %d: %s", srcResp.StatusCode, string(srcBody))
	}
	var src domain.Source
	if err := json.Unmarshal(srcBody, &src); err != nil {
		t.Fatalf("unmarshal source: %v", err)
	}
	if src.ID == 0 || src.Tier != domain.SourceTierOfficial || len(src.InterestIDs) != 2 {
		t.Fatalf("unexpected created source: %+v", src)
	}

	// 2b. Verify /admin SSR page renders edit/disable/delete controls for interests, edit controls & mounted interests for sources, and body preview.
	adminResp, adminHTML := h.GetHTML(owner, "/admin")
	if adminResp.StatusCode != http.StatusOK {
		t.Fatalf("expected GET /admin 200, got %d", adminResp.StatusCode)
	}
	for _, want := range []string{"编辑关注领域", "停用", "删除", "编辑信源", "综合一手信源", "item.body"} {
		if !strings.Contains(adminHTML, want) {
			t.Fatalf("GET /admin missing expected UI element %q", want)
		}
	}

	// 3. Reject updating a source to empty interest_ids.
	badUpdResp, _ := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/sources/%d", src.ID), map[string]any{
		"name":         "综合媒体信源",
		"kind":         "rss",
		"url":          feedURL,
		"tier":         3,
		"enabled":      true,
		"interest_ids": []int64{},
	})
	if badUpdResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when updating source with empty interest_ids, got %d", badUpdResp.StatusCode)
	}

	// 4. Edit source: change tier to 3 and mount to only AI.
	updResp, updBody := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/sources/%d", src.ID), map[string]any{
		"name":         "综合媒体信源",
		"kind":         "rss",
		"url":          feedURL,
		"tier":         3,
		"enabled":      true,
		"interest_ids": []int64{aiID},
	})
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 updating source, got %d: %s", updResp.StatusCode, string(updBody))
	}
	var updSrc domain.Source
	_ = json.Unmarshal(updBody, &updSrc)
	if updSrc.Name != "综合媒体信源" || updSrc.Tier != domain.SourceTierMedia || len(updSrc.InterestIDs) != 1 || updSrc.InterestIDs[0] != aiID {
		t.Fatalf("unexpected updated source: %+v", updSrc)
	}
}

func mustCreateInterest(t *testing.T, h *testkit.Harness, owner *http.Client, payload map[string]any) int64 {
	t.Helper()
	resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/interests", payload)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("mustCreateInterest failed %d: %s", resp.StatusCode, string(body))
	}
	var it domain.Interest
	if err := json.Unmarshal(body, &it); err != nil {
		t.Fatalf("unmarshal interest: %v", err)
	}
	return it.ID
}

func mustCreateSource(t *testing.T, h *testkit.Harness, owner *http.Client, payload map[string]any) int64 {
	t.Helper()
	resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", payload)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("mustCreateSource failed %d: %s", resp.StatusCode, string(body))
	}
	var src domain.Source
	if err := json.Unmarshal(body, &src); err != nil {
		t.Fatalf("unmarshal source: %v", err)
	}
	return src.ID
}

func TestRSSCollectionAndIdempotentDedup(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()

	aiID := mustCreateInterest(t, h, owner, map[string]any{"name": "AI", "slug": "ai", "visibility": "public"})

	currentFeed := `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>AI Research Atom</title>
  <entry>
    <title>Anthropic 开源智能体沙箱协议</title>
    <link href="https://example.com/agent-sandbox" rel="alternate" />
    <published>2026-12-02T06:50:00+08:00</published>
    <content>确定性回放工具调用轨迹，排障耗时下降 68%。</content>
  </entry>
  <entry>
    <title>SQLite FTS5 单机检索压测实录</title>
    <link href="https://example.com/sqlite-bench" rel="alternate" />
    <published>2026-12-02T05:20:00+08:00</published>
    <summary>2GB 内存 VPS 稳定 140MB 常驻内存。</summary>
  </entry>
</feed>`

	feedURL := h.HandleExternal("/feeds/atom.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
		_, _ = w.Write([]byte(currentFeed))
	})

	srcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "AI 官方博客",
		"kind":         "rss",
		"url":          feedURL,
		"tier":         1,
		"interest_ids": []int64{aiID},
	})

	// 1. First collection inserts 2 materials.
	r1, b1 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 collect, got %d: %s", r1.StatusCode, string(b1))
	}
	var res1 domain.CollectResult
	if err := json.Unmarshal(b1, &res1); err != nil {
		t.Fatalf("unmarshal collect result: %v", err)
	}
	if res1.Fetched != 2 || res1.Inserted != 2 || res1.Duplicate != 0 {
		t.Fatalf("expected fetched=2 inserted=2 duplicate=0, got %+v", res1)
	}

	// 2. Re-collecting identical feed inserts 0 (all duplicates).
	r2, b2 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 second collect, got %d: %s", r2.StatusCode, string(b2))
	}
	var res2 domain.CollectResult
	_ = json.Unmarshal(b2, &res2)
	if res2.Inserted != 0 || res2.Duplicate != 2 {
		t.Fatalf("expected inserted=0 duplicate=2 on repeat, got %+v", res2)
	}

	// 3. Tracking-param URL variant (same canonical URL) + relocated URL with identical content (same fingerprint) + 1 brand new item.
	currentFeed = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>AI Research Atom</title>
  <entry>
    <title>Anthropic 开源智能体沙箱协议（修订标题）</title>
    <link href="https://example.com/agent-sandbox/?utm_source=hn#section-1" rel="alternate" />
    <published>2026-12-02T06:50:00+08:00</published>
    <content>完全不同的摘要文字，但规范链接相同。</content>
  </entry>
  <entry>
    <title>SQLite FTS5 单机检索压测实录</title>
    <link href="https://mirror.example.org/repost/sqlite-bench" rel="alternate" />
    <published>2026-12-02T05:20:00+08:00</published>
    <summary>2GB 内存 VPS 稳定 140MB 常驻内存。</summary>
  </entry>
  <entry>
    <title>全新开源向量压缩算法发布</title>
    <link href="https://example.com/new-vector-quant" rel="alternate" />
    <published>2026-12-02T07:55:00+08:00</published>
    <summary>在 14 天滑窗召回下保持 99% 精度。</summary>
  </entry>
</feed>`

	r3, b3 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if r3.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 third collect, got %d: %s", r3.StatusCode, string(b3))
	}
	var res3 domain.CollectResult
	_ = json.Unmarshal(b3, &res3)
	if res3.Fetched != 3 || res3.Inserted != 1 || res3.Duplicate != 2 {
		t.Fatalf("expected fetched=3 inserted=1 duplicate=2, got %+v", res3)
	}

	// 4. Two distinct linkless entries must BOTH insert (nullable canonical_url) and deduplicate on repeat by content fingerprint.
	currentFeed = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>AI Research Atom</title>
  <entry>
    <title>无链接快讯甲</title>
    <published>2026-12-02T08:01:00+08:00</published>
    <summary>第一条没有外链的正文内容。</summary>
  </entry>
  <entry>
    <title>无链接快讯乙</title>
    <published>2026-12-02T08:02:00+08:00</published>
    <summary>第二条没有外链的正文内容。</summary>
  </entry>
</feed>`

	r4, b4 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if r4.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 fourth collect, got %d: %s", r4.StatusCode, string(b4))
	}
	var res4 domain.CollectResult
	_ = json.Unmarshal(b4, &res4)
	if res4.Fetched != 2 || res4.Inserted != 2 || res4.Duplicate != 0 {
		t.Fatalf("expected 2 distinct linkless items to both insert, got %+v", res4)
	}

	r5, b5 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if r5.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 fifth collect, got %d: %s", r5.StatusCode, string(b5))
	}
	var res5 domain.CollectResult
	_ = json.Unmarshal(b5, &res5)
	if res5.Fetched != 2 || res5.Inserted != 0 || res5.Duplicate != 2 {
		t.Fatalf("expected linkless items to deduplicate on repeat via fingerprint, got %+v", res5)
	}
}

func TestAllMaterialsHTMLAndVisibilityIsolation(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	// Create 3 interests: AI (public enabled), 财经 (private enabled), 停用公开领域 (public disabled).
	aiID := mustCreateInterest(t, h, owner, map[string]any{"name": "AI", "slug": "ai", "visibility": "public"})
	finID := mustCreateInterest(t, h, owner, map[string]any{"name": "绝密财经", "slug": "finance", "visibility": "private"})
	disabledPubID := mustCreateInterest(t, h, owner, map[string]any{"name": "停用领域", "slug": "old-pub", "visibility": "public", "enabled": false})

	pubFeedURL := h.HandleExternalXML("/feeds/pub.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>公开领域专属资料：开源推理引擎发布</title>
  <link>https://example.com/public-only</link>
  <description>公开可见的正文说明</description>
</item></channel></rss>`)

	privFeedURL := h.HandleExternalXML("/feeds/priv.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>私密领域专属资料：内部宏观跟踪纪要</title>
  <link>https://example.com/private-only</link>
  <description>绝不可向访客泄露的私密正文</description>
</item></channel></rss>`)

	sharedFeedURL := h.HandleExternalXML("/feeds/shared-multi.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>跨领域共享资料：算力出口规则更新</title>
  <link>https://example.com/shared-multi</link>
  <description>同时服务多个方向的跨领域原文内容</description>
</item></channel></rss>`)

	disabledFeedURL := h.HandleExternalXML("/feeds/disabled-pub.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>已停用公开领域的资料</title>
  <link>https://example.com/disabled-pub</link>
  <description>停用领域下的资料不应对访客展示</description>
</item></channel></rss>`)

	sPub := mustCreateSource(t, h, owner, map[string]any{"name": "AI 一手源", "kind": "rss", "url": pubFeedURL, "tier": 1, "interest_ids": []int64{aiID}})
	sPriv := mustCreateSource(t, h, owner, map[string]any{"name": "财经私密源", "kind": "rss", "url": privFeedURL, "tier": 1, "interest_ids": []int64{finID}})
	sShared := mustCreateSource(t, h, owner, map[string]any{"name": "综合共享源", "kind": "rss", "url": sharedFeedURL, "tier": 3, "interest_ids": []int64{aiID, finID}})
	sDisabled := mustCreateSource(t, h, owner, map[string]any{"name": "停用领域源", "kind": "rss", "url": disabledFeedURL, "tier": 3, "interest_ids": []int64{disabledPubID}})

	for _, sid := range []int64{sPub, sPriv, sShared, sDisabled} {
		resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", sid), nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("collect source %d failed: %d %s", sid, resp.StatusCode, string(body))
		}
	}

	// 1. Visitor (访客) sees SSR HTML with public & shared materials, ZERO private material and ZERO private interest name.
	guestResp, guestHTML := h.GetHTML(guest, "/materials")
	if guestResp.StatusCode != http.StatusOK {
		t.Fatalf("expected guest GET /materials 200, got %d", guestResp.StatusCode)
	}
	if ct := guestResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("expected text/html response, got %q", ct)
	}
	if !strings.Contains(guestHTML, "公开领域专属资料：开源推理引擎发布") {
		t.Fatalf("guest should see public-only material")
	}
	if !strings.Contains(guestHTML, "跨领域共享资料：算力出口规则更新") {
		t.Fatalf("guest should see shared material belonging to public interest")
	}
	if strings.Contains(guestHTML, "私密领域专属资料：内部宏观跟踪纪要") || strings.Contains(guestHTML, "绝不可向访客泄露的私密正文") {
		t.Fatalf("SECURITY LEAK: guest saw private-only material!")
	}
	if strings.Contains(guestHTML, "绝密财经") {
		t.Fatalf("SECURITY LEAK: guest HTML leaked private interest name!")
	}
	if strings.Contains(guestHTML, "已停用公开领域的资料") {
		t.Fatalf("guest should not see material from disabled interest")
	}

	// 2. Owner (站主) sees ALL collected materials including private-only material and private interest name.
	ownerResp, ownerHTML := h.GetHTML(owner, "/materials")
	if ownerResp.StatusCode != http.StatusOK {
		t.Fatalf("expected owner GET /materials 200, got %d", ownerResp.StatusCode)
	}
	for _, want := range []string{
		"公开领域专属资料：开源推理引擎发布",
		"私密领域专属资料：内部宏观跟踪纪要",
		"跨领域共享资料：算力出口规则更新",
		"绝密财经",
	} {
		if !strings.Contains(ownerHTML, want) {
			t.Fatalf("owner GET /materials missing expected content %q", want)
		}
	}
}

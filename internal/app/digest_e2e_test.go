package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/testkit"
)

func TestDailyDigestScheduledAt0800ShanghaiZeroLLMCalls(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	aiID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "AI",
		"slug":            "ai",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"threshold_tier2": 65,
		"threshold_tier3": 76,
	})

	feedURL := h.HandleExternalXML("/feeds/digest-s1.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Open-Source Reasoning Engine Cuts Latency 5x</title>
    <link>https://example.com/reasoning-engine</link>
    <description>A new open-source reasoning engine reduces inference latency by 5x on commodity GPUs.</description>
  </item>
</channel></rss>`)
	srcID := mustCreateSource(t, h, owner, map[string]any{
		"name":                   "AI Daily Feed",
		"kind":                   "rss",
		"url":                    feedURL,
		"tier":                   1,
		"fetch_interval_minutes": 1440,
		"interest_ids":           []int64{aiID},
	})
	resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("collect failed: %d %s", resp.StatusCode, string(body))
	}

	matID := mustFindMaterialIDByTitle(t, h, owner, "Open-Source Reasoning Engine")
	cResp, cBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": matID,
		"interest_id": aiID,
		"action":      "force_select",
		"score":       88,
		"note":        "高质量开源推理引擎发布",
	})
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("force_select failed: %d %s", cResp.StatusCode, string(cBody))
	}

	// Move to 07:59 Asia/Shanghai on 2026-12-03 (1 minute before 08:00 publish time).
	h.Clock.Set(time.Date(2026, 12, 3, 7, 59, 0, 0, clock.ShanghaiLocation))
	h.ResetExternalRequests()

	schedCtx, cancelSched := context.WithCancel(context.Background())
	defer cancelSched()
	h.App.StartScheduler(schedCtx, 15*time.Millisecond)

	// Wait a couple ticks and verify 2026-12-03 digest is NOT generated before 08:00.
	time.Sleep(60 * time.Millisecond)
	preResp, _ := h.GetHTML(guest, "/digest/2026-12-03")
	if preResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 before 08:00 Asia/Shanghai, got %d", preResp.StatusCode)
	}

	// Verify removed public JSON digest APIs are not exposed (Spec #1 out of scope).
	for _, removedPath := range []string{"/api/digests", "/api/digests/latest", "/api/digests/2026-12-03"} {
		r, _ := h.DoJSON(guest, http.MethodGet, removedPath, nil)
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for removed public JSON API %s, got %d", removedPath, r.StatusCode)
		}
	}

	// Advance clock to exactly 08:00 Asia/Shanghai and wait for auto-generation.
	h.Clock.Set(time.Date(2026, 12, 3, 8, 0, 0, 0, clock.ShanghaiLocation))
	digestHTML := waitForDigestDateHTML(t, h, guest, "2026-12-03", 2*time.Second)

	if !strings.Contains(digestHTML, "2026-12-03") {
		t.Fatalf("expected digest date 2026-12-03 in HTML")
	}
	if !strings.Contains(digestHTML, "定时出刊") {
		t.Fatalf("expected scheduled trigger badge 定时出刊 in HTML")
	}
	if !strings.Contains(digestHTML, `/interests/ai`) || !strings.Contains(digestHTML, "Open-Source Reasoning Engine Cuts Latency 5x") {
		t.Fatalf("expected AI column and item in scheduled digest HTML")
	}

	// Verify ZERO LLM / external requests were made during digest generation.
	for _, req := range h.ExternalRequests() {
		if strings.Contains(req, "/v1/") || strings.Contains(req, "chat/completions") || strings.Contains(req, "embeddings") {
			t.Fatalf("expected 0 LLM calls during digest generation, saw %q", req)
		}
	}
	_, budgetRaw := h.DoJSON(owner, http.MethodGet, "/admin/api/budget", nil)
	var budget domain.BudgetStatus
	if err := json.Unmarshal(budgetRaw, &budget); err != nil {
		t.Fatalf("unmarshal budget: %v", err)
	}
	for _, st := range budget.StepBreakdown {
		if st.Calls != 0 {
			t.Fatalf("expected 0 model calls across all steps, got step=%s calls=%d", st.Step, st.Calls)
		}
	}

	// Verify latest & archive HTML pages render for both guest and owner.
	for _, tc := range []struct {
		name   string
		client *http.Client
		path   string
	}{
		{"guest latest", guest, "/digest"},
		{"guest date", guest, "/digest/2026-12-03"},
		{"guest archive", guest, "/digests"},
		{"owner latest", owner, "/digest"},
		{"owner date", owner, "/digest/2026-12-03"},
		{"owner archive", owner, "/digests"},
	} {
		r, html := h.GetHTML(tc.client, tc.path)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("%s GET %s expected 200, got %d", tc.name, tc.path, r.StatusCode)
		}
		if !strings.Contains(html, "2026-12-03") {
			t.Fatalf("%s GET %s missing digest date 2026-12-03", tc.name, tc.path)
		}
		if tc.path != "/digests" && !strings.Contains(html, "Open-Source Reasoning Engine Cuts Latency 5x") {
			t.Fatalf("%s GET %s missing digest item title", tc.name, tc.path)
		}
	}
}

func mustFindMaterialIDByTitle(t *testing.T, h *testkit.Harness, owner *http.Client, substr string) int64 {
	t.Helper()
	resp, raw := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/api/diagnostics failed: %d %s", resp.StatusCode, string(raw))
	}
	var diags []domain.MaterialDiagnostic
	if err := json.Unmarshal(raw, &diags); err != nil {
		t.Fatalf("unmarshal diagnostics: %v", err)
	}
	for _, d := range diags {
		if strings.Contains(d.Material.Title, substr) {
			return d.Material.ID
		}
	}
	t.Fatalf("material containing %q not found in diagnostics", substr)
	return 0
}

func waitForDigestDateHTML(t *testing.T, h *testkit.Harness, client *http.Client, date string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, html := h.GetHTML(client, "/digest/"+date)
		if resp.StatusCode == http.StatusOK {
			return html
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for daily digest %s", date)
	return ""
}

// extractDigestColumnSections maps interest slug -> HTML chunk of that column on /digest/{date}.
func extractDigestColumnSections(html string) map[string]string {
	out := make(map[string]string)
	parts := strings.Split(html, `<div class="card bento-column">`)
	for _, part := range parts[1:] {
		idx := strings.Index(part, `href="/interests/`)
		if idx < 0 {
			continue
		}
		rest := part[idx+len(`href="/interests/`):]
		end := strings.IndexByte(rest, '"')
		if end <= 0 {
			continue
		}
		out[rest[:end]] = part
	}
	return out
}

func mustSplitToNewEvent(t *testing.T, h *testkit.Harness, owner *http.Client, materialID int64, title string) int64 {
	t.Helper()
	resp, raw := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/split", map[string]any{
		"material_id": materialID,
		"event_title": title,
		"note":        "test event setup",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("split material %d failed: %d %s", materialID, resp.StatusCode, string(raw))
	}
	var res domain.EventSplitResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("unmarshal split result: %v", err)
	}
	return res.NewEvent.ID
}

func mustMoveToEvent(t *testing.T, h *testkit.Harness, owner *http.Client, materialID, targetEventID int64, relation string) {
	t.Helper()
	resp, raw := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/move", map[string]any{
		"material_id":     materialID,
		"target_event_id": targetEventID,
		"relation":        relation,
		"note":            "test event relation",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("move material %d to event %d (%s) failed: %d %s", materialID, targetEventID, relation, resp.StatusCode, string(raw))
	}
}

func mustForceSelect(t *testing.T, h *testkit.Harness, owner *http.Client, materialID, interestID int64, score float64) {
	t.Helper()
	resp, raw := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": materialID,
		"interest_id": interestID,
		"action":      "force_select",
		"score":       score,
		"note":        "test digest selection",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("force_select mat=%d interest=%d failed: %d %s", materialID, interestID, resp.StatusCode, string(raw))
	}
}

func TestDailyDigestCrossDomainDedupAndOwnerGuestVisibilityIsolation(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 11, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	aiID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "AI", "slug": "ai", "visibility": "public", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76,
	})
	finID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "财经", "slug": "finance", "visibility": "public", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76,
	})
	privID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "绝密内参", "slug": "secret-brief", "visibility": "private", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76,
	})

	feedURL := h.HandleExternalXML("/feeds/digest-s2.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Central Bank Approves AI Clearing Network</title>
    <link>https://example.com/e1-a</link>
    <description>Central bank approves AI-powered interbank clearing network with major capital market impact.</description>
  </item>
  <item>
    <title>Interbank AI Clearing Rollout Confirmed</title>
    <link>https://example.com/e1-b</link>
    <description>Second report confirming the same interbank AI clearing rollout.</description>
  </item>
  <item>
    <title>Semiconductor Export Controls Reshuffle Cloud Supply</title>
    <link>https://example.com/e2</link>
    <description>New semiconductor export controls affect both AI compute clusters and confidential portfolio strategy.</description>
  </item>
  <item>
    <title>Confidential Internal Portfolio Memo</title>
    <link>https://example.com/e3-private</link>
    <description>Private-only internal strategy memo that must never leak to guests.</description>
  </item>
</channel></rss>`)

	srcID := mustCreateSource(t, h, owner, map[string]any{
		"name": "Global Wire", "kind": "rss", "url": feedURL, "tier": 1,
		"interest_ids": []int64{aiID, finID, privID},
	})
	resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("collect failed: %d %s", resp.StatusCode, string(body))
	}

	m1a := mustFindMaterialIDByTitle(t, h, owner, "Central Bank Approves AI Clearing Network")
	m1b := mustFindMaterialIDByTitle(t, h, owner, "Interbank AI Clearing Rollout Confirmed")
	m2 := mustFindMaterialIDByTitle(t, h, owner, "Semiconductor Export Controls Reshuffle Cloud Supply")
	m3 := mustFindMaterialIDByTitle(t, h, owner, "Confidential Internal Portfolio Memo")

	// Group m1a + m1b into Event E1 (SAME_OCCURRENCE), m2 into Event E2, m3 into Event E3.
	e1 := mustSplitToNewEvent(t, h, owner, m1a, "央行批准AI清算网络")
	mustMoveToEvent(t, h, owner, m1b, e1, "SAME_OCCURRENCE")
	e2 := mustSplitToNewEvent(t, h, owner, m2, "芯片出口管制重塑算力供应")
	e3 := mustSplitToNewEvent(t, h, owner, m3, "绝密内部组合纪要")

	// E1 selected in AI (78) and Finance (86) -> must appear ONLY ONCE in Finance (86 > 78).
	mustForceSelect(t, h, owner, m1a, aiID, 78)
	mustForceSelect(t, h, owner, m1b, finID, 86)

	// E2 selected in Private (92) and AI (81):
	// - Owner edition: appears ONLY in Private (92 > 81).
	// - Guest edition: appears in AI (81), with ZERO private interest leakage!
	mustForceSelect(t, h, owner, m2, privID, 92)
	mustForceSelect(t, h, owner, m2, aiID, 81)

	// E3 selected ONLY in Private (95) -> Owner sees it; Guest never sees it.
	mustForceSelect(t, h, owner, m3, privID, 95)

	// Generate 2026-12-03 digest via 08:00 clock advance + manual or scheduled trigger.
	h.Clock.Set(time.Date(2026, 12, 3, 8, 0, 0, 0, clock.ShanghaiLocation))
	genResp, genBody := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{"date": "2026-12-03"})
	if genResp.StatusCode != http.StatusOK {
		t.Fatalf("generate digest failed: %d %s", genResp.StatusCode, string(genBody))
	}

	// 1. Verify Owner edition via POST /admin/api/digests/generate response AND /digest/2026-12-03 HTML.
	var ownerDigest domain.DailyDigest
	if err := json.Unmarshal(genBody, &ownerDigest); err != nil {
		t.Fatalf("unmarshal generated owner digest: %v", err)
	}
	if ownerDigest.Scope != domain.DigestScopeOwner || ownerDigest.TotalItems != 3 {
		t.Fatalf("owner digest expected scope=owner total=3, got scope=%s total=%d", ownerDigest.Scope, ownerDigest.TotalItems)
	}
	ownerEventCol := make(map[int64]string)
	for _, col := range ownerDigest.Columns {
		for _, item := range col.Items {
			if prev, dup := ownerEventCol[item.EventID]; dup {
				t.Fatalf("event %d appeared twice in owner digest: %s and %s", item.EventID, prev, col.InterestSlug)
			}
			ownerEventCol[item.EventID] = col.InterestSlug
		}
	}
	if ownerEventCol[e1] != "finance" {
		t.Fatalf("owner digest expected E1 in finance (86 > 78), got %q", ownerEventCol[e1])
	}
	if ownerEventCol[e2] != "secret-brief" {
		t.Fatalf("owner digest expected E2 in secret-brief (92 > 81), got %q", ownerEventCol[e2])
	}
	if ownerEventCol[e3] != "secret-brief" {
		t.Fatalf("owner digest expected E3 in secret-brief, got %q", ownerEventCol[e3])
	}

	// 2. Verify Guest edition via /digest/2026-12-03 HTML (column placement + zero private leakage).
	htmlResp, guestHTML := h.GetHTML(guest, "/digest/2026-12-03")
	if htmlResp.StatusCode != http.StatusOK {
		t.Fatalf("guest GET /digest/2026-12-03 expected 200, got %d", htmlResp.StatusCode)
	}
	if strings.Contains(guestHTML, "绝密内参") || strings.Contains(guestHTML, "secret-brief") || strings.Contains(guestHTML, "Confidential Internal Portfolio Memo") {
		t.Fatalf("guest HTML leaked private interest or content")
	}
	guestCols := extractDigestColumnSections(guestHTML)
	if len(guestCols) != 2 {
		t.Fatalf("guest digest expected 2 public columns (ai + finance), got %d", len(guestCols))
	}
	if !strings.Contains(guestCols["finance"], fmt.Sprintf("/events/%d", e1)) || strings.Contains(guestCols["ai"], fmt.Sprintf("/events/%d", e1)) {
		t.Fatalf("guest digest expected E1 only in finance column")
	}
	if !strings.Contains(guestCols["ai"], fmt.Sprintf("/events/%d", e2)) || !strings.Contains(guestCols["ai"], "Semiconductor Export Controls Reshuffle Cloud Supply") {
		t.Fatalf("guest digest expected E2 in ai column (public fallback when private scored higher)")
	}
	if strings.Contains(guestHTML, fmt.Sprintf("/events/%d", e3)) {
		t.Fatalf("guest digest must not contain private-only E3")
	}
}

func TestDailyDigestNoRepeatWithoutProgressAndSameStoryReInclusion(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	aiID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "AI", "slug": "ai", "visibility": "public", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76,
	})
	finID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "财经", "slug": "finance", "visibility": "public", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76,
	})

	// Day 1 (2026-12-02 10:00): Initial event report M1 selected in AI.
	feedDay1 := h.HandleExternalXML("/feeds/digest-day1.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Nova Lab Launches Open Frontier Model v1</title>
    <link>https://example.com/nova-v1</link>
    <description>Nova Lab officially launches its open frontier model v1 with reproducible benchmarks.</description>
  </item>
</channel></rss>`)
	src1 := mustCreateSource(t, h, owner, map[string]any{
		"name": "Day1 Wire", "kind": "rss", "url": feedDay1, "tier": 1,
		"interest_ids": []int64{aiID, finID},
	})
	if r, b := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", src1), nil); r.StatusCode != http.StatusOK {
		t.Fatalf("collect day1 failed: %d %s", r.StatusCode, string(b))
	}
	m1 := mustFindMaterialIDByTitle(t, h, owner, "Nova Lab Launches Open Frontier Model v1")
	ev1 := mustSplitToNewEvent(t, h, owner, m1, "Nova 开源前沿模型 v1 发布")
	mustForceSelect(t, h, owner, m1, aiID, 85)

	// Publish Day 1 digest (2026-12-03 08:00).
	h.Clock.Set(time.Date(2026, 12, 3, 8, 0, 0, 0, clock.ShanghaiLocation))
	if r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{"date": "2026-12-03"}); r.StatusCode != http.StatusOK {
		t.Fatalf("generate 2026-12-03 failed: %d %s", r.StatusCode, string(b))
	}
	d1HTML := waitForDigestDateHTML(t, h, guest, "2026-12-03", time.Second)
	if !strings.Contains(d1HTML, fmt.Sprintf("/events/%d", ev1)) || strings.Contains(d1HTML, "新进展跟进") {
		t.Fatalf("day1 digest expected 1 non-follow-up item for ev1")
	}

	// Day 2 (2026-12-03 14:00): Same-occurrence echo M2 (NOT SAME_STORY) arrives and is selected in Finance.
	h.Clock.Set(time.Date(2026, 12, 3, 14, 0, 0, 0, clock.ShanghaiLocation))
	feedDay2 := h.HandleExternalXML("/feeds/digest-day2.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Recap of Nova Lab Model v1 Launch</title>
    <link>https://example.com/nova-v1-recap</link>
    <description>Secondary recap of the same Nova Lab v1 launch without new developments.</description>
  </item>
</channel></rss>`)
	src2 := mustCreateSource(t, h, owner, map[string]any{
		"name": "Day2 Wire", "kind": "rss", "url": feedDay2, "tier": 3,
		"interest_ids": []int64{aiID, finID},
	})
	if r, b := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", src2), nil); r.StatusCode != http.StatusOK {
		t.Fatalf("collect day2 failed: %d %s", r.StatusCode, string(b))
	}
	m2 := mustFindMaterialIDByTitle(t, h, owner, "Recap of Nova Lab Model v1 Launch")
	mustMoveToEvent(t, h, owner, m2, ev1, "SAME_OCCURRENCE")
	mustForceSelect(t, h, owner, m2, finID, 88)

	// Publish Day 2 digest (2026-12-04 08:00) -> ev1 MUST NOT repeat without SAME_STORY!
	h.Clock.Set(time.Date(2026, 12, 4, 8, 0, 0, 0, clock.ShanghaiLocation))
	if r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{"date": "2026-12-04"}); r.StatusCode != http.StatusOK {
		t.Fatalf("generate 2026-12-04 failed: %d %s", r.StatusCode, string(b))
	}
	d2HTML := waitForDigestDateHTML(t, h, owner, "2026-12-04", time.Second)
	if !strings.Contains(d2HTML, "本期日报暂无新入选要闻") || strings.Contains(d2HTML, fmt.Sprintf("/events/%d", ev1)) {
		t.Fatalf("day2 digest must NOT repeat previously reported event without SAME_STORY")
	}

	// Day 3 (2026-12-04 15:00): Genuine SAME_STORY follow-up M3 arrives for ev1.
	h.Clock.Set(time.Date(2026, 12, 4, 15, 0, 0, 0, clock.ShanghaiLocation))
	feedDay3 := h.HandleExternalXML("/feeds/digest-day3.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Nova Lab Releases Full Training Data and Commercial License</title>
    <link>https://example.com/nova-v1-followup</link>
    <description>Major follow-up: Nova Lab releases full training datasets and switches to permissive commercial license.</description>
  </item>
</channel></rss>`)
	src3 := mustCreateSource(t, h, owner, map[string]any{
		"name": "Day3 Wire", "kind": "rss", "url": feedDay3, "tier": 1,
		"interest_ids": []int64{aiID},
	})
	if r, b := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", src3), nil); r.StatusCode != http.StatusOK {
		t.Fatalf("collect day3 failed: %d %s", r.StatusCode, string(b))
	}
	m3 := mustFindMaterialIDByTitle(t, h, owner, "Nova Lab Releases Full Training Data")
	mustMoveToEvent(t, h, owner, m3, ev1, "SAME_STORY")
	mustForceSelect(t, h, owner, m3, aiID, 90)

	// Publish Day 3 digest (2026-12-05 08:00) -> ev1 MUST re-enter as follow-up!
	h.Clock.Set(time.Date(2026, 12, 5, 8, 0, 0, 0, clock.ShanghaiLocation))
	if r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{"date": "2026-12-05"}); r.StatusCode != http.StatusOK {
		t.Fatalf("generate 2026-12-05 failed: %d %s", r.StatusCode, string(b))
	}
	d3HTML := waitForDigestDateHTML(t, h, guest, "2026-12-05", time.Second)
	if !strings.Contains(d3HTML, fmt.Sprintf("/events/%d", ev1)) || !strings.Contains(d3HTML, "新进展跟进") || !strings.Contains(d3HTML, "Nova Lab Releases Full Training Data") {
		t.Fatalf("expected follow-up badge, ev1 link, and title in /digest/2026-12-05 HTML")
	}

	// Verify /digests archive page lists all 3 dates in descending order.
	archResp, archHTML := h.GetHTML(guest, "/digests")
	if archResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /digests failed: %d", archResp.StatusCode)
	}
	idx5 := strings.Index(archHTML, "2026-12-05 日报")
	idx4 := strings.Index(archHTML, "2026-12-04 日报")
	idx3 := strings.Index(archHTML, "2026-12-03 日报")
	if idx5 < 0 || idx4 < 0 || idx3 < 0 || !(idx5 < idx4 && idx4 < idx3) {
		t.Fatalf("expected 3 archive dates desc (2026-12-05 > 2026-12-04 > 2026-12-03), got indices %d, %d, %d", idx5, idx4, idx3)
	}
}

func TestDailyDigestEmptyPublicNoticeArchiveAndManualRegenerate(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	// Guest must be rejected from admin manual digest generation API.
	unauthResp, _ := h.DoJSON(guest, http.MethodPost, "/admin/api/digests/generate", map[string]any{"date": "2026-12-03"})
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("guest POST /admin/api/digests/generate expected 401, got %d", unauthResp.StatusCode)
	}

	pubID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "AI", "slug": "ai", "visibility": "public", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76,
	})
	privID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "私密研究", "slug": "private-research", "visibility": "private", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76,
	})

	feedURL := h.HandleExternalXML("/feeds/digest-s4.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Private Only Quant Signal Note</title>
    <link>https://example.com/private-quant</link>
    <description>Confidential quant signal analysis for owner eyes only.</description>
  </item>
  <item>
    <title>Public Open Weights Benchmark Release</title>
    <link>https://example.com/public-weights</link>
    <description>Public benchmark release for open weights models.</description>
  </item>
</channel></rss>`)
	srcID := mustCreateSource(t, h, owner, map[string]any{
		"name": "Mixed Source", "kind": "rss", "url": feedURL, "tier": 1,
		"interest_ids": []int64{pubID, privID},
	})
	if r, b := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil); r.StatusCode != http.StatusOK {
		t.Fatalf("collect failed: %d %s", r.StatusCode, string(b))
	}

	privMat := mustFindMaterialIDByTitle(t, h, owner, "Private Only Quant Signal Note")
	pubMat := mustFindMaterialIDByTitle(t, h, owner, "Public Open Weights Benchmark Release")

	// Select ONLY the private item first.
	mustForceSelect(t, h, owner, privMat, privID, 91)

	h.Clock.Set(time.Date(2026, 12, 3, 8, 0, 0, 0, clock.ShanghaiLocation))
	if r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{"date": "2026-12-03"}); r.StatusCode != http.StatusOK {
		t.Fatalf("initial generate failed: %d %s", r.StatusCode, string(b))
	}

	// Owner sees 1 private item.
	ownerHTML := waitForDigestDateHTML(t, h, owner, "2026-12-03", time.Second)
	if !strings.Contains(ownerHTML, "Private Only Quant Signal Note") || !strings.Contains(ownerHTML, "私密研究") {
		t.Fatalf("owner expected 1 private item in /digest/2026-12-03")
	}

	// Guest sees 0 public items, 200 OK empty-issue notice, and ZERO private leakage.
	for _, path := range []string{"/digest", "/digest/2026-12-03"} {
		resp, html := h.GetHTML(guest, path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("guest GET %s expected 200 on empty public digest, got %d", path, resp.StatusCode)
		}
		if !strings.Contains(html, "本期暂无公开要闻") {
			t.Fatalf("guest GET %s missing empty-issue notice", path)
		}
		if strings.Contains(html, "私密研究") || strings.Contains(html, "Private Only Quant Signal Note") {
			t.Fatalf("guest GET %s leaked private interest or content", path)
		}
	}

	// Guest archive summary must also report 0 items (never leaking owner count 1).
	archResp, archHTML := h.GetHTML(guest, "/digests")
	if archResp.StatusCode != http.StatusOK || !strings.Contains(archHTML, "空期（0 条）") {
		t.Fatalf("guest /digests expected 1 date with 0 public items, status=%d", archResp.StatusCode)
	}

	// Now owner selects the public item and manually regenerates 2026-12-03 digest.
	mustForceSelect(t, h, owner, pubMat, pubID, 84)
	regenResp, regenRaw := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{"date": "2026-12-03"})
	if regenResp.StatusCode != http.StatusOK {
		t.Fatalf("regenerate 2026-12-03 failed: %d %s", regenResp.StatusCode, string(regenRaw))
	}

	var ownerAfter domain.DailyDigest
	if err := json.Unmarshal(regenRaw, &ownerAfter); err != nil {
		t.Fatalf("unmarshal regenerated digest: %v", err)
	}
	if ownerAfter.TotalItems != 2 {
		t.Fatalf("owner after regenerate expected 2 items, got %d", ownerAfter.TotalItems)
	}
	guestAfterHTML := waitForDigestDateHTML(t, h, guest, "2026-12-03", time.Second)
	guestAfterCols := extractDigestColumnSections(guestAfterHTML)
	if len(guestAfterCols) != 1 || !strings.Contains(guestAfterCols["ai"], "Public Open Weights Benchmark Release") {
		t.Fatalf("guest after regenerate expected 1 AI item, got cols=%d", len(guestAfterCols))
	}
}

func TestDigest_GuestFallbackWhenWinningInterestFlipsPrivate(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 12, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	pubAID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "公开领域A", "slug": "pub-a", "visibility": "public", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76,
	})
	pubBID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "公开领域B", "slug": "pub-b", "visibility": "public", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76,
	})

	feedURL := h.HandleExternalXML("/feeds/digest-fallback.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Shared Breakthrough Event Report</title>
    <link>https://example.com/shared-breakthrough</link>
    <description>Major joint milestone relevant to both public domain A and public domain B.</description>
  </item>
</channel></rss>`)
	srcID := mustCreateSource(t, h, owner, map[string]any{
		"name": "Joint Source", "kind": "rss", "url": feedURL, "tier": 1,
		"interest_ids": []int64{pubAID, pubBID},
	})
	if r, b := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil); r.StatusCode != http.StatusOK {
		t.Fatalf("collect failed: %d %s", r.StatusCode, string(b))
	}

	matID := mustFindMaterialIDByTitle(t, h, owner, "Shared Breakthrough Event Report")
	// Qualify in both public interest A (90) and public interest B (80).
	mustForceSelect(t, h, owner, matID, pubAID, 90)
	mustForceSelect(t, h, owner, matID, pubBID, 80)

	// Generate 08:00 digest.
	h.Clock.Set(time.Date(2026, 12, 3, 8, 0, 0, 0, clock.ShanghaiLocation))
	if r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{"date": "2026-12-03"}); r.StatusCode != http.StatusOK {
		t.Fatalf("generate 2026-12-03 failed: %d %s", r.StatusCode, string(b))
	}

	// Before visibility flip: guest sees the item under 公开领域A (score 90), not 公开领域B.
	respBefore, htmlBefore := h.GetHTML(guest, "/digest/2026-12-03")
	if respBefore.StatusCode != http.StatusOK {
		t.Fatalf("guest GET /digest/2026-12-03 before flip: %d", respBefore.StatusCode)
	}
	if !strings.Contains(htmlBefore, "公开领域A") || !strings.Contains(htmlBefore, "Shared Breakthrough Event Report") {
		t.Fatalf("expected item under 公开领域A before flip, got:\n%s", htmlBefore)
	}
	if strings.Contains(htmlBefore, "公开领域B") {
		t.Fatalf("did not expect 公开领域B column before flip")
	}

	// Flip interest A to private WITHOUT regenerating the digest.
	h.Clock.Set(time.Date(2026, 12, 3, 9, 30, 0, 0, clock.ShanghaiLocation))
	updResp, updBody := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/interests/%d", pubAID), map[string]any{
		"name":            "公开领域A",
		"slug":            "pub-a",
		"visibility":      "private",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"threshold_tier2": 65,
		"threshold_tier3": 76,
		"enabled":         true,
	})
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("flip interest A to private failed: %d %s", updResp.StatusCode, string(updBody))
	}

	// After flip: guest must fall back to 公开领域B (score 80), never leaking 公开领域A and never losing the item.
	for _, path := range []string{"/digest", "/digest/2026-12-03"} {
		respAfter, htmlAfter := h.GetHTML(guest, path)
		if respAfter.StatusCode != http.StatusOK {
			t.Fatalf("guest GET %s after flip: %d", path, respAfter.StatusCode)
		}
		if strings.Contains(htmlAfter, "公开领域A") {
			t.Fatalf("guest GET %s leaked private interest 公开领域A", path)
		}
		if !strings.Contains(htmlAfter, "公开领域B") {
			t.Fatalf("guest GET %s must fall back to 公开领域B, got:\n%s", path, htmlAfter)
		}
		if !strings.Contains(htmlAfter, "Shared Breakthrough Event Report") {
			t.Fatalf("guest GET %s lost event after visibility flip", path)
		}
	}

	// Guest digest archive must report 1 item (not 0).
	archResp, archHTML := h.GetHTML(guest, "/digests")
	if archResp.StatusCode != http.StatusOK {
		t.Fatalf("guest GET /digests: %d", archResp.StatusCode)
	}
	if !strings.Contains(archHTML, "1 个关注领域 · 1 条要闻") {
		t.Fatalf("guest /digests should report 1 column / 1 item after fallback, got:\n%s", archHTML)
	}

	// Public digest RSS must also reflect the fallback to 公开领域B without leaking 公开领域A.
	rssResp, rssXML := h.GetHTML(guest, "/digest/rss.xml")
	if rssResp.StatusCode != http.StatusOK {
		t.Fatalf("guest GET /digest/rss.xml: %d", rssResp.StatusCode)
	}
	if strings.Contains(rssXML, "公开领域A") || !strings.Contains(rssXML, "公开领域B") || !strings.Contains(rssXML, "Shared Breakthrough Event Report") {
		t.Fatalf("public digest RSS did not fall back cleanly to 公开领域B:\n%s", rssXML)
	}

	// Owner view still sees the item under 公开领域A (90).
	ownerResp, ownerHTML := h.GetHTML(owner, "/digest/2026-12-03")
	if ownerResp.StatusCode != http.StatusOK {
		t.Fatalf("owner GET /digest/2026-12-03: %d", ownerResp.StatusCode)
	}
	if !strings.Contains(ownerHTML, "公开领域A") || !strings.Contains(ownerHTML, "Shared Breakthrough Event Report") {
		t.Fatalf("owner should still see item under 公开领域A")
	}
}


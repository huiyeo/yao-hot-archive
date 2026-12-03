package app_test

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/testkit"
)

type parsedRSS struct {
	XMLName xml.Name `xml:"rss"`
	Version string   `xml:"version,attr"`
	Channel struct {
		Title       string `xml:"title"`
		Link        string `xml:"link"`
		Description string `xml:"description"`
		Language    string `xml:"language"`
		Items       []struct {
			Title       string `xml:"title"`
			Link        string `xml:"link"`
			GUID        string `xml:"guid"`
			PubDate     string `xml:"pubDate"`
			Description string `xml:"description"`
		} `xml:"item"`
	} `xml:"channel"`
}

func parseRSSFeed(t *testing.T, raw string) parsedRSS {
	t.Helper()
	var feed parsedRSS
	if err := xml.Unmarshal([]byte(raw), &feed); err != nil {
		t.Fatalf("invalid RSS XML: %v\nbody:\n%s", err, raw)
	}
	if feed.Version != "2.0" {
		t.Fatalf("expected RSS version 2.0, got %q", feed.Version)
	}
	if strings.TrimSpace(feed.Channel.Title) == "" {
		t.Fatalf("expected non-empty RSS channel title")
	}
	return feed
}

func TestRSSPublicAndPrivateWithTokenRotationE2E(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	pubID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "AI",
		"slug":            "ai",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
	})
	privID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "私密研究",
		"slug":            "secret-lab",
		"visibility":      "private",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
	})

	pubFeedURL := h.HandleExternalXML("/feeds/rss-pub.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Public AI Model Release</title>
    <link>https://example.com/public-ai-release</link>
    <description>Major public AI model release with benchmarks.</description>
  </item>
</channel></rss>`)
	privFeedURL := h.HandleExternalXML("/feeds/rss-priv.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Confidential Strategy Memo</title>
    <link>https://example.com/confidential-memo</link>
    <description>Internal private strategy memo exclusively for owner.</description>
  </item>
</channel></rss>`)

	pubSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "AI Official",
		"kind":         "rss",
		"url":          pubFeedURL,
		"tier":         1,
		"interest_ids": []int64{pubID},
	})
	privSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "Secret Desk",
		"kind":         "rss",
		"url":          privFeedURL,
		"tier":         1,
		"interest_ids": []int64{privID},
	})

	if resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", pubSrcID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("collect pub failed: %d %s", resp.StatusCode, string(body))
	}
	if resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", privSrcID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("collect priv failed: %d %s", resp.StatusCode, string(body))
	}

	pubMatID := mustFindMaterialIDByTitle(t, h, owner, "Public AI Model Release")
	privMatID := mustFindMaterialIDByTitle(t, h, owner, "Confidential Strategy Memo")

	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": pubMatID,
		"interest_id": pubID,
		"action":      "force_select",
		"score":       90,
		"note":        "公开 AI 精选",
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("force_select pub failed: %d %s", resp.StatusCode, string(body))
	}
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": privMatID,
		"interest_id": privID,
		"action":      "force_select",
		"score":       92,
		"note":        "私密研究精选",
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("force_select priv failed: %d %s", resp.StatusCode, string(body))
	}

	// Generate today's daily digest (2026-12-02).
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{
		"date": "2026-12-02",
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("generate digest failed: %d %s", resp.StatusCode, string(body))
	}

	// 1. Public interest RSS returns valid RSS XML with public item.
	resp, raw := h.GetHTML(guest, "/interests/ai/rss.xml")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on public interest RSS, got %d: %s", resp.StatusCode, raw)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "application/rss+xml") {
		t.Fatalf("expected application/rss+xml content-type, got %q", resp.Header.Get("Content-Type"))
	}
	pubRSS := parseRSSFeed(t, raw)
	if len(pubRSS.Channel.Items) != 1 || !strings.Contains(pubRSS.Channel.Items[0].Title, "Public AI Model Release") {
		t.Fatalf("unexpected public interest RSS items: %+v", pubRSS.Channel.Items)
	}
	if strings.Contains(raw, "Confidential Strategy Memo") {
		t.Fatalf("private material leaked in public interest RSS")
	}

	// 2. Private interest on unauthenticated public RSS path returns 404 (invisible).
	resp, _ = h.GetHTML(guest, "/interests/secret-lab/rss.xml")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for private interest on public RSS path, got %d", resp.StatusCode)
	}

	// 3. Public daily digest RSS returns valid RSS XML with ONLY public items.
	resp, raw = h.GetHTML(guest, "/digest/rss.xml")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on public digest RSS, got %d: %s", resp.StatusCode, raw)
	}
	pubDigestRSS := parseRSSFeed(t, raw)
	if len(pubDigestRSS.Channel.Items) == 0 {
		t.Fatalf("expected at least 1 item in public digest RSS")
	}
	if !strings.Contains(raw, "Public AI Model Release") {
		t.Fatalf("expected public digest RSS to contain public item, got:\n%s", raw)
	}
	if strings.Contains(raw, "Confidential Strategy Memo") || strings.Contains(raw, "私密研究") {
		t.Fatalf("private content leaked in public digest RSS:\n%s", raw)
	}

	// 4. Fetch private RSS tokens from admin API (unauthenticated must get 401).
	unauthResp, _ := h.DoJSON(guest, http.MethodGet, "/admin/api/rss/tokens", nil)
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for guest on /admin/api/rss/tokens, got %d", unauthResp.StatusCode)
	}

	tokResp, tokBody := h.DoJSON(owner, http.MethodGet, "/admin/api/rss/tokens", nil)
	if tokResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/api/rss/tokens failed: %d %s", tokResp.StatusCode, string(tokBody))
	}
	var tokenInfo struct {
		OwnerDigestToken string `json:"owner_digest_token"`
		OwnerDigestURL   string `json:"owner_digest_url"`
		Interests        []struct {
			InterestID int64  `json:"interest_id"`
			Slug       string `json:"slug"`
			RSSToken   string `json:"rss_token"`
			PrivateURL string `json:"private_url"`
		} `json:"interests"`
	}
	if err := json.Unmarshal(tokBody, &tokenInfo); err != nil {
		t.Fatalf("unmarshal token info: %v", err)
	}
	if tokenInfo.OwnerDigestToken == "" || tokenInfo.OwnerDigestURL == "" {
		t.Fatalf("expected non-empty owner digest RSS token and URL, got %+v", tokenInfo)
	}
	var privToken, privRSSPath string
	for _, it := range tokenInfo.Interests {
		if it.Slug == "secret-lab" {
			privToken = it.RSSToken
			privRSSPath = it.PrivateURL
		}
	}
	if privToken == "" || privRSSPath == "" {
		t.Fatalf("expected secret-lab private RSS token and URL, got %+v", tokenInfo.Interests)
	}

	// 5. Private interest RSS works with valid token (even via unauthenticated RSS reader client).
	resp, raw = h.GetHTML(guest, privRSSPath)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on private interest RSS with valid token, got %d: %s", resp.StatusCode, raw)
	}
	privRSS := parseRSSFeed(t, raw)
	if len(privRSS.Channel.Items) != 1 || !strings.Contains(privRSS.Channel.Items[0].Title, "Confidential Strategy Memo") {
		t.Fatalf("unexpected private interest RSS items: %+v", privRSS.Channel.Items)
	}

	// Invalid token returns 404.
	resp, _ = h.GetHTML(guest, "/rss/private/interests/secret-lab/wrong-token.xml")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for wrong private interest token, got %d", resp.StatusCode)
	}

	// 6. Owner full daily digest RSS works with valid token and includes BOTH public and private items.
	resp, raw = h.GetHTML(guest, tokenInfo.OwnerDigestURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on owner digest RSS with valid token, got %d: %s", resp.StatusCode, raw)
	}
	ownerDigestRSS := parseRSSFeed(t, raw)
	if len(ownerDigestRSS.Channel.Items) == 0 {
		t.Fatalf("expected items in owner digest RSS")
	}
	if !strings.Contains(raw, "Public AI Model Release") || !strings.Contains(raw, "Confidential Strategy Memo") {
		t.Fatalf("expected owner digest RSS to contain both public and private items, got:\n%s", raw)
	}

	// 7. Rotate private interest RSS token -> old token immediately fails (404), new token works (200).
	rotResp, rotBody := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/rss/interests/%d/rotate", privID), nil)
	if rotResp.StatusCode != http.StatusOK {
		t.Fatalf("rotate interest RSS token failed: %d %s", rotResp.StatusCode, string(rotBody))
	}
	var rotInterest struct {
		RSSToken   string `json:"rss_token"`
		PrivateURL string `json:"private_url"`
	}
	if err := json.Unmarshal(rotBody, &rotInterest); err != nil {
		t.Fatalf("unmarshal rotated interest token: %v", err)
	}
	if rotInterest.RSSToken == "" || rotInterest.RSSToken == privToken {
		t.Fatalf("expected new rotated interest token, old=%q new=%q", privToken, rotInterest.RSSToken)
	}
	resp, _ = h.GetHTML(guest, privRSSPath)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected old private interest RSS URL to fail with 404 immediately after rotation, got %d", resp.StatusCode)
	}
	resp, raw = h.GetHTML(guest, rotInterest.PrivateURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected new private interest RSS URL to succeed with 200, got %d: %s", resp.StatusCode, raw)
	}
	parseRSSFeed(t, raw)

	// 8. Rotate owner digest RSS token -> old token immediately fails (404), new token works (200).
	rotDigResp, rotDigBody := h.DoJSON(owner, http.MethodPost, "/admin/api/rss/digest-token/rotate", nil)
	if rotDigResp.StatusCode != http.StatusOK {
		t.Fatalf("rotate digest RSS token failed: %d %s", rotDigResp.StatusCode, string(rotDigBody))
	}
	var rotDigest struct {
		OwnerDigestToken string `json:"owner_digest_token"`
		OwnerDigestURL   string `json:"owner_digest_url"`
	}
	if err := json.Unmarshal(rotDigBody, &rotDigest); err != nil {
		t.Fatalf("unmarshal rotated digest token: %v", err)
	}
	if rotDigest.OwnerDigestToken == "" || rotDigest.OwnerDigestToken == tokenInfo.OwnerDigestToken {
		t.Fatalf("expected new rotated owner digest token")
	}
	resp, _ = h.GetHTML(guest, tokenInfo.OwnerDigestURL)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected old owner digest RSS URL to fail with 404 immediately after rotation, got %d", resp.StatusCode)
	}
	resp, raw = h.GetHTML(guest, rotDigest.OwnerDigestURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on new owner digest RSS URL, got %d: %s", resp.StatusCode, raw)
	}
	parseRSSFeed(t, raw)
}

func TestPublicPageAndRSSCacheInvalidationAndIsolationE2E(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	pubID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "AI",
		"slug":            "ai",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
	})
	privID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "机密笔记",
		"slug":            "vault",
		"visibility":      "private",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
	})

	feedBody := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>First Cached Public Item</title>
    <link>https://example.com/cached-1</link>
    <description>Initial public item.</description>
  </item>
</channel></rss>`
	feedURL := h.HandleExternal("/feeds/cache-pub.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		_, _ = w.Write([]byte(feedBody))
	})
	privFeedURL := h.HandleExternalXML("/feeds/cache-priv.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Owner Only Secret Entry</title>
    <link>https://example.com/secret-1</link>
    <description>Must never enter guest cache.</description>
  </item>
</channel></rss>`)

	pubSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "Cache Pub Source",
		"kind":         "rss",
		"url":          feedURL,
		"tier":         1,
		"interest_ids": []int64{pubID},
	})
	privSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "Cache Priv Source",
		"kind":         "rss",
		"url":          privFeedURL,
		"tier":         1,
		"interest_ids": []int64{privID},
	})
	if resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", pubSrcID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("collect pub failed: %d %s", resp.StatusCode, string(body))
	}
	if resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", privSrcID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("collect priv failed: %d %s", resp.StatusCode, string(body))
	}

	mat1ID := mustFindMaterialIDByTitle(t, h, owner, "First Cached Public Item")
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": mat1ID,
		"interest_id": pubID,
		"action":      "force_select",
		"score":       85,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("force_select mat1 failed: %d %s", resp.StatusCode, string(body))
	}

	// 1. First guest request to /materials -> MISS; second within 60s -> HIT.
	resp, body1 := h.GetHTML(guest, "/materials")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("expected 200 X-Cache: MISS on first guest /materials, got %d X-Cache=%q", resp.StatusCode, resp.Header.Get("X-Cache"))
	}
	if !strings.Contains(body1, "First Cached Public Item") {
		t.Fatalf("expected First Cached Public Item in /materials")
	}

	resp, _ = h.GetHTML(guest, "/materials")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("expected 200 X-Cache: HIT on second guest /materials within 60s, got %d X-Cache=%q", resp.StatusCode, resp.Header.Get("X-Cache"))
	}

	// 2. Collect a second public item while cache is warm (within 60s).
	feedBody = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>First Cached Public Item</title>
    <link>https://example.com/cached-1</link>
    <description>Initial public item.</description>
  </item>
  <item>
    <title>Second Fresh Public Item</title>
    <link>https://example.com/cached-2</link>
    <description>Collected while cache is warm.</description>
  </item>
</channel></rss>`
	if resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", pubSrcID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("second collect failed: %d %s", resp.StatusCode, string(body))
	}

	// Owner bypasses guest cache and sees both the new public item AND private item.
	ownerResp, ownerBody := h.GetHTML(owner, "/materials")
	if ownerResp.StatusCode != http.StatusOK || ownerResp.Header.Get("X-Cache") != "BYPASS" {
		t.Fatalf("expected owner X-Cache: BYPASS, got %d X-Cache=%q", ownerResp.StatusCode, ownerResp.Header.Get("X-Cache"))
	}
	if !strings.Contains(ownerBody, "Second Fresh Public Item") || !strings.Contains(ownerBody, "Owner Only Secret Entry") {
		t.Fatalf("expected owner to see fresh public + private items")
	}

	// Guest within 60s STILL gets cached guest response (no owner/private leak, no fresh item yet).
	h.Clock.Advance(30 * time.Second)
	resp, cachedGuestBody := h.GetHTML(guest, "/materials")
	if resp.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("expected guest HIT at +30s, got %q", resp.Header.Get("X-Cache"))
	}
	if strings.Contains(cachedGuestBody, "Owner Only Secret Entry") {
		t.Fatalf("owner private content leaked into guest cache!")
	}
	if strings.Contains(cachedGuestBody, "Second Fresh Public Item") {
		t.Fatalf("expected stale cached guest page before 60s TTL expiry")
	}

	// 3. Advance clock past 60s -> cache expires and renders fresh item.
	h.Clock.Advance(31 * time.Second)
	resp, freshGuestBody := h.GetHTML(guest, "/materials")
	if resp.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("expected guest MISS after >60s, got %q", resp.Header.Get("X-Cache"))
	}
	if !strings.Contains(freshGuestBody, "Second Fresh Public Item") {
		t.Fatalf("expected fresh public item after 60s cache expiry")
	}
	if strings.Contains(freshGuestBody, "Owner Only Secret Entry") {
		t.Fatalf("private item leaked to guest after expiry")
	}

	// 4. Active invalidation on manual correction (both HTML / and public RSS).
	resp, _ = h.GetHTML(guest, "/")
	if resp.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("expected MISS on /")
	}
	resp, _ = h.GetHTML(guest, "/")
	if resp.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("expected HIT on /")
	}
	resp, _ = h.GetHTML(guest, "/interests/ai/rss.xml")
	if resp.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("expected MISS on /interests/ai/rss.xml")
	}
	resp, _ = h.GetHTML(guest, "/interests/ai/rss.xml")
	if resp.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("expected HIT on /interests/ai/rss.xml")
	}

	mat2ID := mustFindMaterialIDByTitle(t, h, owner, "Second Fresh Public Item")
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": mat2ID,
		"interest_id": pubID,
		"action":      "force_select",
		"score":       91,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("force_select mat2 failed: %d %s", resp.StatusCode, string(body))
	}

	// Without advancing clock, cache must be invalidated immediately.
	resp, homeAfterCorr := h.GetHTML(guest, "/")
	if resp.Header.Get("X-Cache") != "MISS" || !strings.Contains(homeAfterCorr, "Second Fresh Public Item") {
		t.Fatalf("expected immediate cache invalidation on / after manual correction, X-Cache=%q", resp.Header.Get("X-Cache"))
	}
	resp, rssAfterCorr := h.GetHTML(guest, "/interests/ai/rss.xml")
	if resp.Header.Get("X-Cache") != "MISS" || !strings.Contains(rssAfterCorr, "Second Fresh Public Item") {
		t.Fatalf("expected immediate cache invalidation on RSS after manual correction, X-Cache=%q", resp.Header.Get("X-Cache"))
	}

	// 5. Active invalidation on interest visibility change.
	resp, _ = h.GetHTML(guest, "/")
	if resp.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("expected HIT on / before visibility change")
	}
	if resp, body := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/interests/%d", pubID), map[string]any{
		"name":            "AI",
		"slug":            "ai",
		"visibility":      "private",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"enabled":         true,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("update interest visibility failed: %d %s", resp.StatusCode, string(body))
	}
	resp, homeAfterVis := h.GetHTML(guest, "/")
	if resp.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("expected immediate cache invalidation on / after visibility change, got %q", resp.Header.Get("X-Cache"))
	}
	if strings.Contains(homeAfterVis, "Second Fresh Public Item") {
		t.Fatalf("private-switched interest content still shown on / after visibility change")
	}

	// Switch back to public so we can test digest publication invalidation.
	if resp, body := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/interests/%d", pubID), map[string]any{
		"name":            "AI",
		"slug":            "ai",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"enabled":         true,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("restore interest visibility failed: %d %s", resp.StatusCode, string(body))
	}

	// 6. Active invalidation on new daily digest publication.
	resp, _ = h.GetHTML(guest, "/digest")
	if resp.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("expected MISS on /digest")
	}
	resp, _ = h.GetHTML(guest, "/digest")
	if resp.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("expected HIT on /digest")
	}
	resp, _ = h.GetHTML(guest, "/digest/rss.xml")
	if resp.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("expected MISS on /digest/rss.xml")
	}
	resp, _ = h.GetHTML(guest, "/digest/rss.xml")
	if resp.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("expected HIT on /digest/rss.xml")
	}

	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{
		"date": "2026-12-02",
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("generate digest failed: %d %s", resp.StatusCode, string(body))
	}

	resp, digestAfterPub := h.GetHTML(guest, "/digest")
	if resp.Header.Get("X-Cache") != "MISS" || !strings.Contains(digestAfterPub, "2026-12-02") {
		t.Fatalf("expected immediate cache invalidation on /digest after publish, X-Cache=%q", resp.Header.Get("X-Cache"))
	}
	resp, digestRSSAfterPub := h.GetHTML(guest, "/digest/rss.xml")
	if resp.Header.Get("X-Cache") != "MISS" || !strings.Contains(digestRSSAfterPub, "2026-12-02") {
		t.Fatalf("expected immediate cache invalidation on /digest/rss.xml after publish, X-Cache=%q", resp.Header.Get("X-Cache"))
	}
}

func TestTieredPerIPRateLimitingE2E(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	pubID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "AI",
		"slug":            "ai",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
	})
	feedURL := h.HandleExternalXML("/feeds/rl-pub.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Rate Limit Test Article</title>
    <link>https://example.com/rl-article</link>
    <description>English body for translation and search rate limiting test.</description>
  </item>
</channel></rss>`)
	srcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "RL Source",
		"kind":         "rss",
		"url":          feedURL,
		"tier":         1,
		"interest_ids": []int64{pubID},
	})
	if resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("collect failed: %d %s", resp.StatusCode, string(body))
	}
	matID := mustFindMaterialIDByTitle(t, h, owner, "Rate Limit Test Article")
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": matID,
		"interest_id": pubID,
		"action":      "force_select",
		"score":       88,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("force_select failed: %d %s", resp.StatusCode, string(body))
	}

	// Configure mock translate model so POST /api/materials/{id}/translate succeeds (and caches in SQLite).
	mockLLMURL := h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		writeOpenAIChatResponse(w, `{"translated_body":"中文翻译正文"}`, 10, 10)
	})
	baseURL := strings.TrimSuffix(mockLLMURL, "/chat/completions")
	if resp, body := h.DoJSON(owner, http.MethodPut, "/admin/api/models/translate", map[string]any{
		"base_url": baseURL,
		"model":    "mock-translate",
		"api_key":  "sk-test",
		"enabled":  true,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("configure translate model failed: %d %s", resp.StatusCode, string(body))
	}

	doReqWithIP := func(method, path, headerName, headerVal string) *http.Response {
		req, err := http.NewRequest(method, h.Server.URL+path, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		if headerName != "" {
			req.Header.Set(headerName, headerVal)
		}
		resp, err := guest.Do(req)
		if err != nil {
			t.Fatalf("do %s %s: %v", method, path, err)
		}
		_ = resp.Body.Close()
		return resp
	}

	ipA := "203.0.113.10, 10.0.0.1"
	ipB := "198.51.100.77"

	// 1. Burst Search tier from IP A (default 20/min) -> 21st must return 429.
	search429 := false
	for i := 0; i < 25; i++ {
		resp := doReqWithIP(http.MethodGet, "/api/search?q=Rate", "X-Forwarded-For", ipA)
		if resp.StatusCode == http.StatusTooManyRequests {
			search429 = true
			if resp.Header.Get("Retry-After") == "" {
				t.Fatalf("expected Retry-After header on 429")
			}
			break
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpected search status at %d: %d", i, resp.StatusCode)
		}
	}
	if !search429 {
		t.Fatalf("expected 429 on search tier burst from IP A")
	}

	// 2. Cross-tier isolation: IP A can still access public page and translate tier!
	if resp := doReqWithIP(http.MethodGet, "/", "X-Forwarded-For", ipA); resp.StatusCode != http.StatusOK {
		t.Fatalf("search tier 429 must not block public tier, got %d", resp.StatusCode)
	}
	translatePath := fmt.Sprintf("/api/materials/%d/translate", matID)
	if resp := doReqWithIP(http.MethodPost, translatePath, "X-Forwarded-For", ipA); resp.StatusCode != http.StatusOK {
		t.Fatalf("search tier 429 must not block translate tier, got %d", resp.StatusCode)
	}

	// 3. Per-IP isolation via X-Real-IP: IP B can still use search tier!
	if resp := doReqWithIP(http.MethodGet, "/api/search?q=Rate", "X-Real-IP", ipB); resp.StatusCode != http.StatusOK {
		t.Fatalf("IP A 429 must not block IP B on search tier, got %d", resp.StatusCode)
	}

	// 4. Burst Translate tier from IP A -> must hit 429 independently.
	translate429 := false
	for i := 0; i < 15; i++ {
		resp := doReqWithIP(http.MethodPost, translatePath, "X-Forwarded-For", ipA)
		if resp.StatusCode == http.StatusTooManyRequests {
			translate429 = true
			break
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpected translate status at %d: %d", i, resp.StatusCode)
		}
	}
	if !translate429 {
		t.Fatalf("expected 429 on translate tier burst from IP A")
	}

	// 5. Burst Public tier from IP A -> must hit 429 independently.
	public429 := false
	for i := 0; i < 70; i++ {
		resp := doReqWithIP(http.MethodGet, "/", "X-Forwarded-For", ipA)
		if resp.StatusCode == http.StatusTooManyRequests {
			public429 = true
			break
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpected public status at %d: %d", i, resp.StatusCode)
		}
	}
	if !public429 {
		t.Fatalf("expected 429 on public tier burst from IP A")
	}

	// 6. Advance FakeClock past 1 minute -> IP A recovers across all three tiers.
	h.Clock.Advance(61 * time.Second)
	if resp := doReqWithIP(http.MethodGet, "/", "X-Forwarded-For", ipA); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected public tier recovery after 61s, got %d", resp.StatusCode)
	}
	if resp := doReqWithIP(http.MethodGet, "/api/search?q=Rate", "X-Forwarded-For", ipA); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected search tier recovery after 61s, got %d", resp.StatusCode)
	}
	if resp := doReqWithIP(http.MethodPost, translatePath, "X-Forwarded-For", ipA); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected translate tier recovery after 61s, got %d", resp.StatusCode)
	}
}

type parsedSitemap struct {
	XMLName xml.Name `xml:"urlset"`
	URLs    []struct {
		Loc     string `xml:"loc"`
		LastMod string `xml:"lastmod"`
	} `xml:"url"`
}

func TestBasicSEOSitemapAndRobotsE2E(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	pubID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "AI",
		"slug":            "ai",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
	})
	privID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "私密档案",
		"slug":            "secret-lab",
		"visibility":      "private",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
	})

	pubFeedURL := h.HandleExternalXML("/feeds/seo-pub.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Public SEO Breakthrough</title>
    <link>https://example.com/seo-pub</link>
    <description>Public breakthrough summary for SEO verification.</description>
  </item>
</channel></rss>`)
	privFeedURL := h.HandleExternalXML("/feeds/seo-priv.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Private Classified Report</title>
    <link>https://example.com/seo-priv</link>
    <description>Confidential private report that must never appear in sitemap.</description>
  </item>
</channel></rss>`)

	pubSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "SEO Pub Feed",
		"kind":         "rss",
		"url":          pubFeedURL,
		"tier":         1,
		"interest_ids": []int64{pubID},
	})
	privSrcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "SEO Priv Feed",
		"kind":         "rss",
		"url":          privFeedURL,
		"tier":         1,
		"interest_ids": []int64{privID},
	})
	if resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", pubSrcID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("collect pub failed: %d %s", resp.StatusCode, string(body))
	}
	if resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", privSrcID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("collect priv failed: %d %s", resp.StatusCode, string(body))
	}

	pubMatID := mustFindMaterialIDByTitle(t, h, owner, "Public SEO Breakthrough")
	privMatID := mustFindMaterialIDByTitle(t, h, owner, "Private Classified Report")

	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": pubMatID,
		"interest_id": pubID,
		"action":      "force_select",
		"score":       90,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("force_select pub failed: %d %s", resp.StatusCode, string(body))
	}
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": privMatID,
		"interest_id": privID,
		"action":      "force_select",
		"score":       92,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("force_select priv failed: %d %s", resp.StatusCode, string(body))
	}

	// Create one public event and one private-only event via split correction.
	splitPubResp, splitPubBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/split", map[string]any{
		"material_id": pubMatID,
		"title":       "Public SEO Event",
	})
	if splitPubResp.StatusCode != http.StatusOK {
		t.Fatalf("split pub event failed: %d %s", splitPubResp.StatusCode, string(splitPubBody))
	}
	var pubEventResp struct {
		NewEvent struct {
			ID int64 `json:"id"`
		} `json:"new_event"`
	}
	_ = json.Unmarshal(splitPubBody, &pubEventResp)
	pubEventID := pubEventResp.NewEvent.ID

	splitPrivResp, splitPrivBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/split", map[string]any{
		"material_id": privMatID,
		"title":       "Private Classified Event",
	})
	if splitPrivResp.StatusCode != http.StatusOK {
		t.Fatalf("split priv event failed: %d %s", splitPrivResp.StatusCode, string(splitPrivBody))
	}
	var privEventResp struct {
		NewEvent struct {
			ID int64 `json:"id"`
		} `json:"new_event"`
	}
	_ = json.Unmarshal(splitPrivBody, &privEventResp)
	privEventID := privEventResp.NewEvent.ID

	// Generate public daily digest for 2026-12-02.
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{
		"date": "2026-12-02",
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("generate digest failed: %d %s", resp.StatusCode, string(body))
	}

	// 1. Fixed site OG card image is served cleanly.
	ogResp, ogRaw := h.GetHTML(guest, "/static/og-card.svg")
	if ogResp.StatusCode != http.StatusOK || !strings.Contains(ogResp.Header.Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("expected 200 image/svg+xml on /static/og-card.svg, got %d %q", ogResp.StatusCode, ogResp.Header.Get("Content-Type"))
	}
	if !strings.Contains(ogRaw, "<svg") || !strings.Contains(ogRaw, "yao-hot") {
		t.Fatalf("unexpected og-card.svg content: %s", ogRaw)
	}

	// 2. Public pages include <title>, meta description, canonical link, and fixed site OG image meta tags.
	expectedOGImage := h.Server.URL + "/static/og-card.svg"
	pages := []struct {
		path      string
		canonical string
	}{
		{"/", h.Server.URL + "/"},
		{"/interests/ai", h.Server.URL + "/interests/ai"},
		{fmt.Sprintf("/materials/%d", pubMatID), fmt.Sprintf("%s/materials/%d", h.Server.URL, pubMatID)},
		{fmt.Sprintf("/events/%d", pubEventID), fmt.Sprintf("%s/events/%d", h.Server.URL, pubEventID)},
		{"/digest", h.Server.URL + "/digest"},
		{"/digest/2026-12-02", h.Server.URL + "/digest/2026-12-02"},
	}
	for _, tc := range pages {
		resp, html := h.GetHTML(guest, tc.path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: %d", tc.path, resp.StatusCode)
		}
		if !strings.Contains(html, "<title>") || !strings.Contains(html, "yao-hot</title>") {
			t.Fatalf("%s missing proper <title>", tc.path)
		}
		if !strings.Contains(html, `<meta name="description" content="`) {
			t.Fatalf("%s missing meta description", tc.path)
		}
		if !strings.Contains(html, fmt.Sprintf(`<link rel="canonical" href="%s"`, tc.canonical)) {
			t.Fatalf("%s missing canonical %s", tc.path, tc.canonical)
		}
		if !strings.Contains(html, fmt.Sprintf(`<meta property="og:image" content="%s"`, expectedOGImage)) {
			t.Fatalf("%s missing fixed og:image %s", tc.path, expectedOGImage)
		}
		if !strings.Contains(html, `<meta property="og:title" content="`) || !strings.Contains(html, `<meta property="og:description" content="`) {
			t.Fatalf("%s missing og:title or og:description", tc.path)
		}
	}

	// 3. robots.txt is accessible and disallows admin and private RSS paths.
	robResp, robBody := h.GetHTML(guest, "/robots.txt")
	if robResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /robots.txt, got %d", robResp.StatusCode)
	}
	if !strings.Contains(robBody, "User-agent: *") ||
		!strings.Contains(robBody, "Disallow: /admin") ||
		!strings.Contains(robBody, "Disallow: /rss/private/") ||
		!strings.Contains(robBody, "Sitemap: "+h.Server.URL+"/sitemap.xml") {
		t.Fatalf("unexpected robots.txt:\n%s", robBody)
	}

	// 4. sitemap.xml contains ONLY public interests, public selections, public events, and public digests.
	// Verify for both guest and owner (owner must not leak private URLs into sitemap.xml either).
	for _, c := range []*http.Client{guest, owner} {
		smResp, smBody := h.GetHTML(c, "/sitemap.xml")
		if smResp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on /sitemap.xml, got %d", smResp.StatusCode)
		}
		var sm parsedSitemap
		if err := xml.Unmarshal([]byte(smBody), &sm); err != nil {
			t.Fatalf("invalid sitemap.xml: %v\n%s", err, smBody)
		}
		locs := make(map[string]bool, len(sm.URLs))
		for _, u := range sm.URLs {
			locs[u.Loc] = true
		}
		mustHave := []string{
			h.Server.URL + "/",
			h.Server.URL + "/digest",
			h.Server.URL + "/digests",
			h.Server.URL + "/interests/ai",
			fmt.Sprintf("%s/materials/%d", h.Server.URL, pubMatID),
			fmt.Sprintf("%s/events/%d", h.Server.URL, pubEventID),
			h.Server.URL + "/digest/2026-12-02",
		}
		for _, want := range mustHave {
			if !locs[want] {
				t.Fatalf("sitemap.xml missing expected public URL %s\nbody:\n%s", want, smBody)
			}
		}
		mustNotHave := []string{
			h.Server.URL + "/interests/secret-lab",
			fmt.Sprintf("%s/materials/%d", h.Server.URL, privMatID),
			fmt.Sprintf("%s/events/%d", h.Server.URL, privEventID),
		}
		for _, forbid := range mustNotHave {
			if locs[forbid] || strings.Contains(smBody, forbid) {
				t.Fatalf("sitemap.xml leaked private URL %s!\nbody:\n%s", forbid, smBody)
			}
		}
		if strings.Contains(smBody, "secret-lab") || strings.Contains(smBody, "/admin") || strings.Contains(smBody, "/rss/private") {
			t.Fatalf("sitemap.xml leaked restricted path:\n%s", smBody)
		}
	}
}

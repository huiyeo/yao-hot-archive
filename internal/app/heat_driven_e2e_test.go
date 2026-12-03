package app_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/testkit"
)

func TestHeatDrivenZeroPaidCallsBeforeThresholdAnd48hWindow(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 9, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()

	// 1. Create a heat_driven 关注领域 omitting heat_min_sources -> defaults to 3.
	resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/interests", map[string]any{
		"name":           "国际新闻",
		"slug":           "world",
		"visibility":     "public",
		"selection_mode": "heat_driven",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create world interest failed: %d %s", resp.StatusCode, string(body))
	}
	var world domain.Interest
	if err := json.Unmarshal(body, &world); err != nil {
		t.Fatalf("unmarshal world interest: %v", err)
	}
	if world.HeatMinSources != 3 {
		t.Fatalf("expected default heat_min_sources=3, got %d", world.HeatMinSources)
	}

	// Verify heat_min_sources can be updated via admin API and persisted across restart.
	updResp, updBody := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/interests/%d", world.ID), map[string]any{
		"name":             "国际新闻",
		"slug":             "world",
		"visibility":       "public",
		"selection_mode":   "heat_driven",
		"heat_min_sources": 4,
		"enabled":          true,
	})
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("update heat_min_sources failed: %d %s", updResp.StatusCode, string(updBody))
	}
	h.Restart()
	owner = h.LoginAsOwner()

	_, listBody := h.DoJSON(owner, http.MethodGet, "/admin/api/interests", nil)
	var interests []domain.Interest
	_ = json.Unmarshal(listBody, &interests)
	if len(interests) != 1 || interests[0].HeatMinSources != 4 {
		t.Fatalf("expected persisted heat_min_sources=4 after restart, got %+v", interests)
	}

	// Reset heat_min_sources back to 3 for the 48h window threshold test.
	updResp2, updBody2 := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/interests/%d", world.ID), map[string]any{
		"name":             "国际新闻",
		"slug":             "world",
		"visibility":       "public",
		"selection_mode":   "heat_driven",
		"heat_min_sources": 3,
		"enabled":          true,
	})
	if updResp2.StatusCode != http.StatusOK {
		t.Fatalf("reset heat_min_sources=3 failed: %d %s", updResp2.StatusCode, string(updBody2))
	}

	var (
		embedCalls    atomic.Int32
		paidChatCalls atomic.Int32
		embedDown     atomic.Bool
	)
	embedEndpoint := h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		embedCalls.Add(1)
		if embedDown.Load() {
			http.Error(w, "embedding unavailable", http.StatusServiceUnavailable)
			return
		}
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vec := []float32{0.0, 0.0, 1.0}
		if strings.Contains(req.Input, "红海航道") {
			vec = []float32{0.96, 0.28, 0.0}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse(vec))
	})
	llmBase := strings.TrimSuffix(embedEndpoint, "/embeddings")

	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		paidChatCalls.Add(1)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(`{"score":80,"reason":"should not be called"}`, 100, 50))
	})

	configureAllModelSteps(t, h, owner, llmBase, 1.0, 2.0)
	for _, extra := range []struct{ step, model string }{
		{"embedding", "BAAI/bge-m3"},
		{"event_group", "mock-event-group-model"},
		{"event_review", "mock-event-review-model"},
	} {
		r, b := h.DoJSON(owner, http.MethodPut, "/admin/api/models/"+extra.step, map[string]any{
			"base_url": llmBase,
			"model":    extra.model,
			"api_key":  "sk-test",
			"enabled":  true,
		})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("configure %s failed: %d %s", extra.step, r.StatusCode, string(b))
		}
	}

	// 2. Source 1 publishes TWO articles about 红海航道 -> must count as only 1 unique independent source!
	feed1 := h.HandleExternalXML("/feeds/world-s1.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>红海航道突发商船遇袭事件，多家航运商暂停通行</title>
    <link>https://example.com/world-s1-a</link>
    <description>红海航道商船遭遇袭击，国际航运紧急绕行好望角。</description>
  </item>
  <item>
    <title>红海航道遇袭后续：同一媒体再发航线绕行追踪报道</title>
    <link>https://example.com/world-s1-b</link>
    <description>红海航道商船遇袭后，同一信源发布第二篇跟踪报道。</description>
  </item>
</channel></rss>`)
	src1 := mustCreateSource(t, h, owner, map[string]any{
		"name":         "BBC World",
		"kind":         "rss",
		"url":          feed1,
		"tier":         3,
		"interest_ids": []int64{world.ID},
	})
	mustCollectAndRunPipeline(t, h, owner, src1)

	if embedCalls.Load() < 2 {
		t.Fatalf("expected free embedding calls for both materials, got %d", embedCalls.Load())
	}
	if paidChatCalls.Load() != 0 {
		t.Fatalf("expected ZERO paid chat calls with 1 source (2 articles), got %d", paidChatCalls.Load())
	}

	// Unqualified 1-source heat_driven candidate event must NOT flood 全站热点事件榜 (/api/events/hot).
	_, hotBody1 := h.DoJSON(owner, http.MethodGet, "/api/events/hot", nil)
	var hot1 []domain.HotEvent
	_ = json.Unmarshal(hotBody1, &hot1)
	if len(hot1) != 0 {
		t.Fatalf("unqualified 1-source heat_driven candidate must not appear on /api/events/hot, got %+v", hot1)
	}

	// Verify via diagnostics & /api/events/{id} that both articles from Source 1 merged into ONE candidate event with unique_source_count=1.
	evID := mustAssertSingleCandidateEventID(t, h, owner, 2)
	_, evDetailBody1 := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/api/events/%d", evID), nil)
	var detail1 domain.EventDetail
	_ = json.Unmarshal(evDetailBody1, &detail1)
	if detail1.Event.UniqueSourceCount != 1 || detail1.Event.VisibleReportCount != 2 || detail1.Event.QualifiedHot {
		t.Fatalf("expected 1 unqualified candidate event with 1 unique source and 2 reports, got %+v", detail1.Event)
	}

	// 3. Advance clock by +49 hours -> Source 1's reports age OUT of the 48-hour window!
	h.Clock.Advance(49 * time.Hour)
	owner = h.LoginAsOwner()

	// Source 2 reports within new 48h window (using vector embedding).
	feed2 := h.HandleExternalXML("/feeds/world-s2.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>红海航道商船遇袭引发亚欧海运运价大幅攀升</title>
  <link>https://example.com/world-s2</link>
  <description>红海航道遇袭后，亚欧集装箱海运即期运价单周上涨。</description>
</item></channel></rss>`)
	src2 := mustCreateSource(t, h, owner, map[string]any{
		"name":         "The Guardian World",
		"kind":         "rss",
		"url":          feed2,
		"tier":         3,
		"interest_ids": []int64{world.ID},
	})
	mustCollectAndRunPipeline(t, h, owner, src2)

	// Source 3 reports while embedding service is DOWN -> degrades to lexical overlap and still merges into the same event!
	embedDown.Store(true)
	feed3 := h.HandleExternalXML("/feeds/world-s3.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>红海航道商船遇袭事件导致航运保险费率飙升</title>
  <link>https://example.com/world-s3</link>
  <description>红海航道商船遇袭后，多家航运商暂停通行并调整保费。</description>
</item></channel></rss>`)
	src3 := mustCreateSource(t, h, owner, map[string]any{
		"name":         "Al Jazeera",
		"kind":         "rss",
		"url":          feed3,
		"tier":         3,
		"interest_ids": []int64{world.ID},
	})
	mustCollectAndRunPipeline(t, h, owner, src3)

	// Although the event has 3 distinct sources historically (src1 at T=0, src2 & src3 at T=49h),
	// src1 is >48h old so ONLY 2 sources fall within the 48h window -> paid chat calls MUST STILL BE 0!
	if paidChatCalls.Load() != 0 {
		t.Fatalf("expected ZERO paid chat calls when oldest source is >48h ago (only 2 in 48h window), got %d", paidChatCalls.Load())
	}

	_, hotBody2 := h.DoJSON(owner, http.MethodGet, "/api/events/hot", nil)
	var hot2 []domain.HotEvent
	_ = json.Unmarshal(hotBody2, &hot2)
	if len(hot2) != 0 {
		t.Fatalf("unqualified 2-source heat_driven candidate must stay off /api/events/hot, got %+v", hot2)
	}

	evID2 := mustAssertSingleCandidateEventID(t, h, owner, 4)
	if evID2 != evID {
		t.Fatalf("expected all 4 reports (including lexical fallback) to merge into candidate event %d, got %d", evID, evID2)
	}
	_, evDetailBody2 := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/api/events/%d", evID), nil)
	var detail2 domain.EventDetail
	_ = json.Unmarshal(evDetailBody2, &detail2)
	if detail2.Event.UniqueSourceCount != 2 || detail2.Event.QualifiedHot {
		t.Fatalf("expected 1 unqualified event with 2 unique sources in 48h window (lexical fallback merged), got %+v", detail2.Event)
	}
}

func TestHeatDrivenQualificationMemberReviewRepresentativeAndBlindScoring(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	worldID := mustCreateInterest(t, h, owner, map[string]any{
		"name":             "国际新闻",
		"slug":             "world",
		"visibility":       "public",
		"selection_mode":   "heat_driven",
		"selection_prompt": "重点纳入重大国际经贸协定与能源外交事件，压低常规体育娱乐",
		"threshold_tier1":  55,
		"threshold_tier2":  60,
		"threshold_tier3":  68,
		"heat_min_sources": 3,
	})

	var (
		mu               sync.Mutex
		reviewCalls      int
		scorePrompts     []string
		scoredTitles     []string
		writeCalls       int
		writeTitles      []string
		prescreenCalls   int
	)

	embedEndpoint := h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		// Give the false-merge sports article a high-cosine vector (0.966 >= 0.78) so it falsely merges into Event #1 initially,
		// while genuine Red Sea articles remain closer (cosine 1.0) to Event #1 after sports is detached into Event #2.
		vec := []float32{0.97, 0.24, 0.0}
		if strings.Contains(req.Input, "港口帆船邀请赛") {
			vec = []float32{0.88, 0.47, 0.0}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse(vec))
	})
	llmBase := strings.TrimSuffix(embedEndpoint, "/embeddings")

	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var sysMsg, userMsg string
		for _, m := range req.Messages {
			if m.Role == "system" {
				sysMsg += m.Content + "\n"
			}
			if m.Role == "user" {
				userMsg += m.Content + "\n"
			}
		}

		mu.Lock()
		var content string
		switch req.Model {
		case "mock-event-group-model":
			reviewCalls++
			// Parse member IDs mentioned in userMsg if the false-merge sports article is present.
			if strings.Contains(userMsg, "港口帆船邀请赛") {
				// Find the material_id of the false-merge article from lines like "- material_id=3 | ..."
				removeID := extractMaterialIDBySnippet(userMsg, "港口帆船邀请赛")
				keepIDs := extractAllMaterialIDsExcept(userMsg, removeID)
				content = fmt.Sprintf(
					`{"event_title":"多国签署红海航运安全协定","event_summary":"多国发布红海航运护航联合声明。","keep_material_ids":%s,"remove_material_ids":[%d],"roundup_material_ids":[],"reason":"剔除误合并的体育帆船报道"}`,
					formatInt64SliceJSON(keepIDs), removeID,
				)
			} else {
				keepIDs := extractAllMaterialIDsExcept(userMsg, -1)
				content = fmt.Sprintf(
					`{"event_title":"多国签署红海航运安全协定","event_summary":"官方联合声明确认启动红海航运安全护航机制。","keep_material_ids":%s,"remove_material_ids":[],"roundup_material_ids":[],"reason":"三家独立信源均为同一航运协定事件"}`,
					formatInt64SliceJSON(keepIDs),
				)
			}
		case "mock-score-model":
			scorePrompts = append(scorePrompts, sysMsg+"\n"+userMsg)
			scoredTitles = append(scoredTitles, userMsg)
			// Return 58 twice: passes Tier 1 threshold (55), would FAIL Tier 2 (60) and Tier 3 (68)!
			content = `{"score":58,"reason":"具备国际外交与航运实质影响"}`
		case "mock-write-model":
			writeCalls++
			writeTitles = append(writeTitles, userMsg)
			content = `{"zh_title":"多国联合签署红海航运安全护航协定","zh_summary":"多国海事与外交部门发布联合声明，正式启动红海关键航道联合护航机制并公布执行细则。","selection_reason":"涉及全球航运通道与重大国际外交协作，符合国际新闻精选标准"}`
		case "mock-prescreen-model":
			prescreenCalls++
			content = `{"results":[]}`
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, 800, 300))
	})

	configureAllModelSteps(t, h, owner, llmBase, 1.0, 2.0)
	for _, extra := range []struct{ step, model string }{
		{"embedding", "BAAI/bge-m3"},
		{"event_group", "mock-event-group-model"},
	} {
		r, b := h.DoJSON(owner, http.MethodPut, "/admin/api/models/"+extra.step, map[string]any{
			"base_url": llmBase,
			"model":    extra.model,
			"api_key":  "sk-test",
			"enabled":  true,
		})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("configure %s failed: %d %s", extra.step, r.StatusCode, string(b))
		}
	}

	// 1. Source 1 (Tier 3, very long body) -> genuine report #1.
	feed1 := h.HandleExternalXML("/feeds/qual-s1.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>红海航运协定三级媒体长篇报道</title>
  <link>https://example.com/qual-s1</link>
  <description>`+strings.Repeat("这是一篇来自三级媒体的非常详细的长篇背景报道，介绍红海航运安全协定谈判始末。", 25)+`</description>
</item></channel></rss>`)
	src1 := mustCreateSource(t, h, owner, map[string]any{
		"name":         "Tier3SecretMediaName",
		"kind":         "rss",
		"url":          feed1,
		"tier":         3,
		"interest_ids": []int64{worldID},
	})
	mustCollectAndRunPipeline(t, h, owner, src1)

	// 2. Source 2 (Tier 1, short body) -> genuine report #2.
	feed2 := h.HandleExternalXML("/feeds/qual-s2.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>红海航运协定一级官方简讯</title>
  <link>https://example.com/qual-s2</link>
  <description>官方简讯：确认签署红海航运护航协定。</description>
</item></channel></rss>`)
	src2 := mustCreateSource(t, h, owner, map[string]any{
		"name":         "Tier1BriefOffice",
		"kind":         "rss",
		"url":          feed2,
		"tier":         1,
		"interest_ids": []int64{worldID},
	})
	mustCollectAndRunPipeline(t, h, owner, src2)

	// 3. Source 3 (Tier 3, FALSE MERGE unrelated sports article) -> pushes raw count to 3, triggering member review!
	feed3 := h.HandleExternalXML("/feeds/qual-s3-false.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>本地港口帆船邀请赛周末开幕</title>
  <link>https://example.com/qual-s3-false</link>
  <description>沿海城市举办年度港口帆船邀请赛，吸引多支业余船队参赛。</description>
</item></channel></rss>`)
	src3 := mustCreateSource(t, h, owner, map[string]any{
		"name":         "SportsFalseMerge",
		"kind":         "rss",
		"url":          feed3,
		"tier":         3,
		"interest_ids": []int64{worldID},
	})
	mustCollectAndRunPipeline(t, h, owner, src3)

	// Member review MUST have run once and detached the false-merge sports article -> remaining 2 sources < 3 -> ZERO scoring/writing!
	mu.Lock()
	rc1, sc1, wc1 := reviewCalls, len(scorePrompts), writeCalls
	mu.Unlock()
	if rc1 != 1 {
		t.Fatalf("expected 1 member review call when raw count hit 3, got %d", rc1)
	}
	if sc1 != 0 || wc1 != 0 {
		t.Fatalf("expected ZERO score/write calls after false merge removed (count dropped to 2), got score=%d write=%d", sc1, wc1)
	}

	// Neither the 2-source shipping candidate nor the detached 1-source sports candidate is qualified -> /api/events/hot stays clean!
	_, hotAfterFalseBody := h.DoJSON(owner, http.MethodGet, "/api/events/hot", nil)
	var hotAfterFalse []domain.HotEvent
	_ = json.Unmarshal(hotAfterFalseBody, &hotAfterFalse)
	if len(hotAfterFalse) != 0 {
		t.Fatalf("expected 0 hot events before qualification, got %+v", hotAfterFalse)
	}
	// Verify via diagnostics that the 3 materials now span 2 distinct events (sports detached into its own event).
	_, diagFalseBody := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var diagFalse []domain.MaterialDiagnostic
	_ = json.Unmarshal(diagFalseBody, &diagFalse)
	evSet := map[int64]int{}
	for _, d := range diagFalse {
		if d.EventGrouping == nil || d.EventGrouping.EventID == nil {
			t.Fatalf("expected every material to belong to an event, got %+v", d)
		}
		evSet[*d.EventGrouping.EventID]++
	}
	if len(evSet) != 2 {
		t.Fatalf("expected 2 separate events after detaching false merge, got %+v", evSet)
	}

	// 4. Source 4 (Tier 1, FULL complete body!) -> genuine report #3 -> reaches 3 genuine independent sources!
	feed4 := h.HandleExternalXML("/feeds/qual-s4-rep.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>红海航运安全协定一级官方完整公报</title>
  <link>https://example.com/qual-s4-rep</link>
  <description>`+strings.Repeat("官方完整公报详细列出红海航运安全护航协定的缔约方义务、联合巡航海域坐标与应急通报流程。", 12)+`</description>
</item></channel></rss>`)
	src4 := mustCreateSource(t, h, owner, map[string]any{
		"name":         "UNMaritimeOfficialSecretName",
		"kind":         "rss",
		"url":          feed4,
		"tier":         1,
		"interest_ids": []int64{worldID},
	})
	mustCollectAndRunPipeline(t, h, owner, src4)

	mu.Lock()
	rc2, sc2, wc2 := reviewCalls, len(scorePrompts), writeCalls
	promptsCopy := append([]string(nil), scorePrompts...)
	scoredCopy := append([]string(nil), scoredTitles...)
	mu.Unlock()

	if rc2 != 2 {
		t.Fatalf("expected 2nd member review call upon 3rd genuine report, got %d", rc2)
	}
	if sc2 != 2 {
		t.Fatalf("expected exactly 2 independent blind score calls for representative material, got %d", sc2)
	}
	if wc2 != 1 {
		t.Fatalf("expected exactly 1 Chinese write call, got %d", wc2)
	}

	// Verify representative material was the Tier 1 + longest body (src4), NOT Tier 3 (src1) and NOT short Tier 1 (src2)!
	for i, txt := range scoredCopy {
		if !strings.Contains(txt, "红海航运安全协定一级官方完整公报") {
			t.Fatalf("score attempt %d should evaluate Tier-1 full-body representative material, got: %s", i+1, txt)
		}
	}

	// Verify blind scoring strictly excluded source name, source tier, thresholds, and URL!
	for i, p := range promptsCopy {
		for _, forbidden := range []string{"UNMaritimeOfficialSecretName", "官方一手", "门槛", "55", "https://example.com/qual-s4-rep"} {
			if strings.Contains(p, forbidden) {
				t.Fatalf("BLIND SCORING LEAK in attempt %d: prompt contained %q", i+1, forbidden)
			}
		}
	}

	// Verify event is marked qualified_hot=true in /api/events/hot and visible to both owner and guest!
	_, hotFinalBody := h.DoJSON(guest, http.MethodGet, "/api/events/hot", nil)
	var hotFinal []domain.HotEvent
	_ = json.Unmarshal(hotFinalBody, &hotFinal)
	var qualEv *domain.HotEvent
	for i := range hotFinal {
		if hotFinal[i].UniqueSourceCount == 3 {
			qualEv = &hotFinal[i]
		}
	}
	if qualEv == nil || !qualEv.QualifiedHot || qualEv.QualifiedHotAt == nil {
		t.Fatalf("expected event with 3 unique sources marked qualified_hot=true, got %+v", hotFinal)
	}

	// Verify promoted 精选 is displayed on 国际新闻 interest page, homepage, and event detail page!
	intResp, intHTML := h.GetHTML(guest, "/interests/world")
	if intResp.StatusCode != http.StatusOK || !strings.Contains(intHTML, "多国联合签署红海航运安全护航协定") {
		t.Fatalf("expected promoted selection on /interests/world, status=%d", intResp.StatusCode)
	}
	homeResp, homeHTML := h.GetHTML(guest, "/")
	if homeResp.StatusCode != http.StatusOK || !strings.Contains(homeHTML, "多国联合签署红海航运安全护航协定") || !strings.Contains(homeHTML, "达标热门事件") {
		t.Fatalf("expected promoted selection and 达标热门事件 badge on homepage, status=%d", homeResp.StatusCode)
	}
	evResp, evHTML := h.GetHTML(guest, fmt.Sprintf("/events/%d", qualEv.ID))
	if evResp.StatusCode != http.StatusOK || !strings.Contains(evHTML, "多国联合签署红海航运安全护航协定") || !strings.Contains(evHTML, "达标热门事件") {
		t.Fatalf("expected promoted selection and 达标热门事件 badge on /events/%d, status=%d", qualEv.ID, evResp.StatusCode)
	}

	// Verify idempotency: re-running pipeline produces ZERO extra paid calls.
	runResp, runBody := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runResp.StatusCode != http.StatusOK {
		t.Fatalf("idempotent pipeline run failed: %d %s", runResp.StatusCode, string(runBody))
	}
	mu.Lock()
	rc3, sc3, wc3 := reviewCalls, len(scorePrompts), writeCalls
	mu.Unlock()
	if rc3 != 2 || sc3 != 2 || wc3 != 1 {
		t.Fatalf("re-running pipeline must be idempotent (no extra paid calls), got review=%d score=%d write=%d", rc3, sc3, wc3)
	}
}

func extractMaterialIDBySnippet(prompt, snippet string) int64 {
	var curID int64
	for _, line := range strings.Split(prompt, "\n") {
		if idx := strings.Index(line, "material_id="); idx >= 0 {
			var id int64
			if _, err := fmt.Sscanf(line[idx+len("material_id="):], "%d", &id); err == nil && id > 0 {
				curID = id
			}
		}
		if curID > 0 && strings.Contains(line, snippet) {
			return curID
		}
	}
	return 0
}

func extractAllMaterialIDsExcept(prompt string, exclude int64) []int64 {
	var out []int64
	for _, line := range strings.Split(prompt, "\n") {
		idx := strings.Index(line, "material_id=")
		if idx < 0 {
			continue
		}
		var id int64
		if _, err := fmt.Sscanf(line[idx+len("material_id="):], "%d", &id); err == nil && id > 0 && id != exclude {
			out = append(out, id)
		}
	}
	return out
}

func formatInt64SliceJSON(ids []int64) string {
	raw, _ := json.Marshal(ids)
	return string(raw)
}

func TestHeatDrivenCrossDomainDiscoveryAndDedup(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 11, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	aiID := mustCreateInterest(t, h, owner, map[string]any{
		"name":             "AI",
		"slug":             "ai",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": "重点纳入 AI 芯片、模型与监管重大变化",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  76,
	})
	finID := mustCreateInterest(t, h, owner, map[string]any{
		"name":             "财经",
		"slug":             "finance",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": "重点纳入央行与跨国资本市场政策变化",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  76,
	})
	privPerItemID := mustCreateInterest(t, h, owner, map[string]any{
		"name":             "私密研报",
		"slug":             "private-research",
		"visibility":       "private",
		"selection_mode":   "per_item",
		"selection_prompt": "内部跟踪政策与供应链风险",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  76,
	})
	worldID := mustCreateInterest(t, h, owner, map[string]any{
		"name":             "国际新闻",
		"slug":             "world",
		"visibility":       "public",
		"selection_mode":   "heat_driven",
		"selection_prompt": "国际经贸与科技外交重大事件",
		"threshold_tier1":  55,
		"threshold_tier2":  60,
		"threshold_tier3":  68,
		"heat_min_sources": 2,
	})
	privHeatID := mustCreateInterest(t, h, owner, map[string]any{
		"name":             "绝密舆情",
		"slug":             "secret-news",
		"visibility":       "private",
		"selection_mode":   "heat_driven",
		"selection_prompt": "私密舆情事件追踪",
		"threshold_tier1":  55,
		"threshold_tier2":  60,
		"threshold_tier3":  68,
		"heat_min_sources": 2,
	})

	var (
		mu                  sync.Mutex
		prescreenLog        []string
		scoreCallsByKey     = map[string]int{}
		writeCallsByKey     = map[string]int{}
	)

	embedEndpoint := h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vec := []float32{0.0, 0.0, 1.0}
		switch {
		case strings.Contains(req.Input, "人工智能芯片出口管制"):
			vec = []float32{0.99, 0.14, 0.0}
		case strings.Contains(req.Input, "量子芯片全球联盟"):
			vec = []float32{0.14, 0.99, 0.0}
		case strings.Contains(req.Input, "秘密内部供应链"):
			vec = []float32{0.0, 0.14, 0.99}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse(vec))
	})
	llmBase := strings.TrimSuffix(embedEndpoint, "/embeddings")

	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var sysMsg, userMsg string
		for _, m := range req.Messages {
			if m.Role == "system" {
				sysMsg += m.Content + "\n"
			}
			if m.Role == "user" {
				userMsg += m.Content + "\n"
			}
		}

		mu.Lock()
		var content string
		switch req.Model {
		case "mock-event-group-model":
			if strings.Contains(userMsg, "待复核成员资料列表") {
				keepIDs := extractAllMaterialIDsExcept(userMsg, -1)
				content = fmt.Sprintf(`{"keep_material_ids":%s,"remove_material_ids":[],"roundup_material_ids":[],"reason":"成员一致"}`, formatInt64SliceJSON(keepIDs))
			} else {
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"量子芯片全球联盟成立","event_summary":"多方成立量子芯片研发联盟。","reason":"新建事件"}`
			}
		case "mock-prescreen-model":
			prescreenLog = append(prescreenLog, sysMsg+" || "+userMsg)
			switch {
			case strings.Contains(userMsg, "人工智能芯片出口管制"):
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"直接影响AI算力芯片"},{"interest_id":%d,"verdict":"PASS","reason":"影响跨国贸易"},{"interest_id":%d,"verdict":"BLOCK","reason":"与私密研报无关"}]}`, aiID, finID, privPerItemID)
			case strings.Contains(userMsg, "量子芯片全球联盟"):
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"AI相关"},{"interest_id":%d,"verdict":"BLOCK","reason":"无财经影响"},{"interest_id":%d,"verdict":"BLOCK","reason":"无关"}]}`, aiID, finID, privPerItemID)
			case strings.Contains(userMsg, "秘密内部供应链"):
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"命中私密研报"}]}`, privPerItemID)
			default:
				content = `{"results":[]}`
			}
		case "mock-score-model":
			interestName := extractInterestLine(sysMsg)
			key := interestName
			switch {
			case strings.Contains(userMsg, "人工智能芯片出口管制"):
				key = "chip:" + interestName
			case strings.Contains(userMsg, "量子芯片全球联盟"):
				key = "quantum:" + interestName
			case strings.Contains(userMsg, "秘密内部供应链"):
				key = "secret:" + interestName
			}
			scoreCallsByKey[key]++
			if key == "chip:财经" {
				// Reject in 财经 (65 < Tier 3 threshold 76) to verify per-interest threshold still applies!
				content = `{"score":65,"reason":"财经直接量化数据不足"}`
			} else {
				content = `{"score":84,"reason":"重大事件高价值"}`
			}
		case "mock-write-model":
			interestName := extractWriteInterestLine(sysMsg)
			writeCallsByKey[interestName]++
			switch {
			case strings.Contains(userMsg, "人工智能芯片出口管制"):
				content = fmt.Sprintf(`{"zh_title":"【%s精选】多国签署人工智能芯片出口管制联合协议","zh_summary":"多国发布人工智能高端芯片出口管制联合协议，明确算力阈值与许可审查周期。","selection_reason":"重大跨界科技政策"}`, interestName)
			case strings.Contains(userMsg, "量子芯片全球联盟"):
				content = fmt.Sprintf(`{"zh_title":"【%s精选】量子芯片全球联盟正式成立","zh_summary":"多国研究机构与企业联合成立量子芯片研发联盟。","selection_reason":"前沿算力进展"}`, interestName)
			default:
				content = fmt.Sprintf(`{"zh_title":"【%s精选】秘密内部供应链警报","zh_summary":"私密信源确认内部供应链出现异动。","selection_reason":"私密关注"}`, interestName)
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, 500, 200))
	})

	configureAllModelSteps(t, h, owner, llmBase, 1.0, 2.0)
	for _, extra := range []struct{ step, model string }{
		{"embedding", "BAAI/bge-m3"},
		{"event_group", "mock-event-group-model"},
	} {
		r, b := h.DoJSON(owner, http.MethodPut, "/admin/api/models/"+extra.step, map[string]any{
			"base_url": llmBase,
			"model":    extra.model,
			"api_key":  "sk-test",
			"enabled":  true,
		})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("configure %s failed: %d %s", extra.step, r.StatusCode, string(b))
		}
	}

	// --- Scenario A: Heat-driven event qualifies -> cross-domain discovery promotes into AI (PASS & high score), rejects 财经 (low score), skips 私密研报 (BLOCK) ---
	chipFeed1 := h.HandleExternalXML("/feeds/cd-chip-1.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>多国签署人工智能芯片出口管制联合协议</title>
  <link>https://example.com/cd-chip-1</link>
  <description>多家国际机构联合发布人工智能芯片出口管制框架，规定先进制程与算力许可细则。</description>
</item></channel></rss>`)
	chipFeed2 := h.HandleExternalXML("/feeds/cd-chip-2.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>人工智能芯片出口管制联合协议落地，各国启动审查</title>
  <link>https://example.com/cd-chip-2</link>
  <description>第二家国际媒体报道人工智能芯片出口管制协议签署后的行业影响。</description>
</item></channel></rss>`)
	sChip1 := mustCreateSource(t, h, owner, map[string]any{"name": "WorldNewsA", "kind": "rss", "url": chipFeed1, "tier": 3, "interest_ids": []int64{worldID}})
	sChip2 := mustCreateSource(t, h, owner, map[string]any{"name": "WorldNewsB", "kind": "rss", "url": chipFeed2, "tier": 3, "interest_ids": []int64{worldID}})
	mustCollectAndRunPipeline(t, h, owner, sChip1)
	mustCollectAndRunPipeline(t, h, owner, sChip2)

	// Verify BOTH 国际新闻 and AI have the promoted selection, while 财经 does NOT (score 65 < 76)!
	_, worldHTML := h.GetHTML(guest, "/interests/world")
	if !strings.Contains(worldHTML, "【国际新闻精选】多国签署人工智能芯片出口管制联合协议") {
		t.Fatalf("expected heat-driven selection on /interests/world")
	}
	_, aiHTML := h.GetHTML(guest, "/interests/ai")
	if !strings.Contains(aiHTML, "【AI精选】多国签署人工智能芯片出口管制联合协议") {
		t.Fatalf("expected cross-domain promoted selection on /interests/ai")
	}
	_, finHTML := h.GetHTML(guest, "/interests/finance")
	if strings.Contains(finHTML, "人工智能芯片出口管制") {
		t.Fatalf("rejected cross-domain candidate must NOT appear on /interests/finance")
	}

	mu.Lock()
	chipWorldScore := scoreCallsByKey["chip:国际新闻"]
	chipAIScore := scoreCallsByKey["chip:AI"]
	chipFinScore := scoreCallsByKey["chip:财经"]
	chipPrivScore := scoreCallsByKey["chip:私密研报"]
	prescreenCountA := len(prescreenLog)
	mu.Unlock()
	if chipWorldScore != 2 || chipAIScore != 2 || chipFinScore != 2 || chipPrivScore != 0 {
		t.Fatalf("unexpected score call counts: world=%d ai=%d fin=%d priv=%d", chipWorldScore, chipAIScore, chipFinScore, chipPrivScore)
	}
	if prescreenCountA != 1 {
		t.Fatalf("expected exactly 1 cross-domain prescreen call for Scenario A, got %d", prescreenCountA)
	}

	// Re-running pipeline MUST NOT re-trigger cross-domain prescreen or scoring.
	runResp, _ := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runResp.StatusCode != http.StatusOK {
		t.Fatalf("idempotent run failed: %d", runResp.StatusCode)
	}
	mu.Lock()
	if len(prescreenLog) != prescreenCountA {
		t.Fatalf("cross-domain prescreen must not re-trigger on re-run: before=%d after=%d", prescreenCountA, len(prescreenLog))
	}
	mu.Unlock()

	// --- Scenario B: Event ALREADY has a 精选 in AI -> qualifying in 国际新闻 MUST NOT re-prescreen or duplicate in AI! ---
	qAIFeed := h.HandleExternalXML("/feeds/cd-q-ai.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>量子芯片全球联盟正式成立，首发技术路线图</title>
  <link>https://example.com/cd-q-ai</link>
  <description>官方宣布成立量子芯片全球联盟。</description>
</item></channel></rss>`)
	sQAI := mustCreateSource(t, h, owner, map[string]any{"name": "AIOfficialQ", "kind": "rss", "url": qAIFeed, "tier": 1, "interest_ids": []int64{aiID}})
	mustCollectAndRunPipeline(t, h, owner, sQAI)

	// Now 2 world news sources report the SAME event (same embedding vector -> free-merged into the quantum event).
	qWorld1 := h.HandleExternalXML("/feeds/cd-q-w1.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>量子芯片全球联盟成立引发多国科技界关注</title>
  <link>https://example.com/cd-q-w1</link>
  <description>国际媒体报道量子芯片全球联盟成立。</description>
</item></channel></rss>`)
	qWorld2 := h.HandleExternalXML("/feeds/cd-q-w2.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>量子芯片全球联盟获多国政府资助支持</title>
  <link>https://example.com/cd-q-w2</link>
  <description>第二家国际媒体报道量子芯片全球联盟进展。</description>
</item></channel></rss>`)
	sQW1 := mustCreateSource(t, h, owner, map[string]any{"name": "WorldQ1", "kind": "rss", "url": qWorld1, "tier": 3, "interest_ids": []int64{worldID}})
	sQW2 := mustCreateSource(t, h, owner, map[string]any{"name": "WorldQ2", "kind": "rss", "url": qWorld2, "tier": 3, "interest_ids": []int64{worldID}})
	mustCollectAndRunPipeline(t, h, owner, sQW1)
	mustCollectAndRunPipeline(t, h, owner, sQW2)

	mu.Lock()
	qAIScores := scoreCallsByKey["quantum:AI"]
	lastPrescreenB := prescreenLog[len(prescreenLog)-1]
	mu.Unlock()
	// AI was scored ONLY ONCE (2 attempts for sQAI), NEVER re-scored by cross-domain discovery!
	if qAIScores != 2 {
		t.Fatalf("event already selected in AI must NOT be re-scored by cross-domain discovery, got quantum:AI scores=%d", qAIScores)
	}
	if strings.Contains(lastPrescreenB, fmt.Sprintf("interest_id=%d", aiID)) {
		t.Fatalf("cross-domain prescreen prompt should exclude AI because event already has a selection in AI: %s", lastPrescreenB)
	}

	// --- Scenario C: Private-only heat_driven source MUST NOT leak into public per_item interests (AI / 财经)! ---
	privFeed1 := h.HandleExternalXML("/feeds/cd-priv-1.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>秘密内部供应链警报一号</title>
  <link>https://example.com/cd-priv-1</link>
  <description>私密内部舆情渠道报告秘密内部供应链警报。</description>
</item></channel></rss>`)
	privFeed2 := h.HandleExternalXML("/feeds/cd-priv-2.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>秘密内部供应链警报二号确认</title>
  <link>https://example.com/cd-priv-2</link>
  <description>第二家私密内部舆情渠道确认秘密内部供应链警报。</description>
</item></channel></rss>`)
	sPriv1 := mustCreateSource(t, h, owner, map[string]any{"name": "PrivSrc1", "kind": "rss", "url": privFeed1, "tier": 1, "interest_ids": []int64{privHeatID}})
	sPriv2 := mustCreateSource(t, h, owner, map[string]any{"name": "PrivSrc2", "kind": "rss", "url": privFeed2, "tier": 1, "interest_ids": []int64{privHeatID}})
	mustCollectAndRunPipeline(t, h, owner, sPriv1)
	mustCollectAndRunPipeline(t, h, owner, sPriv2)

	// Verify private heat event promoted into private 私密研报 (owner visible), NEVER into public AI/财经, and ZERO guest leak!
	_, ownerPrivResHTML := h.GetHTML(owner, "/interests/private-research")
	if !strings.Contains(ownerPrivResHTML, "秘密内部供应链警报") {
		t.Fatalf("expected private heat event to cross-discover into private per_item interest for owner")
	}
	_, guestHomeHTML := h.GetHTML(guest, "/")
	_, guestAIHTML := h.GetHTML(guest, "/interests/ai")
	if strings.Contains(guestHomeHTML, "秘密内部供应链") || strings.Contains(guestAIHTML, "秘密内部供应链") {
		t.Fatalf("SECURITY LEAK: private heat-driven source leaked to guest!")
	}
	mu.Lock()
	if scoreCallsByKey["secret:AI"] != 0 || scoreCallsByKey["secret:财经"] != 0 {
		t.Fatalf("private-only heat source must NOT be scored for public per_item interests, got AI=%d fin=%d", scoreCallsByKey["secret:AI"], scoreCallsByKey["secret:财经"])
	}
	mu.Unlock()
}

func extractWriteInterestLine(sysMsg string) string {
	for _, line := range strings.Split(sysMsg, "\n") {
		if strings.HasPrefix(line, "目标关注领域：") {
			return strings.TrimSpace(strings.TrimPrefix(line, "目标关注领域："))
		}
		if strings.HasPrefix(line, "关注领域：") {
			return strings.TrimSpace(strings.TrimPrefix(line, "关注领域："))
		}
	}
	return ""
}

func TestHeatDrivenBudgetCircuitBreakerAndMidFlightResume(t *testing.T) {
	h := testkit.NewHarness(t)
	// Start on Dec 31 20:00 Asia/Shanghai so +5h crosses into Jan 1 (new calendar month) while staying inside the 48h window!
	h.Clock.Set(time.Date(2026, 12, 31, 20, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	aiID := mustCreateInterest(t, h, owner, map[string]any{
		"name":             "AI",
		"slug":             "ai",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": "重点纳入 AI 算力与基础模型政策",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  76,
	})
	worldID := mustCreateInterest(t, h, owner, map[string]any{
		"name":             "国际新闻",
		"slug":             "world",
		"visibility":       "public",
		"selection_mode":   "heat_driven",
		"selection_prompt": "重点纳入跨国重大政策与科技协议",
		"threshold_tier1":  55,
		"threshold_tier2":  60,
		"threshold_tier3":  68,
		"heat_min_sources": 3,
	})

	var (
		mu             sync.Mutex
		embedCalls     int
		paidByModel    = map[string]int{}
		paidDuringTrip int
		trippedPhase   bool
	)

	embedEndpoint := h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		embedCalls++
		mu.Unlock()
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vec := []float32{0.0, 0.0, 1.0}
		if strings.Contains(req.Input, "全球算力电力协定") {
			vec = []float32{0.98, 0.20, 0.0}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse(vec))
	})
	llmBase := strings.TrimSuffix(embedEndpoint, "/embeddings")

	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var sysMsg, userMsg string
		for _, m := range req.Messages {
			if m.Role == "system" {
				sysMsg += m.Content + "\n"
			}
			if m.Role == "user" {
				userMsg += m.Content + "\n"
			}
		}

		mu.Lock()
		paidByModel[req.Model]++
		if trippedPhase {
			paidDuringTrip++
		}
		var content string
		switch req.Model {
		case "mock-prescreen-model":
			if strings.Contains(userMsg, "熔断触发器") {
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"BLOCK","reason":"仅用于触发熔断"}]}`, aiID)
			} else {
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"涉及AI算力电力基建"}]}`, aiID)
			}
		case "mock-event-group-model":
			keepIDs := extractAllMaterialIDsExcept(userMsg, -1)
			content = fmt.Sprintf(`{"event_title":"多国签署全球算力电力协定","event_summary":"多国发布算力中心绿色电力互认协定。","keep_material_ids":%s,"remove_material_ids":[],"roundup_material_ids":[],"reason":"三家信源一致"}`, formatInt64SliceJSON(keepIDs))
		case "mock-score-model":
			content = `{"score":85,"reason":"重大跨界基建协定"}`
		case "mock-write-model":
			interestName := extractWriteInterestLine(sysMsg)
			content = fmt.Sprintf(`{"zh_title":"【%s精选】多国签署全球算力电力协定","zh_summary":"多国正式签署全球算力数据中心电力配额与跨境互认协定。","selection_reason":"重大跨界算力基础设施协定"}`, interestName)
		}
		mu.Unlock()

		// Pricing: $25/1M input + $50/1M output -> 1000 in + 500 out = $0.025 + $0.025 = $0.05 per paid call!
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, 1000, 500))
	})

	// Configure all paid steps at $25/1M in, $50/1M out ($0.05/call) + free embedding.
	configureAllModelSteps(t, h, owner, llmBase, 25.0, 50.0)
	for _, extra := range []struct {
		step, model string
		inP, outP   float64
	}{
		{"embedding", "BAAI/bge-m3", 0, 0},
		{"event_group", "mock-event-group-model", 25.0, 50.0},
	} {
		r, b := h.DoJSON(owner, http.MethodPut, "/admin/api/models/"+extra.step, map[string]any{
			"base_url":           llmBase,
			"model":              extra.model,
			"api_key":            "sk-test",
			"input_price_per_1m": extra.inP,
			"output_price_per_1m": extra.outP,
			"enabled":            true,
		})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("configure %s failed: %d %s", extra.step, r.StatusCode, string(b))
		}
	}

	// 1. Set December monthly budget to $0.05 and trip it with one per_item prescreen call.
	bResp, bBody := h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{"monthly_limit_usd": 0.05})
	if bResp.StatusCode != http.StatusOK {
		t.Fatalf("set budget failed: %d %s", bResp.StatusCode, string(bBody))
	}
	tripFeed := h.HandleExternalXML("/feeds/cb-trip.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>熔断触发器资料</title>
  <link>https://example.com/cb-trip</link>
  <description>用于触发 2026-12 月度预算熔断。</description>
</item></channel></rss>`)
	tripSrc := mustCreateSource(t, h, owner, map[string]any{"name": "TripSrc", "kind": "rss", "url": tripFeed, "tier": 3, "interest_ids": []int64{aiID}})
	mustCollectAndRunPipeline(t, h, owner, tripSrc)

	_, statusBody := h.DoJSON(owner, http.MethodGet, "/admin/api/budget", nil)
	var bStatus domain.BudgetStatus
	_ = json.Unmarshal(statusBody, &bStatus)
	if !bStatus.Tripped {
		t.Fatalf("expected 2026-12 budget to be tripped, got %+v", bStatus)
	}

	// 2. While 预算熔断 is active, collect 3 independent 热度驱动 sources -> MUST ingest, embed, and free-group with ZERO paid calls!
	mu.Lock()
	trippedPhase = true
	embedBefore := embedCalls
	mu.Unlock()

	for i := 1; i <= 3; i++ {
		feedURL := h.HandleExternalXML(fmt.Sprintf("/feeds/cb-world-%d.xml", i), fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>全球算力电力协定第 %d 家媒体报道</title>
  <link>https://example.com/cb-world-%d</link>
  <description>多国达成全球算力电力协定，第 %d 家独立信源详细报道。</description>
</item></channel></rss>`, i, i, i))
		srcID := mustCreateSource(t, h, owner, map[string]any{
			"name":         fmt.Sprintf("WorldCBSrc%d", i),
			"kind":         "rss",
			"url":          feedURL,
			"tier":         i, // tiers 1, 2, 3 -> tier 1 will be picked as representative after recovery
			"interest_ids": []int64{worldID},
		})
		cResp, cBody := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
		if cResp.StatusCode != http.StatusOK {
			t.Fatalf("collect during budget trip failed: %d %s", cResp.StatusCode, string(cBody))
		}
	}

	runTripResp, runTripBody := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runTripResp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run during budget trip failed: %d %s", runTripResp.StatusCode, string(runTripBody))
	}
	var tripSummary domain.PipelineRunSummary
	_ = json.Unmarshal(runTripBody, &tripSummary)
	if !tripSummary.BudgetTripped {
		t.Fatalf("expected BudgetTripped=true in pipeline run summary, got %+v", tripSummary)
	}

	mu.Lock()
	embedAdded := embedCalls - embedBefore
	tripPaid := paidDuringTrip
	trippedPhase = false
	mu.Unlock()
	if embedAdded != 3 {
		t.Fatalf("expected 3 free embedding calls during 预算熔断, got %d", embedAdded)
	}
	if tripPaid != 0 {
		t.Fatalf("expected ZERO paid chat calls during 预算熔断, got %d", tripPaid)
	}

	// Verify all 3 materials were grouped into 1 candidate event (not yet qualified_hot and NOT yet on /api/events/hot because paid review/scoring is paused).
	_, hotTripBody := h.DoJSON(owner, http.MethodGet, "/api/events/hot", nil)
	var hotTrip []domain.HotEvent
	_ = json.Unmarshal(hotTripBody, &hotTrip)
	if len(hotTrip) != 0 {
		t.Fatalf("unqualified heat_driven candidate during 预算熔断 must stay off /api/events/hot, got %+v", hotTrip)
	}
	tripEvID := mustAssertSingleCandidateEventID(t, h, owner, 3)
	_, tripEvDetailBody := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/api/events/%d", tripEvID), nil)
	var tripEvDetail domain.EventDetail
	_ = json.Unmarshal(tripEvDetailBody, &tripEvDetail)
	if tripEvDetail.Event.UniqueSourceCount != 3 || tripEvDetail.Event.QualifiedHot {
		t.Fatalf("expected 1 free-grouped unqualified event with 3 sources during 预算熔断, got %+v", tripEvDetail.Event)
	}

	// 3. Advance clock +5h to 2027-01-01 01:00 (Asia/Shanghai new calendar month -> budget resets!).
	// Set monthly budget to $0.25 (5 paid calls @ $0.05: review + 2 world scores + world write + cross-domain prescreen),
	// so it trips right BEFORE AI cross-domain scoring to verify mid-flight checkpoint resume!
	h.Clock.Advance(5 * time.Hour)
	owner = h.LoginAsOwner()
	bResp2, bBody2 := h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{"monthly_limit_usd": 0.25})
	if bResp2.StatusCode != http.StatusOK {
		t.Fatalf("set Jan budget $0.25 failed: %d %s", bResp2.StatusCode, string(bBody2))
	}

	runJan1Resp, runJan1Body := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runJan1Resp.StatusCode != http.StatusOK {
		t.Fatalf("Jan pipeline run 1 failed: %d %s", runJan1Resp.StatusCode, string(runJan1Body))
	}
	var jan1Summary domain.PipelineRunSummary
	_ = json.Unmarshal(runJan1Body, &jan1Summary)
	if !jan1Summary.BudgetTripped {
		t.Fatalf("expected Jan budget ($0.25) to trip after 5 paid calls before AI scoring; got %+v", jan1Summary)
	}

	// Verify event is marked qualified_hot=true, enters /api/events/hot, 国际新闻 selection is published, and AI is paused at pending!
	_, hotMidBody := h.DoJSON(guest, http.MethodGet, "/api/events/hot", nil)
	var hotMid []domain.HotEvent
	_ = json.Unmarshal(hotMidBody, &hotMid)
	if len(hotMid) != 1 || !hotMid[0].QualifiedHot {
		t.Fatalf("expected event marked qualified_hot=true after Jan recovery, got %+v", hotMid)
	}
	_, worldHTML := h.GetHTML(guest, "/interests/world")
	if !strings.Contains(worldHTML, "【国际新闻精选】多国签署全球算力电力协定") {
		t.Fatalf("expected promoted 国际新闻 selection after Jan month recovery")
	}
	_, aiHTMLMid := h.GetHTML(guest, "/interests/ai")
	if strings.Contains(aiHTMLMid, "多国签署全球算力电力协定") {
		t.Fatalf("AI cross-domain selection should still be paused when budget tripped before AI scoring")
	}

	// 4. Raise monthly limit to $10.00 -> Phase 3 resumes pending AI cross-domain selection with ZERO duplicate calls!
	bResp3, bBody3 := h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{"monthly_limit_usd": 10.00})
	if bResp3.StatusCode != http.StatusOK {
		t.Fatalf("raise Jan budget failed: %d %s", bResp3.StatusCode, string(bBody3))
	}
	runJan2Resp, runJan2Body := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runJan2Resp.StatusCode != http.StatusOK {
		t.Fatalf("Jan pipeline run 2 failed: %d %s", runJan2Resp.StatusCode, string(runJan2Body))
	}
	var jan2Summary domain.PipelineRunSummary
	_ = json.Unmarshal(runJan2Body, &jan2Summary)
	if jan2Summary.BudgetTripped {
		t.Fatalf("expected budget untripped after raising limit to $10.00, got %+v", jan2Summary)
	}

	_, aiHTMLFinal := h.GetHTML(guest, "/interests/ai")
	if !strings.Contains(aiHTMLFinal, "【AI精选】多国签署全球算力电力协定") {
		t.Fatalf("expected resumed cross-domain AI selection on /interests/ai")
	}

	// Verify exact total paid call counts across the entire lifecycle (no duplicate review, prescreen, score, or write):
	// prescreen: 1 (Dec trip) + 1 (cross-domain) = 2
	// event_group: 1 (member review)
	// score: 2 (国际新闻) + 2 (AI) = 4
	// write: 1 (国际新闻) + 1 (AI) = 2
	mu.Lock()
	gotPre := paidByModel["mock-prescreen-model"]
	gotGrp := paidByModel["mock-event-group-model"]
	gotSco := paidByModel["mock-score-model"]
	gotWri := paidByModel["mock-write-model"]
	mu.Unlock()
	if gotPre != 2 || gotGrp != 1 || gotSco != 4 || gotWri != 2 {
		t.Fatalf("unexpected paid call totals (duplicate calls detected?): prescreen=%d event_group=%d score=%d write=%d",
			gotPre, gotGrp, gotSco, gotWri)
	}
}

func TestHeatDrivenNotStarvedByUnconfiguredPrescreen(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 14, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	// Create both a per_item interest (with pending material) and a heat_driven interest,
	// while intentionally leaving the prescreen model UNCONFIGURED!
	aiID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "AI", "slug": "ai", "visibility": "public", "selection_mode": "per_item",
	})
	worldID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "国际新闻", "slug": "world", "visibility": "public", "selection_mode": "heat_driven", "heat_min_sources": 2,
	})

	embedEndpoint := h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse([]float32{0.95, 0.31, 0.0}))
	})
	llmBase := strings.TrimSuffix(embedEndpoint, "/embeddings")

	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var content string
		switch req.Model {
		case "mock-score-model":
			content = `{"score":80,"reason":"重大新闻"}`
		case "mock-write-model":
			content = `{"zh_title":"【国际新闻】未配预筛也能正常精选","zh_summary":"即使预筛模型未配置，热度驱动关注领域仍独立完成评分与写作。","selection_reason":"重大国际新闻"}`
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, 200, 100))
	})

	// Configure ONLY embedding, score, write (leave prescreen unconfigured!).
	for _, cfg := range []struct{ step, model string }{
		{"embedding", "BAAI/bge-m3"},
		{"score", "mock-score-model"},
		{"write", "mock-write-model"},
	} {
		r, b := h.DoJSON(owner, http.MethodPut, "/admin/api/models/"+cfg.step, map[string]any{
			"base_url": llmBase, "model": cfg.model, "api_key": "sk-test", "enabled": true,
		})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("configure %s failed: %d %s", cfg.step, r.StatusCode, string(b))
		}
	}

	// Insert a pending per_item material (would hit ErrModelNotConfigured on prescreen) AND 2 heat_driven sources.
	aiFeed := h.HandleExternalXML("/feeds/ns-ai.xml", `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><item><title>AI待预筛</title><link>https://example.com/ns-ai</link><description>等待预筛</description></item></channel></rss>`)
	sAI := mustCreateSource(t, h, owner, map[string]any{"name": "AISrc", "kind": "rss", "url": aiFeed, "tier": 1, "interest_ids": []int64{aiID}})
	_, _ = h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", sAI), nil)

	w1 := h.HandleExternalXML("/feeds/ns-w1.xml", `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><item><title>跨国峰会声明一号</title><link>https://example.com/ns-w1</link><description>跨国峰会发布联合声明。</description></item></channel></rss>`)
	w2 := h.HandleExternalXML("/feeds/ns-w2.xml", `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><item><title>跨国峰会声明二号</title><link>https://example.com/ns-w2</link><description>第二家媒体报道跨国峰会联合声明。</description></item></channel></rss>`)
	sw1 := mustCreateSource(t, h, owner, map[string]any{"name": "WS1", "kind": "rss", "url": w1, "tier": 1, "interest_ids": []int64{worldID}})
	sw2 := mustCreateSource(t, h, owner, map[string]any{"name": "WS2", "kind": "rss", "url": w2, "tier": 3, "interest_ids": []int64{worldID}})
	mustCollectAndRunPipeline(t, h, owner, sw1)
	mustCollectAndRunPipeline(t, h, owner, sw2)

	_, html := h.GetHTML(guest, "/interests/world")
	if !strings.Contains(html, "【国际新闻】未配预筛也能正常精选") {
		t.Fatalf("heat_driven selection must not be starved when prescreen model is unconfigured")
	}
}

func mustAssertSingleCandidateEventID(t *testing.T, h *testkit.Harness, owner *http.Client, expectedGroupedCount int) int64 {
	t.Helper()
	_, diagBody := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var diags []domain.MaterialDiagnostic
	if err := json.Unmarshal(diagBody, &diags); err != nil {
		t.Fatalf("unmarshal diagnostics: %v", err)
	}
	var eventID int64
	grouped := 0
	for _, d := range diags {
		if d.EventGrouping == nil || d.EventGrouping.EventID == nil {
			continue
		}
		grouped++
		if eventID == 0 {
			eventID = *d.EventGrouping.EventID
		} else if *d.EventGrouping.EventID != eventID {
			t.Fatalf("expected all grouped heat_driven materials in one candidate event (%d), also saw %d", eventID, *d.EventGrouping.EventID)
		}
	}
	if grouped != expectedGroupedCount || eventID == 0 {
		t.Fatalf("expected %d grouped materials in 1 candidate event, got grouped=%d eventID=%d", expectedGroupedCount, grouped, eventID)
	}
	return eventID
}

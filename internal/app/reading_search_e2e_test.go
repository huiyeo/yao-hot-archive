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

// TestMaterialDetailVisibilityAndContent verifies Slice 1:
// - Owner and guest can view visible material detail pages with Chinese title/summary/reason,
//   original URL, source/publish time, visibility-filtered interests, and event link.
// - Guest is strictly denied (404) when accessing a private-only material detail page or API.
// - On a material shared across a public and a private interest, guest sees only the public interest
//   and public selection without leaking private interest names or private selection content.
func TestMaterialDetailVisibilityAndContent(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	// 1. Create one public per_item interest and one private per_item interest.
	pubInterest := createTestInterest(t, h, owner, map[string]any{
		"name":             "公开 AI",
		"slug":             "public-ai",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": "重点关注模型发布与开源框架",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  76,
		"enabled":          true,
	})
	privInterest := createTestInterest(t, h, owner, map[string]any{
		"name":             "私密内部情报",
		"slug":             "private-intel",
		"visibility":       "private",
		"selection_mode":   "per_item",
		"selection_prompt": "内部投资信号",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  76,
		"enabled":          true,
	})

	// 2. Configure pipeline models (prescreen, score, write, event_group).
	configureBasicPipelineModels(t, h, owner)

	// 3. Mock LLM responses: PASS + high score + distinct Chinese writing per interest.
	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sys := ""
		if len(req.Messages) > 0 {
			sys = req.Messages[0].Content
		}
		var content string
		switch req.Model {
		case "mock-prescreen":
			content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"相关"},{"interest_id":%d,"verdict":"PASS","reason":"相关"}]}`, pubInterest.ID, privInterest.ID)
		case "mock-event_group":
			content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"共享开源框架发布事件","event_summary":"重大发布事件摘要","reason":"新事件"}`
		case "mock-score":
			content = `{"score":88,"reason":"一手重大发布"}`
		case "mock-write":
			if strings.Contains(sys, "私密内部情报") {
				content = `{"zh_title":"私密视角专属标题","zh_summary":"私密内部情报专属摘要内容","selection_reason":"私密内部情报入选理由"}`
			} else {
				content = `{"zh_title":"开源推理引擎发布新版","zh_summary":"答案前置：新版推理引擎吞吐量提升两倍。","selection_reason":"具备高复用价值的一手发布"}`
			}
		default:
			content = `{}`
		}
		writeOpenAIChatResponse(w, content, 100, 50)
	})

	// 4. Create two push sources:
	// - sharedSrc mounted to BOTH public-ai and private-intel
	// - privSrc mounted ONLY to private-intel
	sharedSrc := createTestSource(t, h, owner, map[string]any{
		"name":         "官方技术博客",
		"kind":         "push",
		"url":          "https://example.com/blog",
		"tier":         1,
		"enabled":      true,
		"interest_ids": []int64{pubInterest.ID, privInterest.ID},
		"push_token":   "tok-shared-detail",
	})
	privSrc := createTestSource(t, h, owner, map[string]any{
		"name":         "私密内参源",
		"kind":         "push",
		"url":          "https://example.com/private-feed",
		"tier":         1,
		"enabled":      true,
		"interest_ids": []int64{privInterest.ID},
		"push_token":   "tok-priv-detail",
	})

	// Push one shared material and one private-only material.
	pushMaterial(t, h, sharedSrc.PushToken, "Open Engine v2.0 Released", "https://example.com/open-engine-v2", "Full English body describing Open Engine v2.0 throughput improvements.")
	pushMaterial(t, h, privSrc.PushToken, "Secret Merger Memo", "https://example.com/secret-memo", "Confidential merger details strictly for private interest.")

	// Run pipeline to score, write Chinese, and group events.
	runResp, runBody := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runResp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run failed: %d %s", runResp.StatusCode, string(runBody))
	}

	// Find material IDs via owner diagnostics API.
	sharedID, privID := findMaterialIDsByTitle(t, h, owner, "Open Engine v2.0 Released", "Secret Merger Memo")

	// 5. Owner opens shared material detail page: sees BOTH public and private selections, original URL, event link.
	ownerSharedResp, ownerSharedHTML := h.GetHTML(owner, fmt.Sprintf("/materials/%d", sharedID))
	if ownerSharedResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for owner shared material detail, got %d", ownerSharedResp.StatusCode)
	}
	for _, want := range []string{
		"开源推理引擎发布新版",
		"答案前置：新版推理引擎吞吐量提升两倍。",
		"具备高复用价值的一手发布",
		"私密视角专属标题",
		"私密内部情报",
		"https://example.com/open-engine-v2",
		"官方技术博客",
		"/events/",
	} {
		if !strings.Contains(ownerSharedHTML, want) {
			t.Fatalf("owner shared detail page missing %q", want)
		}
	}

	// 6. Guest opens shared material detail page: sees public selection, URL, source, event link,
	//    and strictly ZERO leak of private interest name or private Chinese writing.
	guestSharedResp, guestSharedHTML := h.GetHTML(guest, fmt.Sprintf("/materials/%d", sharedID))
	if guestSharedResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for guest shared material detail, got %d", guestSharedResp.StatusCode)
	}
	for _, want := range []string{
		"开源推理引擎发布新版",
		"答案前置：新版推理引擎吞吐量提升两倍。",
		"具备高复用价值的一手发布",
		"https://example.com/open-engine-v2",
		"官方技术博客",
		"公开 AI",
		"/events/",
	} {
		if !strings.Contains(guestSharedHTML, want) {
			t.Fatalf("guest shared detail page missing %q", want)
		}
	}
	for _, forbid := range []string{"私密内部情报", "私密视角专属标题", "私密内部情报专属摘要内容", "私密内部情报入选理由"} {
		if strings.Contains(guestSharedHTML, forbid) {
			t.Fatalf("guest shared detail page leaked private text %q", forbid)
		}
	}

	// 7. Owner can open private-only material detail page.
	ownerPrivResp, ownerPrivHTML := h.GetHTML(owner, fmt.Sprintf("/materials/%d", privID))
	if ownerPrivResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for owner private material detail, got %d", ownerPrivResp.StatusCode)
	}
	if !strings.Contains(ownerPrivHTML, "Secret Merger Memo") || !strings.Contains(ownerPrivHTML, "私密内部情报") {
		t.Fatalf("owner private detail page missing expected private material content")
	}

	// 8. Guest accessing private-only material detail page & API is strictly denied (404) with zero content leak.
	guestPrivResp, guestPrivHTML := h.GetHTML(guest, fmt.Sprintf("/materials/%d", privID))
	if guestPrivResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for guest private material detail page, got %d", guestPrivResp.StatusCode)
	}
	if strings.Contains(guestPrivHTML, "Secret Merger Memo") || strings.Contains(guestPrivHTML, "Confidential merger") {
		t.Fatalf("guest 404 response leaked private material content")
	}

	// Public JSON material API is out of scope (Spec #1) and must return 404.
	removedAPIResp, _ := h.DoJSON(guest, http.MethodGet, fmt.Sprintf("/api/materials/%d", sharedID), nil)
	if removedAPIResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for removed public GET /api/materials/%d, got %d", sharedID, removedAPIResp.StatusCode)
	}
}

// TestOnDemandTranslationCacheDedupAndGuards verifies Slice 2:
// - Ordinary (unselected, non-qualified-hot) materials cannot be translated by guests (403).
// - Selected materials are NOT eagerly translated during pipeline run.
// - Concurrent translation requests for the same material deduplicate to 1 upstream model call.
// - Translation is persisted in SQLite, billed to monthly ledger (step=translate), and subsequent
//   requests (including after restart) hit cache with 0 upstream calls.
// - Budget circuit breaker (预算熔断) blocks new paid translations with clear Chinese message.
func TestOnDemandTranslationCacheDedupAndGuards(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	pubInterest := createTestInterest(t, h, owner, map[string]any{
		"name":             "AI 精选",
		"slug":             "ai-translate",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": "模型与算力发布",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  76,
		"enabled":          true,
	})
	privInterest := createTestInterest(t, h, owner, map[string]any{
		"name":             "私密研究",
		"slug":             "priv-translate",
		"visibility":       "private",
		"selection_mode":   "per_item",
		"selection_prompt": "私密研究",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  76,
		"enabled":          true,
	})

	configureBasicPipelineModels(t, h, owner)
	// Configure dedicated translate model step.
	trCfgResp, trCfgBody := h.DoJSON(owner, http.MethodPut, "/admin/api/models/translate", map[string]any{
		"base_url":            h.ExternalMock.URL + "/v1",
		"model":               "mock-translate",
		"api_key":             "sk-translate-secret",
		"input_price_per_1m":  10.0,
		"output_price_per_1m": 20.0,
		"enabled":             true,
	})
	if trCfgResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 configuring translate model, got %d: %s", trCfgResp.StatusCode, string(trCfgBody))
	}

	var translateCalls atomic.Int32
	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		userText := ""
		if len(req.Messages) > 1 {
			userText = req.Messages[1].Content
		}
		switch req.Model {
		case "mock-prescreen":
			if strings.Contains(userText, "Ordinary Unselected Note") {
				writeOpenAIChatResponse(w, fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"BLOCK","reason":"普通杂谈"}]}`, pubInterest.ID), 50, 20)
				return
			}
			writeOpenAIChatResponse(w, fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"相关"},{"interest_id":%d,"verdict":"PASS","reason":"相关"}]}`, pubInterest.ID, privInterest.ID), 50, 20)
		case "mock-event_group":
			writeOpenAIChatResponse(w, `{"relation":"UNRELATED","target_event_id":0,"event_title":"独立发布事件","event_summary":"摘要","reason":"新事件"}`, 50, 20)
		case "mock-score":
			writeOpenAIChatResponse(w, `{"score":90,"reason":"重大发布"}`, 50, 20)
		case "mock-write":
			writeOpenAIChatResponse(w, `{"zh_title":"重磅外文精选","zh_summary":"核心要点：新一代编译器提速 3 倍。","selection_reason":"硬核工程突破"}`, 80, 40)
		case "mock-translate":
			translateCalls.Add(1)
			// Small delay so concurrent requests reliably overlap in flight.
			time.Sleep(80 * time.Millisecond)
			writeOpenAIChatResponse(w, `{"translated_body":"完整中文译文：新一代开源编译器在多项基准中提速 3 倍，并降低 40% 内存占用。"}`, 500, 300)
		default:
			writeOpenAIChatResponse(w, `{}`, 10, 10)
		}
	})

	pubSrc := createTestSource(t, h, owner, map[string]any{
		"name":         "Foreign Engineering Blog",
		"kind":         "push",
		"url":          "https://example.com/eng",
		"tier":         1,
		"enabled":      true,
		"interest_ids": []int64{pubInterest.ID},
		"push_token":   "tok-tr-pub",
	})
	privSrc := createTestSource(t, h, owner, map[string]any{
		"name":         "Private Brief",
		"kind":         "push",
		"url":          "https://example.com/priv-brief",
		"tier":         1,
		"enabled":      true,
		"interest_ids": []int64{privInterest.ID},
		"push_token":   "tok-tr-priv",
	})

	pushMaterial(t, h, pubSrc.PushToken, "Selected Compiler Breakthrough", "https://example.com/compiler-1", "The new open-source compiler runs 3x faster with 40% less memory.")
	pushMaterial(t, h, pubSrc.PushToken, "Second Selected Compiler Paper", "https://example.com/compiler-2", "Follow-up compiler paper with detailed benchmarks.")
	pushMaterial(t, h, pubSrc.PushToken, "Ordinary Unselected Note", "https://example.com/ordinary", "Just a casual personal note with no technical breakthrough.")
	pushMaterial(t, h, privSrc.PushToken, "Private Only Memo", "https://example.com/priv-memo", "Confidential internal note.")

	runResp, runBody := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runResp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run failed: %d %s", runResp.StatusCode, string(runBody))
	}

	// Pipeline MUST NOT eagerly call translate model.
	if got := translateCalls.Load(); got != 0 {
		t.Fatalf("expected 0 translate calls during pipeline run, got %d", got)
	}

	ids := findMaterialIDMap(t, h, owner)
	selected1ID := ids["Selected Compiler Breakthrough"]
	selected2ID := ids["Second Selected Compiler Paper"]
	ordinaryID := ids["Ordinary Unselected Note"]
	privID := ids["Private Only Memo"]

	// 1. Guest cannot trigger translation for ordinary unselected material (403) or private-only material (404).
	ordResp, ordBody := h.DoJSON(guest, http.MethodPost, fmt.Sprintf("/api/materials/%d/translate", ordinaryID), nil)
	if ordResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for guest translating ordinary material, got %d: %s", ordResp.StatusCode, string(ordBody))
	}
	privResp, _ := h.DoJSON(guest, http.MethodPost, fmt.Sprintf("/api/materials/%d/translate", privID), nil)
	if privResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for guest translating private material, got %d", privResp.StatusCode)
	}
	if got := translateCalls.Load(); got != 0 {
		t.Fatalf("expected 0 translate calls after rejected requests, got %d", got)
	}

	// 2. Concurrent requests for the same selected material deduplicate to 1 upstream call.
	const workers = 5
	var wg sync.WaitGroup
	results := make([]domain.MaterialTranslation, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c := h.NewClient()
			resp, body := h.DoJSON(c, http.MethodPost, fmt.Sprintf("/api/materials/%d/translate", selected1ID), nil)
			if resp.StatusCode != http.StatusOK {
				errs[idx] = fmt.Errorf("worker %d status %d: %s", idx, resp.StatusCode, string(body))
				return
			}
			var tr domain.MaterialTranslation
			if err := json.Unmarshal(body, &tr); err != nil {
				errs[idx] = err
				return
			}
			results[idx] = tr
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("concurrent translate failed: %v", err)
		}
	}
	if got := translateCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 upstream translate call for %d concurrent requests, got %d", workers, got)
	}
	for i, tr := range results {
		if !strings.Contains(tr.TranslatedBody, "完整中文译文") {
			t.Fatalf("worker %d unexpected translated body: %+v", i, tr)
		}
	}

	// 3. Second request hits SQLite cache with 0 additional upstream calls.
	secondResp, secondBody := h.DoJSON(guest, http.MethodPost, fmt.Sprintf("/api/materials/%d/translate", selected1ID), nil)
	if secondResp.StatusCode != http.StatusOK {
		t.Fatalf("second translate failed: %d %s", secondResp.StatusCode, string(secondBody))
	}
	var secondTr domain.MaterialTranslation
	if err := json.Unmarshal(secondBody, &secondTr); err != nil {
		t.Fatalf("unmarshal second translation: %v", err)
	}
	if !secondTr.Cached || !strings.Contains(secondTr.TranslatedBody, "完整中文译文") {
		t.Fatalf("expected cached=true with translated body, got %+v", secondTr)
	}
	if got := translateCalls.Load(); got != 1 {
		t.Fatalf("expected cache hit with still 1 total translate call, got %d", got)
	}

	// 4. Verify monthly budget ledger recorded the translate step usage.
	bResp, bBody := h.DoJSON(owner, http.MethodGet, "/admin/api/budget", nil)
	if bResp.StatusCode != http.StatusOK {
		t.Fatalf("get budget failed: %d", bResp.StatusCode)
	}
	var budget domain.BudgetStatus
	if err := json.Unmarshal(bBody, &budget); err != nil {
		t.Fatalf("unmarshal budget: %v", err)
	}
	var foundTranslateStep bool
	for _, sb := range budget.StepBreakdown {
		if sb.Step == domain.ModelStepTranslate && sb.Calls == 1 && sb.CostUSD > 0 {
			foundTranslateStep = true
		}
	}
	if !foundTranslateStep {
		t.Fatalf("expected translate step usage logged in monthly budget breakdown, got %+v", budget.StepBreakdown)
	}

	// 5. Persist across restart and render directly on detail page.
	h.Restart()
	owner = h.LoginAsOwner()
	guest = h.NewClient()

	afterRestartResp, afterRestartHTML := h.GetHTML(guest, fmt.Sprintf("/materials/%d", selected1ID))
	if afterRestartResp.StatusCode != http.StatusOK || !strings.Contains(afterRestartHTML, "完整中文译文") {
		t.Fatalf("expected cached translation rendered on detail page after restart, status=%d", afterRestartResp.StatusCode)
	}
	if got := translateCalls.Load(); got != 1 {
		t.Fatalf("expected 0 extra translate calls after restart, got %d", got)
	}

	// 6. Budget circuit breaker (预算熔断): lower monthly cap below current spend so budget is tripped.
	capResp, capBody := h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{
		"monthly_limit_usd": 0.0001,
	})
	if capResp.StatusCode != http.StatusOK {
		t.Fatalf("update budget limit failed: %d %s", capResp.StatusCode, string(capBody))
	}

	trippedResp, trippedBody := h.DoJSON(guest, http.MethodPost, fmt.Sprintf("/api/materials/%d/translate", selected2ID), nil)
	if trippedResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when budget circuit breaker is tripped, got %d: %s", trippedResp.StatusCode, string(trippedBody))
	}
	if !strings.Contains(string(trippedBody), "预算熔断") {
		t.Fatalf("expected clear 预算熔断 message, got: %s", string(trippedBody))
	}
	if got := translateCalls.Load(); got != 1 {
		t.Fatalf("expected 0 upstream calls when budget tripped, got %d", got)
	}
}

// TestFullTextSearchFTS5AndVisibilityIsolation verifies Slice 3:
// - SQLite FTS5 indexes Chinese title, original title, Chinese summary, and body.
// - Owner can search across all materials including private-only materials and private Chinese writing.
// - Guest search strictly excludes private-only materials and private-interest Chinese writing (zero leak).
func TestFullTextSearchFTS5AndVisibilityIsolation(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	pubInterest := createTestInterest(t, h, owner, map[string]any{
		"name":             "公开科技",
		"slug":             "pub-tech-search",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": "硬科技与芯片",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  76,
		"enabled":          true,
	})
	privInterest := createTestInterest(t, h, owner, map[string]any{
		"name":             "私密投研",
		"slug":             "priv-invest-search",
		"visibility":       "private",
		"selection_mode":   "per_item",
		"selection_prompt": "私密并购与估值",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  76,
		"enabled":          true,
	})

	configureBasicPipelineModels(t, h, owner)
	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sys := ""
		if len(req.Messages) > 0 {
			sys = req.Messages[0].Content
		}
		switch req.Model {
		case "mock-prescreen":
			writeOpenAIChatResponse(w, fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"相关"},{"interest_id":%d,"verdict":"PASS","reason":"相关"}]}`, pubInterest.ID, privInterest.ID), 40, 20)
		case "mock-event_group":
			writeOpenAIChatResponse(w, `{"relation":"UNRELATED","target_event_id":0,"event_title":"量子芯片新事件","event_summary":"事件概要","reason":"新事件"}`, 40, 20)
		case "mock-score":
			writeOpenAIChatResponse(w, `{"score":86,"reason":"高价值"}`, 40, 20)
		case "mock-write":
			if strings.Contains(sys, "私密投研") {
				writeOpenAIChatResponse(w, `{"zh_title":"私密估值秘辛解析","zh_summary":"内部估值测算与机密并购线索。","selection_reason":"私密投研专属"}`, 50, 30)
			} else {
				writeOpenAIChatResponse(w, `{"zh_title":"量子计算突破百比特大关","zh_summary":"答案前置：新型低温超导方案显著降低错误率。","selection_reason":"硬科技重大里程碑"}`, 50, 30)
			}
		default:
			writeOpenAIChatResponse(w, `{}`, 10, 10)
		}
	})

	sharedSrc := createTestSource(t, h, owner, map[string]any{
		"name":         "Tech Lab Feed",
		"kind":         "push",
		"url":          "https://example.com/techlab",
		"tier":         1,
		"enabled":      true,
		"interest_ids": []int64{pubInterest.ID, privInterest.ID},
		"push_token":   "tok-search-shared",
	})
	privSrc := createTestSource(t, h, owner, map[string]any{
		"name":         "Private Deal Desk",
		"kind":         "push",
		"url":          "https://example.com/deals",
		"tier":         1,
		"enabled":      true,
		"interest_ids": []int64{privInterest.ID},
		"push_token":   "tok-search-priv",
	})

	pushMaterial(t, h, sharedSrc.PushToken,
		"QuantumProcessor Q100 Architecture",
		"https://example.com/q100",
		"Detailed cryogenic architecture with 128 physical qubits and 纠错比特 scaling.",
	)
	pushMaterial(t, h, privSrc.PushToken,
		"Confidential Acquisition Target Alpha",
		"https://example.com/acq-alpha",
		"内部备忘录：计划于下季度推进机密收购方案。",
	)

	runResp, runBody := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runResp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run failed: %d %s", runResp.StatusCode, string(runBody))
	}

	searchHTML := func(client *http.Client, q string) string {
		t.Helper()
		resp, body := h.GetHTML(client, "/search?q="+urlQueryEscape(q))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /search?q=%s failed: %d", q, resp.StatusCode)
		}
		return body
	}

	// 1. Guest searches across Chinese title, original title, Chinese summary, and body (English & Chinese).
	for _, query := range []string{"量子计算突破", "QuantumProcessor", "低温超导", "cryogenic", "纠错比特"} {
		html := searchHTML(guest, query)
		if !strings.Contains(html, "QuantumProcessor Q100 Architecture") && !strings.Contains(html, "量子计算突破") {
			t.Fatalf("guest /search?q=%s missing expected public hit", query)
		}
		if strings.Contains(html, "私密投研") || strings.Contains(html, "Confidential Acquisition Target Alpha") {
			t.Fatalf("guest /search?q=%s leaked private interest or material", query)
		}
	}

	// 2. Guest searching private-only material keyword -> strictly 0 hits & zero HTML leak.
	for _, secretQuery := range []string{"机密收购", "Acquisition", "私密估值秘辛"} {
		htmlBody := searchHTML(guest, secretQuery)
		if strings.Contains(htmlBody, "Confidential Acquisition Target Alpha") || strings.Contains(htmlBody, "私密投研") {
			t.Fatalf("guest /search HTML leaked private material for query %q", secretQuery)
		}
		if !strings.Contains(htmlBody, "命中 0 条") {
			t.Fatalf("guest /search?q=%s expected 0 hits indicator (命中 0 条)", secretQuery)
		}
	}

	// 3. Owner searching private-only keyword & private Chinese writing finds them!
	ownerPrivHTML := searchHTML(owner, "机密收购")
	if !strings.Contains(ownerPrivHTML, "Confidential Acquisition Target Alpha") && !strings.Contains(ownerPrivHTML, "私密估值秘辛") {
		t.Fatalf("owner /search?q=机密收购 expected private material hit")
	}
	ownerPrivZhHTML := searchHTML(owner, "私密估值秘辛")
	if !strings.Contains(ownerPrivZhHTML, "私密估值秘辛") {
		t.Fatalf("owner /search?q=私密估值秘辛 expected private writing hit")
	}

	// 4. Restart and verify FTS5 search still works from persisted SQLite index.
	h.Restart()
	guest = h.NewClient()
	afterHTML := searchHTML(guest, "低温超导")
	if !strings.Contains(afterHTML, "量子计算突破") && !strings.Contains(afterHTML, "QuantumProcessor Q100 Architecture") {
		t.Fatalf("expected FTS5 /search to work after restart")
	}
}

// TestThemeToggleLocalStorageAndNoFlash verifies Slice 4:
// - All pages include a synchronous <head> script before <style> that applies localStorage theme to prevent flash on reload.
// - CSS defines dark-theme custom property overrides for [data-theme="dark"].
// - Topbar exposes a theme toggle control persisting solely in browser localStorage with zero server-side state/cookies.
func TestThemeToggleLocalStorageAndNoFlash(t *testing.T) {
	h := testkit.NewHarness(t)
	guest := h.NewClient()

	for _, path := range []string{"/", "/materials", "/search", "/admin/login"} {
		resp, html := h.GetHTML(guest, path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", path, resp.StatusCode)
		}
		if len(resp.Cookies()) != 0 {
			t.Fatalf("GET %s must not set server-side theme cookies, got %v", path, resp.Cookies())
		}

		headIdx := strings.Index(html, "<head>")
		styleIdx := strings.Index(html, "<style>")
		initIdx := strings.Index(html, "localStorage.getItem('yao_hot_theme')")
		if headIdx < 0 || styleIdx < 0 || initIdx < 0 || !(headIdx < initIdx && initIdx < styleIdx) {
			t.Fatalf("GET %s must place synchronous localStorage theme init script in <head> before <style> to prevent flash", path)
		}
		for _, want := range []string{
			`[data-theme="dark"]`,
			`id="theme-toggle"`,
			`data-theme-toggle`,
			`localStorage.setItem('yao_hot_theme'`,
		} {
			if !strings.Contains(html, want) {
				t.Fatalf("GET %s missing theme token %q", path, want)
			}
		}
	}
}

func urlQueryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func findMaterialIDMap(t *testing.T, h *testkit.Harness, owner *http.Client) map[string]int64 {
	t.Helper()
	resp, body := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diagnostics list failed: %d %s", resp.StatusCode, string(body))
	}
	var items []domain.MaterialDiagnostic
	if err := json.Unmarshal(body, &items); err != nil {
		t.Fatalf("unmarshal diagnostics: %v", err)
	}
	out := make(map[string]int64, len(items))
	for _, it := range items {
		out[it.Material.Title] = it.Material.ID
	}
	return out
}

// --- Local test helpers for reading_search_e2e_test.go ---

func createTestInterest(t *testing.T, h *testkit.Harness, owner *http.Client, payload map[string]any) domain.Interest {
	t.Helper()
	resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/interests", payload)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create interest failed: %d %s", resp.StatusCode, string(body))
	}
	var it domain.Interest
	if err := json.Unmarshal(body, &it); err != nil {
		t.Fatalf("unmarshal interest: %v", err)
	}
	return it
}

func createTestSource(t *testing.T, h *testkit.Harness, owner *http.Client, payload map[string]any) domain.Source {
	t.Helper()
	resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", payload)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create source failed: %d %s", resp.StatusCode, string(body))
	}
	var src domain.Source
	if err := json.Unmarshal(body, &src); err != nil {
		t.Fatalf("unmarshal source: %v", err)
	}
	return src
}

func configureBasicPipelineModels(t *testing.T, h *testkit.Harness, owner *http.Client) {
	t.Helper()
	for _, step := range []string{"prescreen", "score", "write", "event_group"} {
		resp, body := h.DoJSON(owner, http.MethodPut, "/admin/api/models/"+step, map[string]any{
			"base_url":            h.ExternalMock.URL + "/v1",
			"model":               "mock-" + step,
			"api_key":             "sk-test",
			"input_price_per_1m":  1.0,
			"output_price_per_1m": 2.0,
			"enabled":             true,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("configure model %s failed: %d %s", step, resp.StatusCode, string(body))
		}
	}
}

func pushMaterial(t *testing.T, h *testkit.Harness, token, title, url, body string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(fmt.Sprintf(
		`{"title":%q,"url":%q,"body":%q}`, title, url, body,
	)))
	if err != nil {
		t.Fatalf("new push request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.NewClient().Do(req)
	if err != nil {
		t.Fatalf("push request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("push failed: status %d", resp.StatusCode)
	}
}

func findMaterialIDsByTitle(t *testing.T, h *testkit.Harness, owner *http.Client, titles ...string) (int64, int64) {
	t.Helper()
	resp, body := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diagnostics list failed: %d %s", resp.StatusCode, string(body))
	}
	var items []domain.MaterialDiagnostic
	if err := json.Unmarshal(body, &items); err != nil {
		t.Fatalf("unmarshal diagnostics: %v", err)
	}
	byTitle := make(map[string]int64, len(items))
	for _, it := range items {
		byTitle[it.Material.Title] = it.Material.ID
	}
	var ids []int64
	for _, title := range titles {
		id, ok := byTitle[title]
		if !ok {
			t.Fatalf("material %q not found in diagnostics (got %v)", title, byTitle)
		}
		ids = append(ids, id)
	}
	return ids[0], ids[1]
}

func writeOpenAIChatResponse(w http.ResponseWriter, content string, inTok, outTok int64) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{
			{"message": map[string]any{"content": content}},
		},
		"usage": map[string]any{
			"prompt_tokens":     inTok,
			"completion_tokens": outTok,
		},
	})
}

func TestHomeMorningFocusModalAndTranslationMotion(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 12, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	pubInterest := createTestInterest(t, h, owner, map[string]any{
		"name": "公开 AI", "slug": "pub-ai-motion", "visibility": "public", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76, "enabled": true,
	})
	privInterest := createTestInterest(t, h, owner, map[string]any{
		"name": "私密内参", "slug": "priv-motion", "visibility": "private", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76, "enabled": true,
	})

	pubSrc := createTestSource(t, h, owner, map[string]any{
		"name": "Public Wire", "kind": "push", "tier": 1, "enabled": true,
		"interest_ids": []int64{pubInterest.ID},
	})
	privSrc := createTestSource(t, h, owner, map[string]any{
		"name": "Private Wire", "kind": "push", "tier": 1, "enabled": true,
		"interest_ids": []int64{privInterest.ID},
	})

	pushMaterial(t, h, pubSrc.PushToken, "Public Morning Headline", "https://example.com/pub-morning", "Paragraph one.\n\nParagraph two.")
	pushMaterial(t, h, privSrc.PushToken, "Secret Private Briefing", "https://example.com/priv-morning", "Private secret content.")

	pubMatID, privMatID := findMaterialIDsByTitle(t, h, owner, "Public Morning Headline", "Secret Private Briefing")
	mustForceSelect(t, h, owner, pubMatID, pubInterest.ID, 88)
	mustForceSelect(t, h, owner, privMatID, privInterest.ID, 95)

	// Generate 08:00 daily digest.
	h.Clock.Set(time.Date(2026, 12, 3, 8, 0, 0, 0, clock.ShanghaiLocation))
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{"date": "2026-12-03"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("generate digest: %d %s", resp.StatusCode, string(body))
	}

	// 1. Guest homepage shows "当日 08:00 晨间焦点" with public digest highlight and zero private leak.
	guestResp, guestHome := h.GetHTML(guest, "/")
	if guestResp.StatusCode != http.StatusOK {
		t.Fatalf("guest GET /: %d", guestResp.StatusCode)
	}
	for _, want := range []string{
		"当日 08:00 晨间焦点",
		"2026-12-03",
		"Public Morning Headline",
		fmt.Sprintf(`href="/materials/%d"`, pubMatID),
		"资料精读与按需全文翻译",
		"事件时间线",
		"focus-modal",
		"stage-focused",
	} {
		if !strings.Contains(guestHome, want) {
			t.Fatalf("guest homepage missing %q", want)
		}
	}
	if strings.Contains(guestHome, "Secret Private Briefing") || strings.Contains(guestHome, "私密内参") {
		t.Fatalf("guest homepage morning focus leaked private digest content")
	}

	// 2. Owner homepage morning focus includes private digest highlight too.
	ownerResp, ownerHome := h.GetHTML(owner, "/")
	if ownerResp.StatusCode != http.StatusOK {
		t.Fatalf("owner GET /: %d", ownerResp.StatusCode)
	}
	if !strings.Contains(ownerHome, "当日 08:00 晨间焦点") || !strings.Contains(ownerHome, "Secret Private Briefing") {
		t.Fatalf("owner homepage morning focus expected private digest item")
	}

	// 3. Material detail page includes staggered paragraph reveal motion for translation.
	detResp, detHTML := h.GetHTML(guest, fmt.Sprintf("/materials/%d", pubMatID))
	if detResp.StatusCode != http.StatusOK {
		t.Fatalf("guest GET /materials/%d: %d", pubMatID, detResp.StatusCode)
	}
	for _, want := range []string{"translation-para", "translation-box-expanding", "prefers-reduced-motion"} {
		if !strings.Contains(detHTML, want) {
			t.Fatalf("material detail HTML missing motion token %q", want)
		}
	}
}


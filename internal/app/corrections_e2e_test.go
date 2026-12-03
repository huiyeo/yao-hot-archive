package app_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/testkit"
)

func TestManualSelectionCorrectionImmediateRenderAndGuestAccessDenied(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 10, 0, 0, 0, clock.ShanghaiLocation))
	guest := h.NewClient()
	owner := h.LoginAsOwner()

	// 1. Unauthenticated 访客 must be denied access to all manual correction/unlock endpoints (401)
	// and redirected to /admin/login for /admin/diagnostics.
	protectedAPIs := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/admin/api/corrections/selections", map[string]any{"material_id": 1, "interest_id": 1, "action": "force_select"}},
		{http.MethodPost, "/admin/api/corrections/selections/unlock", map[string]any{"material_id": 1, "interest_id": 1}},
		{http.MethodPost, "/admin/api/corrections/events/move", map[string]any{"material_id": 1, "target_event_id": 1}},
		{http.MethodPost, "/admin/api/corrections/events/merge", map[string]any{"source_event_id": 1, "target_event_id": 2}},
		{http.MethodPost, "/admin/api/corrections/events/split", map[string]any{"material_id": 1}},
		{http.MethodPost, "/admin/api/corrections/events/unlock", map[string]any{"material_id": 1}},
		{http.MethodGet, "/admin/api/events", nil},
	}
	for _, ep := range protectedAPIs {
		resp, _ := h.DoJSON(guest, ep.method, ep.path, ep.body)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("guest %s %s expected 401, got %d", ep.method, ep.path, resp.StatusCode)
		}
	}
	diagGuestResp, _ := h.GetHTML(guest, "/admin/diagnostics")
	if diagGuestResp.StatusCode != http.StatusSeeOther || diagGuestResp.Header.Get("Location") != "/admin/login" {
		t.Fatalf("guest GET /admin/diagnostics expected 303 -> /admin/login, got %d %q", diagGuestResp.StatusCode, diagGuestResp.Header.Get("Location"))
	}

	// 2. Create public AI 关注领域 (tier 3 threshold 76) and collect two raw 资料 without running LLM writing.
	aiID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "AI",
		"slug":            "ai",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"threshold_tier2": 65,
		"threshold_tier3": 76,
	})
	feedURL := h.HandleExternalXML("/feeds/ai-manual.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Open-Source Compiler Accelerates Local Inference 4x</title>
    <link>https://example.com/ai-compiler</link>
    <description>A new open-source compiler cuts local transformer latency by 4x on consumer GPUs with reproducible benchmarks.</description>
  </item>
  <item>
    <title>Minor UI Tweaks in Cloud Console</title>
    <link>https://example.com/minor-ui</link>
    <description>Routine button alignment and theme updates in the cloud console dashboard.</description>
  </item>
</channel></rss>`)
	srcID := mustCreateSource(t, h, owner, map[string]any{
		"name":         "Tech Digest",
		"kind":         "rss",
		"url":          feedURL,
		"tier":         3,
		"interest_ids": []int64{aiID},
	})
	resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("collect failed: %d %s", resp.StatusCode, string(body))
	}

	_, diagListBody := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var diags []domain.MaterialDiagnostic
	if err := json.Unmarshal(diagListBody, &diags); err != nil {
		t.Fatalf("unmarshal diagnostics: %v", err)
	}
	var matA, matB int64
	for _, d := range diags {
		switch {
		case strings.Contains(d.Material.Title, "Open-Source Compiler"):
			matA = d.Material.ID
		case strings.Contains(d.Material.Title, "Minor UI Tweaks"):
			matB = d.Material.ID
		}
	}
	if matA == 0 || matB == 0 {
		t.Fatalf("expected both materials collected, got matA=%d matB=%d", matA, matB)
	}

	// 3. Force-select matA in AI 关注领域 even though it has NO prior selection row and NO Chinese writing.
	cResp, cBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": matA,
		"interest_id": aiID,
		"action":      "force_select",
		"score":       91.5,
		"note":        "开源推理编译器实测提升显著，站主人工修正设为精选",
	})
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("force_select matA failed: %d %s", cResp.StatusCode, string(cBody))
	}

	// Verify immediate reflection on homepage (/) and interest page (/interests/ai) with fallback title & summary.
	_, homeHTML := h.GetHTML(guest, "/")
	if !strings.Contains(homeHTML, "Open-Source Compiler Accelerates Local Inference 4x") ||
		!strings.Contains(homeHTML, "cuts local transformer latency by 4x") ||
		!strings.Contains(homeHTML, "91.5") {
		t.Fatalf("expected force-selected matA with fallback title/summary on homepage, got:\n%s", homeHTML)
	}
	_, aiHTML := h.GetHTML(guest, "/interests/ai")
	if !strings.Contains(aiHTML, "Open-Source Compiler Accelerates Local Inference 4x") {
		t.Fatalf("expected force-selected matA on /interests/ai")
	}

	// 4. Adjust score of matB to 84.0 (>= threshold 76) -> immediately promoted to 精选.
	h.Clock.Advance(5 * time.Minute)
	sResp, sBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": matB,
		"interest_id": aiID,
		"action":      "score",
		"score":       84.0,
		"note":        "提高评分以验证按门槛自动入选",
	})
	if sResp.StatusCode != http.StatusOK {
		t.Fatalf("score matB failed: %d %s", sResp.StatusCode, string(sBody))
	}
	_, aiHTMLAfterScore := h.GetHTML(guest, "/interests/ai")
	if !strings.Contains(aiHTMLAfterScore, "Minor UI Tweaks in Cloud Console") {
		t.Fatalf("expected matB promoted after score=84 >= 76 on /interests/ai")
	}

	// 5. Force-exclude matB -> immediately disappears from homepage and /interests/ai.
	h.Clock.Advance(5 * time.Minute)
	eResp, eBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": matB,
		"interest_id": aiID,
		"action":      "force_exclude",
		"note":        "例行小改，排除出精选",
	})
	if eResp.StatusCode != http.StatusOK {
		t.Fatalf("force_exclude matB failed: %d %s", eResp.StatusCode, string(eBody))
	}
	_, homeAfterExclude := h.GetHTML(guest, "/")
	if strings.Contains(homeAfterExclude, "Minor UI Tweaks in Cloud Console") {
		t.Fatalf("excluded matB must immediately disappear from homepage")
	}
	_, aiAfterExclude := h.GetHTML(guest, "/interests/ai")
	if strings.Contains(aiAfterExclude, "Minor UI Tweaks in Cloud Console") {
		t.Fatalf("excluded matB must immediately disappear from /interests/ai")
	}

	// 6. Verify admin diagnostics HTML & API clearly show 人工修正 status and modification logs,
	// and survive a full app restart.
	h.Restart()
	owner = h.LoginAsOwner()

	_, diagHTML := h.GetHTML(owner, "/admin/diagnostics")
	for _, want := range []string{
		"已人工修正锁定",
		"开源推理编译器实测提升显著，站主人工修正设为精选",
		"例行小改，排除出精选",
		"人工修正记录",
	} {
		if !strings.Contains(diagHTML, want) {
			t.Fatalf("expected %q on /admin/diagnostics page", want)
		}
	}

	dResp, dBody := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/admin/api/diagnostics/%d", matA), nil)
	if dResp.StatusCode != http.StatusOK {
		t.Fatalf("GET diagnostic matA failed: %d %s", dResp.StatusCode, string(dBody))
	}
	var rawDiag map[string]any
	if err := json.Unmarshal(dBody, &rawDiag); err != nil {
		t.Fatalf("unmarshal raw diagnostic: %v", err)
	}
	logs, _ := rawDiag["correction_logs"].([]any)
	if len(logs) == 0 {
		t.Fatalf("expected persisted correction_logs for matA, got %s", string(dBody))
	}
}

func TestManualSelectionLockBlocksAutoPipelineAndExplicitUnlockResumes(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 11, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()

	aiID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "AI",
		"slug":            "ai",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"threshold_tier2": 65,
		"threshold_tier3": 76,
	})
	finID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "财经",
		"slug":            "finance",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"threshold_tier2": 65,
		"threshold_tier3": 76,
	})
	worldID := mustCreateInterest(t, h, owner, map[string]any{
		"name":             "国际新闻",
		"slug":             "world",
		"visibility":       "public",
		"selection_mode":   "heat_driven",
		"threshold_tier1":  55,
		"threshold_tier2":  60,
		"threshold_tier3":  68,
		"heat_min_sources": 3,
	})

	// Shared dual-interest source for M1.
	feed1 := h.HandleExternalXML("/feeds/lock-shared.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>Global AI Chip Tariff Restructuring Announcement</title>
  <link>https://example.com/chip-tariff-m1</link>
  <description>Detailed policy analysis on global AI chip tariffs and capital markets impact.</description>
</item></channel></rss>`)
	srcShared := mustCreateSource(t, h, owner, map[string]any{
		"name":         "Global Tech Wire",
		"kind":         "rss",
		"url":          feed1,
		"tier":         3,
		"interest_ids": []int64{aiID, finID},
	})
	resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcShared), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("collect shared source failed: %d %s", resp.StatusCode, string(body))
	}

	_, diagBody := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var diags []domain.MaterialDiagnostic
	_ = json.Unmarshal(diagBody, &diags)
	if len(diags) != 1 {
		t.Fatalf("expected 1 material, got %d", len(diags))
	}
	mat1ID := diags[0].Material.ID

	// 1. Before any automatic prescreen or scoring, owner manually locks (mat1, AI) as excluded (score 42).
	lockResp, lockBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": mat1ID,
		"interest_id": aiID,
		"action":      "force_exclude",
		"score":       42.0,
		"note":        "更偏宏观财经，人工修正排除出 AI 精选",
	})
	if lockResp.StatusCode != http.StatusOK {
		t.Fatalf("manual lock (mat1, AI) failed: %d %s", lockResp.StatusCode, string(lockBody))
	}

	// Configure mock LLM that always tries to PASS and score 92 for every requested interest.
	var aiPrescreenCalls, aiScoreCalls atomic.Int32
	chatEndpoint := h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		sysMsg := ""
		if len(req.Messages) > 0 {
			sysMsg = req.Messages[0].Content
		}

		var content string
		switch {
		case strings.Contains(sysMsg, "预筛评估器"):
			var items []string
			if strings.Contains(sysMsg, fmt.Sprintf("interest_id=%d ", aiID)) {
				aiPrescreenCalls.Add(1)
				items = append(items, fmt.Sprintf(`{"interest_id":%d,"verdict":"PASS","reason":"模型认为相关"}`, aiID))
			}
			if strings.Contains(sysMsg, fmt.Sprintf("interest_id=%d ", finID)) {
				items = append(items, fmt.Sprintf(`{"interest_id":%d,"verdict":"PASS","reason":"模型认为相关"}`, finID))
			}
			content = `{"results":[` + strings.Join(items, ",") + `]}`
		case strings.Contains(sysMsg, "盲评打分器"):
			if strings.Contains(sysMsg, "关注领域：AI\n") {
				aiScoreCalls.Add(1)
			}
			content = `{"score":92,"reason":"自动盲评高分"}`
		case strings.Contains(sysMsg, "中文写作") || strings.Contains(sysMsg, "中文标题"):
			content = `{"zh_title":"自动中文写作标题：芯片关税重组","zh_summary":"自动写作摘要内容","selection_reason":"自动入选理由"}`
		default:
			content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"芯片关税事件","event_summary":"事件摘要","reason":"独立事件"}`
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, 100, 50))
	})
	llmBase := strings.TrimSuffix(chatEndpoint, "/chat/completions")
	configureAllModelSteps(t, h, owner, llmBase, 1.0, 2.0)

	// 2. Run pipeline -> Finance must be auto-selected (92), while locked AI must NOT be prescreened, scored, or overwritten!
	runResp, runBody := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runResp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run failed: %d %s", runResp.StatusCode, string(runBody))
	}
	if aiPrescreenCalls.Load() != 0 || aiScoreCalls.Load() != 0 {
		t.Fatalf("expected 0 automatic AI prescreen/score calls for locked (mat1, AI), got prescreen=%d score=%d", aiPrescreenCalls.Load(), aiScoreCalls.Load())
	}

	_, d1Body := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/admin/api/diagnostics/%d", mat1ID), nil)
	var d1 domain.MaterialDiagnostic
	_ = json.Unmarshal(d1Body, &d1)
	var aiSel, finSel *domain.MaterialSelection
	for i := range d1.Selections {
		switch d1.Selections[i].InterestID {
		case aiID:
			aiSel = &d1.Selections[i]
		case finID:
			finSel = &d1.Selections[i]
		}
	}
	if aiSel == nil || !aiSel.ManualLocked || aiSel.Selected || aiSel.AverageScore != 42.0 {
		t.Fatalf("locked AI selection must remain untouched (42.0, selected=false, locked=true), got %+v", aiSel)
	}
	if finSel == nil || !finSel.Selected || finSel.AverageScore != 92.0 {
		t.Fatalf("unlocked Finance selection should be auto-selected at 92.0, got %+v", finSel)
	}

	// 3. Cross-domain prescreen from a qualified 热度驱动 event must also skip a locked target selection.
	embedEndpoint := h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse([]float32{0.99, 0.1, 0.0}))
	})
	embBase := strings.TrimSuffix(embedEndpoint, "/embeddings")
	h.DoJSON(owner, http.MethodPut, "/admin/api/models/embedding", map[string]any{
		"base_url": embBase,
		"model":    "BAAI/bge-m3",
		"api_key":  "sk-free",
		"enabled":  true,
	})

	for idx, srcName := range []string{"Reuters Official", "BBC News", "Al Jazeera"} {
		tier := 3
		if idx == 0 {
			tier = 1 // ensure idx=0 becomes 代表资料
		}
		fURL := h.HandleExternalXML(fmt.Sprintf("/feeds/world-lock-%d.xml", idx), fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>Summit Signs Global AI Safety Treaty (%s)</title>
  <link>https://example.com/treaty-%d</link>
  <description>Major summit signs binding treaty on AI compute governance and international trade.</description>
</item></channel></rss>`, srcName, idx))
		sID := mustCreateSource(t, h, owner, map[string]any{
			"name":         srcName,
			"kind":         "rss",
			"url":          fURL,
			"tier":         tier,
			"interest_ids": []int64{worldID},
		})
		cR, cB := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", sID), nil)
		if cR.StatusCode != http.StatusOK {
			t.Fatalf("collect world src %d failed: %d %s", idx, cR.StatusCode, string(cB))
		}
	}

	// Find the tier-1 representative material and lock its AI selection to excluded (score 30.0) BEFORE qualification.
	_, allDiagBody := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var allDiags []domain.MaterialDiagnostic
	_ = json.Unmarshal(allDiagBody, &allDiags)
	var repMatID int64
	for _, d := range allDiags {
		if strings.Contains(d.Material.Title, "Reuters Official") {
			repMatID = d.Material.ID
			break
		}
	}
	if repMatID == 0 {
		t.Fatalf("failed to locate Reuters Official representative material")
	}
	lockRepResp, lockRepBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": repMatID,
		"interest_id": aiID,
		"action":      "force_exclude",
		"score":       30.0,
		"note":        "人工修正：跨界预筛不得覆盖 AI 领域排除状态",
	})
	if lockRepResp.StatusCode != http.StatusOK {
		t.Fatalf("lock repMat AI failed: %d %s", lockRepResp.StatusCode, string(lockRepBody))
	}

	// Run pipeline: world event qualifies & triggers cross-domain discovery, but (repMat, AI) must NOT be overwritten.
	runResp2, runBody2 := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runResp2.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run 2 failed: %d %s", runResp2.StatusCode, string(runBody2))
	}
	_, repDiagBody := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/admin/api/diagnostics/%d", repMatID), nil)
	var repDiag domain.MaterialDiagnostic
	_ = json.Unmarshal(repDiagBody, &repDiag)
	var repAISel, repWorldSel *domain.MaterialSelection
	for i := range repDiag.Selections {
		switch repDiag.Selections[i].InterestID {
		case aiID:
			repAISel = &repDiag.Selections[i]
		case worldID:
			repWorldSel = &repDiag.Selections[i]
		}
	}
	if repWorldSel == nil || !repWorldSel.Selected {
		t.Fatalf("expected heat_driven representative to be selected in world, got %+v", repWorldSel)
	}
	if repAISel == nil || !repAISel.ManualLocked || repAISel.Selected || repAISel.AverageScore != 30.0 {
		t.Fatalf("cross-domain prescreen must NOT overwrite locked (repMat, AI), got %+v", repAISel)
	}

	// 4. Explicitly unlock (mat1, AI) with reprocess=true -> next pipeline pass scores & selects it automatically.
	uResp, uBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections/unlock", map[string]any{
		"material_id": mat1ID,
		"interest_id": aiID,
		"reprocess":   true,
		"note":        "解除锁定，交回自动评分流程",
	})
	if uResp.StatusCode != http.StatusOK {
		t.Fatalf("unlock (mat1, AI) failed: %d %s", uResp.StatusCode, string(uBody))
	}
	var unlockedSel domain.MaterialSelection
	_ = json.Unmarshal(uBody, &unlockedSel)
	if unlockedSel.ManualLocked {
		t.Fatalf("expected manual_locked=false after unlock")
	}

	runResp3, runBody3 := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runResp3.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run 3 after unlock failed: %d %s", runResp3.StatusCode, string(runBody3))
	}
	_, d1AfterUnlockBody := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/admin/api/diagnostics/%d", mat1ID), nil)
	var d1After domain.MaterialDiagnostic
	_ = json.Unmarshal(d1AfterUnlockBody, &d1After)
	var aiSelAfter *domain.MaterialSelection
	for i := range d1After.Selections {
		if d1After.Selections[i].InterestID == aiID {
			aiSelAfter = &d1After.Selections[i]
			break
		}
	}
	if aiSelAfter == nil || aiSelAfter.ManualLocked || !aiSelAfter.Selected || aiSelAfter.AverageScore != 92.0 {
		t.Fatalf("expected unlocked (mat1, AI) to be auto-scored at 92.0 and selected, got %+v", aiSelAfter)
	}
}

func TestManualEventCorrectionsMoveMergeSplitAndHeatTimelineSync(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 12, 0, 0, 0, clock.ShanghaiLocation))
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

	embedEndpoint := h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vec := []float32{1, 0, 0}
		switch {
		case strings.Contains(req.Input, "Report Two"):
			vec = []float32{0, 1, 0}
		case strings.Contains(req.Input, "Report Three"):
			vec = []float32{0, 0, 1}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse(vec))
	})
	llmBase := strings.TrimSuffix(embedEndpoint, "/embeddings")

	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		sysMsg := ""
		if len(req.Messages) > 0 {
			sysMsg = req.Messages[0].Content
		}
		var content string
		switch {
		case strings.Contains(sysMsg, "预筛评估器"):
			content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"相关"}]}`, aiID)
		case strings.Contains(sysMsg, "盲评打分器"):
			content = `{"score":88,"reason":"高质量"}`
		case strings.Contains(sysMsg, "中文写作") || strings.Contains(sysMsg, "中文标题"):
			content = `{"zh_title":"AI 核心进展报道","zh_summary":"摘要内容","selection_reason":"核心发布"}`
		default:
			content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"","event_summary":"","reason":"初始独立事件"}`
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, 100, 50))
	})

	configureAllModelSteps(t, h, owner, llmBase, 1.0, 2.0)
	for _, extra := range []struct{ step, model string }{
		{"embedding", "BAAI/bge-m3"},
		{"event_group", "mock-event-group"},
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

	titles := []string{
		"Report One: Alpha Model Launch",
		"Report Two: Alpha Model Benchmarks Follow-up",
		"Report Three: Alpha Model Security Audit",
	}
	for idx, title := range titles {
		fURL := h.HandleExternalXML(fmt.Sprintf("/feeds/ev-corr-%d.xml", idx), fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>%s</title>
  <link>https://example.com/ev-corr-%d</link>
  <description>Detailed coverage for %s.</description>
</item></channel></rss>`, title, idx, title))
		sID := mustCreateSource(t, h, owner, map[string]any{
			"name":         fmt.Sprintf("Source %d", idx+1),
			"kind":         "rss",
			"url":          fURL,
			"tier":         3,
			"interest_ids": []int64{aiID},
		})
		mustCollectAndRunPipeline(t, h, owner, sID)
		h.Clock.Advance(10 * time.Minute)
	}

	_, allDiagBody := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var allDiags []domain.MaterialDiagnostic
	_ = json.Unmarshal(allDiagBody, &allDiags)
	var m2, m3, e1, e2, e3 int64
	for _, d := range allDiags {
		if d.EventGrouping == nil || d.EventGrouping.EventID == nil {
			continue
		}
		switch {
		case strings.Contains(d.Material.Title, "Report One"):
			e1 = *d.EventGrouping.EventID
		case strings.Contains(d.Material.Title, "Report Two"):
			m2, e2 = d.Material.ID, *d.EventGrouping.EventID
		case strings.Contains(d.Material.Title, "Report Three"):
			m3, e3 = d.Material.ID, *d.EventGrouping.EventID
		}
	}
	if e1 == 0 || e2 == 0 || e3 == 0 || e1 == e2 || e2 == e3 || e1 == e3 {
		t.Fatalf("expected 3 distinct initial events, got e1=%d e2=%d e3=%d", e1, e2, e3)
	}

	// 1. Move M2 from E2 into E1 as SAME_STORY -> E2 becomes empty and deleted; E1 heat jumps to ~2.0.
	moveResp, moveBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/move", map[string]any{
		"material_id":     m2,
		"target_event_id": e1,
		"relation":        "SAME_STORY",
		"note":            "实为 Alpha Model 后续评测进展",
	})
	if moveResp.StatusCode != http.StatusOK {
		t.Fatalf("move M2->E1 failed: %d %s", moveResp.StatusCode, string(moveBody))
	}
	var moveRes domain.EventMoveResult
	_ = json.Unmarshal(moveBody, &moveRes)
	if !moveRes.DeletedPreviousEvt || moveRes.TargetEvent.UniqueSourceCount != 2 || moveRes.TargetEvent.Heat < 1.9 {
		t.Fatalf("expected E2 deleted and E1 heat~2.0 (2 sources), got %+v", moveRes)
	}
	e2Resp, _ := h.DoJSON(guest, http.MethodGet, fmt.Sprintf("/api/events/%d", e2), nil)
	if e2Resp.StatusCode != http.StatusNotFound {
		t.Fatalf("empty previous event E2 should return 404, got %d", e2Resp.StatusCode)
	}

	// 2. Merge E3 into E1 -> E3 deleted; E1 now has 3 reports & 3 unique sources & heat ~3.0.
	mergeResp, mergeBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/merge", map[string]any{
		"source_event_id": e3,
		"target_event_id": e1,
		"note":            "合并同主题第三篇报道事件",
	})
	if mergeResp.StatusCode != http.StatusOK {
		t.Fatalf("merge E3->E1 failed: %d %s", mergeResp.StatusCode, string(mergeBody))
	}
	var mergeRes domain.EventMergeResult
	_ = json.Unmarshal(mergeBody, &mergeRes)
	if mergeRes.TargetEvent.UniqueSourceCount != 3 || mergeRes.TargetEvent.Heat < 2.8 {
		t.Fatalf("expected merged E1 to have 3 unique sources and heat~3.0, got %+v", mergeRes)
	}
	e3Resp, _ := h.DoJSON(guest, http.MethodGet, fmt.Sprintf("/api/events/%d", e3), nil)
	if e3Resp.StatusCode != http.StatusNotFound {
		t.Fatalf("merged source event E3 should return 404, got %d", e3Resp.StatusCode)
	}
	_, e1DetailBody := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/api/events/%d", e1), nil)
	var e1Detail domain.EventDetail
	_ = json.Unmarshal(e1DetailBody, &e1Detail)
	if len(e1Detail.Timeline) != 3 {
		t.Fatalf("expected 3 timeline items on E1 after move+merge, got %d", len(e1Detail.Timeline))
	}
	_, e1HTML := h.GetHTML(owner, fmt.Sprintf("/events/%d", e1))
	for _, want := range []string{"Report One", "Report Two", "Report Three"} {
		if !strings.Contains(e1HTML, want) {
			t.Fatalf("expected %q in /events/%d HTML timeline", want, e1)
		}
	}

	// 3. Split M3 out of E1 into a standalone new event E4 -> E1 drops back to 2 sources, E4 has 1 source.
	splitResp, splitBody := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/split", map[string]any{
		"material_id": m3,
		"title":       "独立新事件：Alpha 模型安全审计",
		"note":        "安全审计属于独立议题，拆分建新事件",
	})
	if splitResp.StatusCode != http.StatusOK {
		t.Fatalf("split M3 failed: %d %s", splitResp.StatusCode, string(splitBody))
	}
	var splitRes domain.EventSplitResult
	_ = json.Unmarshal(splitBody, &splitRes)
	e4 := splitRes.NewEvent.ID
	if e4 == 0 || e4 == e1 || splitRes.NewEvent.Title != "独立新事件：Alpha 模型安全审计" || splitRes.NewEvent.UniqueSourceCount != 1 {
		t.Fatalf("unexpected split result: %+v", splitRes)
	}

	_, e1AfterSplitBody := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/api/events/%d", e1), nil)
	var e1AfterSplit domain.EventDetail
	_ = json.Unmarshal(e1AfterSplitBody, &e1AfterSplit)
	if len(e1AfterSplit.Timeline) != 2 || e1AfterSplit.Event.UniqueSourceCount != 2 {
		t.Fatalf("expected E1 to drop to 2 timeline items & 2 sources after split, got len=%d sources=%d",
			len(e1AfterSplit.Timeline), e1AfterSplit.Event.UniqueSourceCount)
	}

	// Splitting a sole member of E4 must be rejected with 400.
	badSplitResp, _ := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/split", map[string]any{
		"material_id": m3,
	})
	if badSplitResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("splitting sole member of an event should return 400, got %d", badSplitResp.StatusCode)
	}

	// Verify /api/events/hot reflects both E1 (2 sources) and E4 (1 source) with E1 ranked ahead.
	_, hotBody := h.DoJSON(guest, http.MethodGet, "/api/events/hot", nil)
	var hot []domain.HotEvent
	_ = json.Unmarshal(hotBody, &hot)
	if len(hot) < 2 || hot[0].ID != e1 || hot[0].UniqueSourceCount != 2 {
		t.Fatalf("expected E1 (2 sources) ranked first on /api/events/hot, got %+v", hot)
	}
}

func TestManualEventLockBlocksAutoGroupingRecomputeAndMemberReview(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 13, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()

	worldID := mustCreateInterest(t, h, owner, map[string]any{
		"name":             "国际新闻",
		"slug":             "world",
		"visibility":       "public",
		"selection_mode":   "heat_driven",
		"threshold_tier1":  55,
		"threshold_tier2":  60,
		"threshold_tier3":  68,
		"heat_min_sources": 3,
	})

	var useRecomputedVectors atomic.Bool
	embedEndpoint := h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vec := []float32{0.99, 0.10, 0.0}
		if useRecomputedVectors.Load() {
			switch {
			case strings.Contains(req.Input, "Lithium Pact S2"):
				vec = []float32{0.0, 1.0, 0.0}
			case strings.Contains(req.Input, "Lithium Policy S3"):
				vec = []float32{0.0, 0.0, 1.0}
			}
		} else {
			if strings.Contains(req.Input, "Lithium Policy S3") {
				vec = []float32{0.0, 0.0, 1.0} // initially lands in its own separate event E2
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse(vec))
	})
	llmBase := strings.TrimSuffix(embedEndpoint, "/embeddings")

	var reviewCalls atomic.Int32
	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		sysMsg := ""
		userMsg := ""
		if len(req.Messages) > 0 {
			sysMsg = req.Messages[0].Content
		}
		if len(req.Messages) > 1 {
			userMsg = req.Messages[1].Content
		}

		var content string
		switch {
		case strings.Contains(sysMsg, "成员复核") || strings.Contains(userMsg, "keep_material_ids") || strings.Contains(sysMsg, "keep_material_ids"):
			reviewCalls.Add(1)
			m1 := extractMaterialIDBySnippet(userMsg, "Lithium Pact S1")
			m2 := extractMaterialIDBySnippet(userMsg, "Lithium Pact S2")
			m3 := extractMaterialIDBySnippet(userMsg, "Lithium Policy S3")
			m4 := extractMaterialIDBySnippet(userMsg, "Unrelated Sports S4")
			// Model tries to remove locked m3, mark locked m2 as roundup, and remove unlocked m4.
			keep := []int64{}
			if m1 > 0 {
				keep = append(keep, m1)
			}
			rem := []int64{}
			if m3 > 0 {
				rem = append(rem, m3)
			}
			if m4 > 0 {
				rem = append(rem, m4)
			}
			roundup := []int64{}
			if m2 > 0 {
				roundup = append(roundup, m2)
			}
			content = fmt.Sprintf(
				`{"keep_material_ids":%s,"remove_material_ids":%s,"roundup_material_ids":%s,"event_title":"南美锂矿协议进展","event_summary":"复核摘要","reason":"尝试移除锁定与未锁定成员"}`,
				formatInt64SliceJSON(keep), formatInt64SliceJSON(rem), formatInt64SliceJSON(roundup),
			)
		case strings.Contains(sysMsg, "盲评打分器"):
			content = `{"score":82,"reason":"国际要闻"}`
		case strings.Contains(sysMsg, "中文写作") || strings.Contains(sysMsg, "中文标题"):
			content = `{"zh_title":"南美三国签署锂矿开发协议","zh_summary":"三国就锂资源供应链达成合作框架。","selection_reason":"多家国际媒体聚焦报道"}`
		default:
			content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"其他事件","event_summary":"摘要","reason":"默认"}`
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, 100, 50))
	})

	// Configure all models up front; S1+S2 (2 sources < 3) and S3 (1 source < 3) will NOT qualify yet.
	configureAllModelSteps(t, h, owner, llmBase, 1.0, 2.0)
	for _, extra := range []struct{ step, model string }{
		{"embedding", "BAAI/bge-m3"},
		{"event_group", "mock-event-group"},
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

	collectEntry := func(idx int, name, title string, tier int) {
		t.Helper()
		fURL := h.HandleExternalXML(fmt.Sprintf("/feeds/ev-lock-%d.xml", idx), fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>%s</title>
  <link>https://example.com/ev-lock-%d</link>
  <description>Coverage for %s.</description>
</item></channel></rss>`, title, idx, title))
		sID := mustCreateSource(t, h, owner, map[string]any{
			"name":         name,
			"kind":         "rss",
			"url":          fURL,
			"tier":         tier,
			"interest_ids": []int64{worldID},
		})
		cR, cB := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", sID), nil)
		if cR.StatusCode != http.StatusOK {
			t.Fatalf("collect %s failed: %d %s", name, cR.StatusCode, string(cB))
		}
	}

	// Collect S1, S2 (share vector -> E1 with 2 sources < 3) and S3 (orthogonal -> E2 with 1 source < 3).
	collectEntry(0, "World S1", "Lithium Pact S1: Three Nations Sign Accord", 1)
	collectEntry(1, "World S2", "Lithium Pact S2: Export Quotas Detailed", 3)
	collectEntry(2, "World S3", "Lithium Policy S3: Supply Chain Analysis", 3)

	// Locate material IDs and E1 before qualification.
	_, diagBody := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var diags []domain.MaterialDiagnostic
	_ = json.Unmarshal(diagBody, &diags)
	var m2, m3, e1 int64
	for _, d := range diags {
		switch {
		case strings.Contains(d.Material.Title, "Lithium Pact S1"):
			if d.EventGrouping != nil && d.EventGrouping.EventID != nil {
				e1 = *d.EventGrouping.EventID
			}
		case strings.Contains(d.Material.Title, "Lithium Pact S2"):
			m2 = d.Material.ID
		case strings.Contains(d.Material.Title, "Lithium Policy S3"):
			m3 = d.Material.ID
		}
	}
	if e1 == 0 || m2 == 0 || m3 == 0 {
		t.Fatalf("expected S1/S2/S3 grouped before lock, got e1=%d m2=%d m3=%d", e1, m2, m3)
	}

	// Lock M2 in E1 and move+lock M3 from E2 into E1 BEFORE S4 triggers ReviewHeatEventMembers.
	for _, mid := range []int64{m2, m3} {
		mr, mb := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/move", map[string]any{
			"material_id":     mid,
			"target_event_id": e1,
			"relation":        "SAME_OCCURRENCE",
			"note":            "人工修正锁定归属至南美锂矿事件",
		})
		if mr.StatusCode != http.StatusOK {
			t.Fatalf("manual lock move material %d -> E1 failed: %d %s", mid, mr.StatusCode, string(mb))
		}
	}

	// Now collect S4 (false vector merge into E1), then run pipeline so ReviewHeatEventMembers runs
	// against locked M2 & M3 and unlocked M4.
	collectEntry(3, "World S4", "Unrelated Sports S4: Stadium Schedule", 3)
	_, diagBody4 := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var diags4 []domain.MaterialDiagnostic
	_ = json.Unmarshal(diagBody4, &diags4)
	var m4 int64
	for _, d := range diags4 {
		if strings.Contains(d.Material.Title, "Unrelated Sports S4") {
			m4 = d.Material.ID
			break
		}
	}
	if m4 == 0 {
		t.Fatalf("failed to locate S4 material")
	}

	// 1. Trigger pipeline: ReviewHeatEventMembers runs (m1, m4 are unreviewed) and attempts to
	// detach locked m3 and mark locked m2 as ROUNDUP while detaching unlocked m4.
	runR, runB := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runR.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run failed: %d %s", runR.StatusCode, string(runB))
	}
	if reviewCalls.Load() == 0 {
		t.Fatalf("expected ReviewHeatEventMembers to be invoked for unreviewed members")
	}

	checkGrouping := func(matID int64) *domain.MaterialEventGrouping {
		t.Helper()
		_, b := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/admin/api/diagnostics/%d", matID), nil)
		var d domain.MaterialDiagnostic
		_ = json.Unmarshal(b, &d)
		return d.EventGrouping
	}
	g2 := checkGrouping(m2)
	g3 := checkGrouping(m3)
	g4 := checkGrouping(m4)
	if g2 == nil || g2.EventID == nil || *g2.EventID != e1 || !g2.ManualLocked {
		t.Fatalf("locked M2 must stay in E1 even when ReviewHeatEventMembers marks it ROUNDUP, got %+v", g2)
	}
	if g3 == nil || g3.EventID == nil || *g3.EventID != e1 || !g3.ManualLocked {
		t.Fatalf("locked M3 must stay in E1 even when ReviewHeatEventMembers removes it, got %+v", g3)
	}
	if g4 == nil || g4.EventID == nil || *g4.EventID == e1 {
		t.Fatalf("unlocked M4 should have been detached from E1 by ReviewHeatEventMembers, got %+v", g4)
	}

	// 2. Trigger 14-day embedding recomputation with orthogonal vectors + pipeline re-run:
	// locked M2 and M3 must remain in E1 untouched.
	useRecomputedVectors.Store(true)
	h.DoJSON(owner, http.MethodPut, "/admin/api/models/embedding", map[string]any{
		"base_url": llmBase,
		"model":    "BAAI/bge-m3-v2",
		"api_key":  "sk-test",
		"enabled":  true,
	})
	recR, recB := h.DoJSON(owner, http.MethodPost, "/admin/api/embeddings/recompute", nil)
	if recR.StatusCode != http.StatusOK {
		t.Fatalf("embedding recompute failed: %d %s", recR.StatusCode, string(recB))
	}
	h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	g2AfterRec := checkGrouping(m2)
	g3AfterRec := checkGrouping(m3)
	if g2AfterRec == nil || g2AfterRec.EventID == nil || *g2AfterRec.EventID != e1 || !g2AfterRec.ManualLocked {
		t.Fatalf("embedding recompute must not change locked M2 event assignment, got %+v", g2AfterRec)
	}
	if g3AfterRec == nil || g3AfterRec.EventID == nil || *g3AfterRec.EventID != e1 || !g3AfterRec.ManualLocked {
		t.Fatalf("embedding recompute must not change locked M3 event assignment, got %+v", g3AfterRec)
	}

	// 3. Explicitly unlock M3 (first without reprocess -> stays in E1 with manual_locked=false,
	// then with reprocess=true -> pipeline automatically re-groups M3 into its own event under new orthogonal vector).
	u1R, u1B := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/unlock", map[string]any{
		"material_id": m3,
		"reprocess":   false,
		"note":        "先解除锁定保留原归属",
	})
	if u1R.StatusCode != http.StatusOK {
		t.Fatalf("unlock event grouping (reprocess=false) failed: %d %s", u1R.StatusCode, string(u1B))
	}
	g3Unlocked := checkGrouping(m3)
	if g3Unlocked == nil || g3Unlocked.EventID == nil || *g3Unlocked.EventID != e1 || g3Unlocked.ManualLocked {
		t.Fatalf("expected M3 unlocked but still in E1 when reprocess=false, got %+v", g3Unlocked)
	}

	u2R, u2B := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/unlock", map[string]any{
		"material_id": m3,
		"reprocess":   true,
		"note":        "解除锁定并重新自动归组",
	})
	if u2R.StatusCode != http.StatusOK {
		t.Fatalf("unlock event grouping (reprocess=true) failed: %d %s", u2R.StatusCode, string(u2B))
	}
	h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	g3Regrouped := checkGrouping(m3)
	if g3Regrouped == nil || g3Regrouped.EventID == nil || *g3Regrouped.EventID == e1 || g3Regrouped.ManualLocked {
		t.Fatalf("expected unlocked+reprocessed M3 to be auto-grouped into a distinct event, got %+v", g3Regrouped)
	}
}

func TestManualCorrectionReviewRegressionsPrivacyMergeLogsAndQualifications(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 14, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	pubID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "公开AI",
		"slug":            "pub-ai",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"threshold_tier2": 65,
		"threshold_tier3": 76,
	})
	privID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "私密研报",
		"slug":            "priv-notes",
		"visibility":      "private",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"threshold_tier2": 65,
		"threshold_tier3": 76,
	})

	privFeed := h.HandleExternalXML("/feeds/priv-seed.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>PRIVATE_SEED_SECRET_TOKEN Internal Memo</title>
    <link>https://example.com/priv-seed-1</link>
    <description>Confidential private memo body SECRET_BODY_TEXT.</description>
  </item>
  <item>
    <title>PRIVATE_COMPANION_HIDDEN_REPORT</title>
    <link>https://example.com/priv-seed-2</link>
    <description>Another private report that must stay hidden from guests.</description>
  </item>
</channel></rss>`)
	pubFeed := h.HandleExternalXML("/feeds/pub-member.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>Public Announcement on Open Weights Release</title>
  <link>https://example.com/pub-member-1</link>
  <description>Public release notes for open weights model.</description>
</item></channel></rss>`)

	privSrc := mustCreateSource(t, h, owner, map[string]any{
		"name":         "Private Feed",
		"kind":         "rss",
		"url":          privFeed,
		"tier":         3,
		"interest_ids": []int64{privID},
	})
	pubSrc := mustCreateSource(t, h, owner, map[string]any{
		"name":         "Public Feed",
		"kind":         "rss",
		"url":          pubFeed,
		"tier":         3,
		"interest_ids": []int64{pubID},
	})
	h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", privSrc), nil)
	h.Clock.Advance(5 * time.Minute)
	h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", pubSrc), nil)

	_, diagBody := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var diags []domain.MaterialDiagnostic
	_ = json.Unmarshal(diagBody, &diags)
	var privSeedMat, privCompMat, pubMat int64
	for _, d := range diags {
		switch {
		case strings.Contains(d.Material.Title, "PRIVATE_SEED_SECRET_TOKEN"):
			privSeedMat = d.Material.ID
		case strings.Contains(d.Material.Title, "PRIVATE_COMPANION_HIDDEN_REPORT"):
			privCompMat = d.Material.ID
		case strings.Contains(d.Material.Title, "Public Announcement"):
			pubMat = d.Material.ID
		}
	}
	if privSeedMat == 0 || privCompMat == 0 || pubMat == 0 {
		t.Fatalf("missing collected materials: privSeed=%d privComp=%d pub=%d", privSeedMat, privCompMat, pubMat)
	}

	// 1. Create mixed event seeded by private material, then move public material into it.
	sp1R, sp1B := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/split", map[string]any{
		"material_id": privSeedMat,
		"note":        "私密首发建事件",
	})
	if sp1R.StatusCode != http.StatusOK {
		t.Fatalf("create event from private seed failed: %d %s", sp1R.StatusCode, string(sp1B))
	}
	var sp1 domain.EventSplitResult
	_ = json.Unmarshal(sp1B, &sp1)
	mixedEventID := sp1.NewEvent.ID

	mvR, mvB := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/move", map[string]any{
		"material_id":     pubMat,
		"target_event_id": mixedEventID,
		"relation":        "SAME_OCCURRENCE",
	})
	if mvR.StatusCode != http.StatusOK {
		t.Fatalf("move pubMat into mixedEvent failed: %d %s", mvR.StatusCode, string(mvB))
	}

	// Now split the private seed OUT of mixedEventID: mixedEventID's seed switches to pubMat,
	// so events.title/summary must update and NEVER leak PRIVATE_SEED_SECRET_TOKEN to guests.
	spOutR, spOutB := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/split", map[string]any{
		"material_id": privSeedMat,
		"note":        "拆出私密资料",
	})
	if spOutR.StatusCode != http.StatusOK {
		t.Fatalf("split private seed out failed: %d %s", spOutR.StatusCode, string(spOutB))
	}
	var spOut domain.EventSplitResult
	_ = json.Unmarshal(spOutB, &spOut)
	privEventID := spOut.NewEvent.ID

	guestEvR, guestEvB := h.DoJSON(guest, http.MethodGet, fmt.Sprintf("/api/events/%d", mixedEventID), nil)
	if guestEvR.StatusCode != http.StatusOK {
		t.Fatalf("guest GET mixed event failed: %d %s", guestEvR.StatusCode, string(guestEvB))
	}
	if strings.Contains(string(guestEvB), "PRIVATE_SEED_SECRET_TOKEN") || strings.Contains(string(guestEvB), "SECRET_BODY_TEXT") {
		t.Fatalf("removed private seed title/summary leaked to guest: %s", string(guestEvB))
	}
	if !strings.Contains(string(guestEvB), "Public Announcement on Open Weights Release") {
		t.Fatalf("expected mixed event title to sync to remaining public seed, got %s", string(guestEvB))
	}

	// 2. Move privCompMat into privEventID, then force-select privSeedMat into PUBLIC interest pub-ai.
	// Guest must be able to open /events/{privEventID} (200) and see privSeedMat, while privCompMat stays strictly hidden!
	h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/move", map[string]any{
		"material_id":     privCompMat,
		"target_event_id": privEventID,
	})
	fsR, fsB := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/selections", map[string]any{
		"material_id": privSeedMat,
		"interest_id": pubID,
		"action":      "force_select",
		"score":       86.0,
		"note":        "人工精选至公开领域",
	})
	if fsR.StatusCode != http.StatusOK {
		t.Fatalf("force-select private-source material into public interest failed: %d %s", fsR.StatusCode, string(fsB))
	}
	guestPrivEvR, guestPrivEvB := h.DoJSON(guest, http.MethodGet, fmt.Sprintf("/api/events/%d", privEventID), nil)
	if guestPrivEvR.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for guest accessing event of publicly force-selected material, got %d %s", guestPrivEvR.StatusCode, string(guestPrivEvB))
	}
	if strings.Contains(string(guestPrivEvB), "PRIVATE_COMPANION_HIDDEN_REPORT") {
		t.Fatalf("companion private-only material must NOT leak to guest: %s", string(guestPrivEvB))
	}

	// 3. Merge privEventID into mixedEventID -> verify existing target-event member (pubMat) ALSO gets a merge log!
	mgR, mgB := h.DoJSON(owner, http.MethodPost, "/admin/api/corrections/events/merge", map[string]any{
		"source_event_id": privEventID,
		"target_event_id": mixedEventID,
		"note":            "验证目标成员合并日志",
	})
	if mgR.StatusCode != http.StatusOK {
		t.Fatalf("merge events failed: %d %s", mgR.StatusCode, string(mgB))
	}
	_, pubDiagB := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/admin/api/diagnostics/%d", pubMat), nil)
	var pubDiag domain.MaterialDiagnostic
	_ = json.Unmarshal(pubDiagB, &pubDiag)
	hasMergeLog := false
	for _, l := range pubDiag.CorrectionLogs {
		if l.Action == domain.ManualActionMergeEvents {
			hasMergeLog = true
			break
		}
	}
	if !hasMergeLog {
		t.Fatalf("expected target-event member pubMat to have a merge_events correction log, got %+v", pubDiag.CorrectionLogs)
	}
}





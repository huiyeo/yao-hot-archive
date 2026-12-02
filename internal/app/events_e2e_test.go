package app_test

import (
	"encoding/json"
	"fmt"
	"math"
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

func openAIEmbeddingResponse(vec []float32) map[string]any {
	return map[string]any{
		"object": "list",
		"data": []map[string]any{
			{
				"object":    "embedding",
				"index":     0,
				"embedding": vec,
			},
		},
		"usage": map[string]any{
			"prompt_tokens": 20,
			"total_tokens":  20,
		},
	}
}

func TestEmbeddingIngestDegradeAndRecomputeLast14Days(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 1, 9, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()

	// 1. Verify default embedding config uses SiliconFlow free BAAI/bge-m3 and is disabled until configured.
	mResp, mBody := h.DoJSON(owner, http.MethodGet, "/admin/api/models", nil)
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/api/models failed: %d %s", mResp.StatusCode, string(mBody))
	}
	var cfgs []domain.ModelStepConfigView
	if err := json.Unmarshal(mBody, &cfgs); err != nil {
		t.Fatalf("unmarshal models: %v", err)
	}
	var embCfg *domain.ModelStepConfigView
	for i := range cfgs {
		if cfgs[i].Step == domain.ModelStepEmbedding {
			embCfg = &cfgs[i]
		}
	}
	if embCfg == nil {
		t.Fatalf("expected embedding step in /admin/api/models, got %+v", cfgs)
	}
	if embCfg.Model != domain.DefaultEmbeddingModel || embCfg.BaseURL != domain.DefaultEmbeddingBaseURL || embCfg.Enabled {
		t.Fatalf("unexpected default embedding config: %+v", embCfg)
	}

	aiID := mustCreateInterest(t, h, owner, map[string]any{
		"name":           "AI",
		"slug":           "ai",
		"visibility":     "public",
		"selection_mode": "per_item",
	})

	var (
		failEmbed  atomic.Bool
		embedCalls atomic.Int32
		mu         sync.Mutex
		seenModels []string
	)
	embedEndpoint := h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		embedCalls.Add(1)
		if failEmbed.Load() {
			http.Error(w, "embedding service temporarily down", http.StatusServiceUnavailable)
			return
		}
		var req struct {
			Model string `json:"model"`
			Input string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		seenModels = append(seenModels, req.Model)
		mu.Unlock()

		var vec []float32
		if req.Model == "BAAI/bge-m3" {
			vec = []float32{0.9, 0.1, 0.0}
		} else {
			vec = []float32{0.1, 0.9, 0.2, 0.3}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse(vec))
	})
	embedBase := strings.TrimSuffix(embedEndpoint, "/embeddings")

	// Configure embedding step with BAAI/bge-m3 pointing to local mock.
	updResp, updBody := h.DoJSON(owner, http.MethodPut, "/admin/api/models/embedding", map[string]any{
		"base_url": embedBase,
		"model":    "BAAI/bge-m3",
		"api_key":  "sk-free-siliconflow",
		"enabled":  true,
	})
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/models/embedding failed: %d %s", updResp.StatusCode, string(updBody))
	}

	// 2. Day 0 (2026-12-01): Collect an older material -> automatically embedded & persisted.
	oldFeed := h.HandleExternalXML("/feeds/emb-old.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>二十天前旧资料：初始向量入库</title>
  <link>https://example.com/emb-old</link>
  <description>这条资料将在超过 14 天后不被重算。</description>
</item></channel></rss>`)
	srcOld := mustCreateSource(t, h, owner, map[string]any{
		"name":         "旧资料信源",
		"kind":         "rss",
		"url":          oldFeed,
		"tier":         1,
		"interest_ids": []int64{aiID},
	})
	c1, cb1 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcOld), nil)
	if c1.StatusCode != http.StatusOK {
		t.Fatalf("collect old source failed: %d %s", c1.StatusCode, string(cb1))
	}

	// 3. Advance clock by 20 days -> old material is outside the 14-day window (re-login after session TTL).
	h.Clock.Advance(20 * 24 * time.Hour)
	owner = h.LoginAsOwner()

	// Collect a recent material while embedding API is UP.
	recentFeed := h.HandleExternalXML("/feeds/emb-recent.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>近期资料一号：正常向量入库</title>
  <link>https://example.com/emb-recent-1</link>
  <description>验证自动持久化向量且不计入付费预算。</description>
</item></channel></rss>`)
	srcRecent := mustCreateSource(t, h, owner, map[string]any{
		"name":         "近期信源",
		"kind":         "rss",
		"url":          recentFeed,
		"tier":         2,
		"interest_ids": []int64{aiID},
	})
	c2, cb2 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcRecent), nil)
	if c2.StatusCode != http.StatusOK {
		t.Fatalf("collect recent source failed: %d %s", c2.StatusCode, string(cb2))
	}

	// 4. Simulate embedding API outage -> collect another material; ingest MUST succeed without blocking!
	failEmbed.Store(true)
	downFeed := h.HandleExternalXML("/feeds/emb-down.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>向量降级资料二号：接口故障时不阻断入库</title>
  <link>https://example.com/emb-down-2</link>
  <description>向量服务不可用时自动退化为词面重合度。</description>
</item></channel></rss>`)
	srcDown := mustCreateSource(t, h, owner, map[string]any{
		"name":         "降级信源",
		"kind":         "rss",
		"url":          downFeed,
		"tier":         3,
		"interest_ids": []int64{aiID},
	})
	c3, cb3 := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", srcDown), nil)
	if c3.StatusCode != http.StatusOK {
		t.Fatalf("collect during embedding outage must not fail, got %d: %s", c3.StatusCode, string(cb3))
	}
	var c3Res domain.CollectResult
	_ = json.Unmarshal(cb3, &c3Res)
	if c3Res.Inserted != 1 {
		t.Fatalf("expected material inserted during embedding outage, got %+v", c3Res)
	}

	// Verify paid budget spent is strictly $0.00 (embeddings are free).
	_, bBody := h.DoJSON(owner, http.MethodGet, "/admin/api/budget", nil)
	var bStatus domain.BudgetStatus
	_ = json.Unmarshal(bBody, &bStatus)
	if bStatus.SpentUSD != 0 {
		t.Fatalf("free embedding calls must not charge paid budget, got spent=%f", bStatus.SpentUSD)
	}

	// Verify persistence of embeddings across app restart.
	h.Restart()
	owner = h.LoginAsOwner()

	_, diagBody := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var diags []domain.MaterialDiagnostic
	if err := json.Unmarshal(diagBody, &diags); err != nil {
		t.Fatalf("unmarshal diagnostics: %v", err)
	}
	byTitle := map[string]domain.MaterialDiagnostic{}
	for _, d := range diags {
		byTitle[d.Material.Title] = d
	}
	if byTitle["近期资料一号：正常向量入库"].Embedding == nil ||
		byTitle["近期资料一号：正常向量入库"].Embedding.Model != "BAAI/bge-m3" ||
		byTitle["近期资料一号：正常向量入库"].Embedding.Dims != 3 {
		t.Fatalf("expected persisted 3-dim BAAI/bge-m3 embedding after restart, got %+v", byTitle["近期资料一号：正常向量入库"].Embedding)
	}
	if byTitle["向量降级资料二号：接口故障时不阻断入库"].Embedding != nil {
		t.Fatalf("expected nil embedding when service was down, got %+v", byTitle["向量降级资料二号：接口故障时不阻断入库"].Embedding)
	}

	// 5. Switch embedding model in admin and trigger 14-day recompute -> updates ONLY the 2 materials within 14 days!
	failEmbed.Store(false)
	updResp2, updBody2 := h.DoJSON(owner, http.MethodPut, "/admin/api/models/embedding", map[string]any{
		"base_url": embedBase,
		"model":    "BAAI/bge-large-zh-v1.5",
		"enabled":  true,
	})
	if updResp2.StatusCode != http.StatusOK {
		t.Fatalf("switch embedding model failed: %d %s", updResp2.StatusCode, string(updBody2))
	}

	recResp, recBody := h.DoJSON(owner, http.MethodPost, "/admin/api/embeddings/recompute", nil)
	if recResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/api/embeddings/recompute failed: %d %s", recResp.StatusCode, string(recBody))
	}
	var recSum domain.EmbeddingRecomputeSummary
	if err := json.Unmarshal(recBody, &recSum); err != nil {
		t.Fatalf("unmarshal recompute summary: %v", err)
	}
	if recSum.Model != "BAAI/bge-large-zh-v1.5" || recSum.Scanned != 2 || recSum.Updated != 2 || recSum.Failed != 0 {
		t.Fatalf("expected 14-day recompute to update 2 recent materials only, got %+v", recSum)
	}

	// Verify old material (>14 days) stayed on BAAI/bge-m3 (3 dims), while both recent materials moved to new model (4 dims).
	_, diagBody2 := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var diags2 []domain.MaterialDiagnostic
	_ = json.Unmarshal(diagBody2, &diags2)
	byTitle2 := map[string]domain.MaterialDiagnostic{}
	for _, d := range diags2 {
		byTitle2[d.Material.Title] = d
	}
	if byTitle2["二十天前旧资料：初始向量入库"].Embedding == nil || byTitle2["二十天前旧资料：初始向量入库"].Embedding.Model != "BAAI/bge-m3" || byTitle2["二十天前旧资料：初始向量入库"].Embedding.Dims != 3 {
		t.Fatalf("material older than 14 days must NOT be recomputed, got %+v", byTitle2["二十天前旧资料：初始向量入库"].Embedding)
	}
	for _, title := range []string{"近期资料一号：正常向量入库", "向量降级资料二号：接口故障时不阻断入库"} {
		e := byTitle2[title].Embedding
		if e == nil || e.Model != "BAAI/bge-large-zh-v1.5" || e.Dims != 4 {
			t.Fatalf("recent material %q should be recomputed to 4-dim BAAI/bge-large-zh-v1.5, got %+v", title, e)
		}
	}
}

func TestEventGroupingRelationsReviewDedupAnd14DayRecall(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 1, 9, 0, 0, 0, clock.ShanghaiLocation))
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
	finID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "财经",
		"slug":            "finance",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"threshold_tier2": 65,
		"threshold_tier3": 76,
	})

	var (
		mu                sync.Mutex
		groupRequests     []string
		reviewRequests    []string
		scoreCallsByTitle = map[string]int{}
		embedDown         atomic.Bool
	)

	embedEndpoint := h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		if embedDown.Load() {
			http.Error(w, "embedding down", http.StatusServiceUnavailable)
			return
		}
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		// Assign deterministic directional vectors by semantic cluster.
		vec := []float32{0.0, 0.0, 1.0}
		switch {
		case strings.Contains(req.Input, "星辰大模型") || strings.Contains(req.Input, "星辰"):
			vec = []float32{0.98, 0.20, 0.0}
		case strings.Contains(req.Input, "深海光缆"):
			vec = []float32{0.0, 0.99, 0.14}
		case strings.Contains(req.Input, "本周科技综述"):
			vec = []float32{0.95, 0.30, 0.0} // Intentionally close in embedding space to test ROUNDUP rejection!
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

		var content string
		mu.Lock()
		switch req.Model {
		case "mock-prescreen-model":
			switch {
			case strings.Contains(userMsg, "远古旧事件"):
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"AI相关"}]}`, aiID)
			case strings.Contains(userMsg, "星辰大模型首发"):
				// Pass AI only on report #1 so report #2 can test cross-interest selection in 财经 while deduped in AI!
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"AI相关"},{"interest_id":%d,"verdict":"BLOCK","reason":"首篇未涉及财报"}]}`, aiID, finID)
			case strings.Contains(userMsg, "星辰大模型同次转述"):
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"AI相关"},{"interest_id":%d,"verdict":"PASS","reason":"涉及商业定价"}]}`, aiID, finID)
			case strings.Contains(userMsg, "星辰大模型开源权重"):
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"重大新进展"},{"interest_id":%d,"verdict":"BLOCK","reason":"纯技术开源"}]}`, aiID, finID)
			case strings.Contains(userMsg, "本周科技综述"):
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"科技盘点"},{"interest_id":%d,"verdict":"BLOCK","reason":"泛盘点"}]}`, aiID, finID)
			case strings.Contains(userMsg, "深海光缆"):
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"算力基建"},{"interest_id":%d,"verdict":"BLOCK","reason":"略"}]}`, aiID, finID)
			default:
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"相关"}]}`, aiID)
			}
		case "mock-event-group-model":
			groupRequests = append(groupRequests, userMsg)
			switch {
			case strings.Contains(userMsg, "远古旧事件"):
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"远古星辰测试事件","event_summary":"15 天前的旧事件。","reason":"无候选"}`
			case strings.Contains(userMsg, "星辰大模型首发"):
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"星辰大模型正式发布","event_summary":"星辰实验室发布新一代星辰大模型并公布基准数据。","reason":"全新独立事件"}`
			case strings.Contains(userMsg, "星辰大模型同次转述"):
				// Extract event ID of "星辰大模型正式发布" from candidate prompt (will be event_id=2).
				content = `{"relation":"SAME_OCCURRENCE","target_event_id":2,"event_title":"星辰大模型正式发布","event_summary":"同一次发布报道。","reason":"报道同一场发布会"}`
			case strings.Contains(userMsg, "星辰大模型开源权重"):
				content = `{"relation":"SAME_STORY","target_event_id":2,"event_title":"星辰大模型正式发布","event_summary":"星辰实验室追加开源完整权重与推理脚本。","reason":"同一事件后续重大进展"}`
			case strings.Contains(userMsg, "本周科技综述"):
				// Intentionally have event_group misclassify as SAME_OCCURRENCE so event_review must catch & override to ROUNDUP!
				content = `{"relation":"SAME_OCCURRENCE","target_event_id":2,"event_title":"星辰大模型正式发布","event_summary":"综述提及星辰。","reason":"初判误合并"}`
			case strings.Contains(userMsg, "深海光缆"):
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"跨太平洋深海光缆扩容","event_summary":"运营商宣布新建低时延深海光缆。","reason":"完全不同的事件"}`
			case strings.Contains(userMsg, "星辰大模型词面降级跟进"):
				content = `{"relation":"SAME_OCCURRENCE","target_event_id":2,"event_title":"星辰大模型正式发布","event_summary":"词面召回后归入同一事件。","reason":"向量停机期间通过词面重合度召回"}`
			default:
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"默认事件","event_summary":"摘要","reason":"默认"}`
			}
		case "mock-event-review-model":
			reviewRequests = append(reviewRequests, userMsg)
			if strings.Contains(userMsg, "本周科技综述") {
				// Independent review model catches the roundup and refuses single-event merge!
				content = `{"relation":"ROUNDUP","target_event_id":0,"reason":"复核确认：属于多事件综合稿，不得并入单事件"}`
			} else if strings.Contains(userMsg, "星辰大模型同次转述") || strings.Contains(userMsg, "星辰大模型词面降级跟进") {
				content = `{"relation":"SAME_OCCURRENCE","target_event_id":2,"reason":"复核确认同次报道"}`
			} else if strings.Contains(userMsg, "星辰大模型开源权重") {
				content = `{"relation":"SAME_STORY","target_event_id":2,"reason":"复核确认新进展"}`
			} else {
				content = `{"relation":"UNRELATED","target_event_id":0,"reason":"复核确认独立事件"}`
			}
		case "mock-score-model":
			for _, key := range []string{"远古旧事件", "星辰大模型首发", "星辰大模型同次转述", "星辰大模型开源权重", "本周科技综述", "深海光缆", "星辰大模型词面降级跟进"} {
				if strings.Contains(userMsg, key) {
					scoreCallsByTitle[key+":"+extractInterestLine(sysMsg)]++
				}
			}
			content = `{"score":86,"reason":"高价值内容"}`
		case "mock-write-model":
			switch {
			case strings.Contains(userMsg, "星辰大模型首发"):
				content = `{"zh_title":"【首发精选】星辰大模型正式发布并公布核心指标","zh_summary":"星辰实验室发布新一代星辰大模型，推理成本下降 50%。","selection_reason":"AI 核心发布"}`
			case strings.Contains(userMsg, "星辰大模型同次转述"):
				content = `{"zh_title":"【财经视角精选】星辰大模型商业化定价冲击云厂商毛利","zh_summary":"星辰大模型激进定价引发资本市场重新评估推理云毛利率。","selection_reason":"财经产业链影响"}`
			case strings.Contains(userMsg, "星辰大模型开源权重"):
				content = `{"zh_title":"【新进展精选】星辰大模型正式开源全部权重与推理代码","zh_summary":"发布 4 小时后星辰实验室追加开源完整权重与部署脚本。","selection_reason":"重大后续进展"}`
			case strings.Contains(userMsg, "本周科技综述"):
				content = `{"zh_title":"【综合稿】本周 AI 与芯片行业五大动态速览","zh_summary":"汇总本周星辰发布、光缆扩容等多项动态。","selection_reason":"周度汇总"}`
			case strings.Contains(userMsg, "深海光缆"):
				content = `{"zh_title":"跨太平洋深海光缆扩容项目启动","zh_summary":"多家运营商启动低时延跨海光缆扩容。","selection_reason":"算力基础设施"}`
			default:
				content = `{"zh_title":"远古事件精选","zh_summary":"旧事件摘要。","selection_reason":"历史基准"}`
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, 1000, 500))
	})

	// Configure prescreen, score, write, embedding, event_group, and optional event_review.
	configureAllModelSteps(t, h, owner, llmBase, 1.0, 2.0)
	for _, extra := range []struct {
		step, model string
		inP, outP   float64
	}{
		{"embedding", "BAAI/bge-m3", 0, 0},
		{"event_group", "mock-event-group-model", 1.0, 2.0},
		{"event_review", "mock-event-review-model", 1.0, 2.0},
	} {
		resp, body := h.DoJSON(owner, http.MethodPut, "/admin/api/models/"+extra.step, map[string]any{
			"base_url":            llmBase,
			"model":               extra.model,
			"api_key":             "sk-" + extra.step,
			"input_price_per_1m":  extra.inP,
			"output_price_per_1m": extra.outP,
			"enabled":             true,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("configure %s failed: %d %s", extra.step, resp.StatusCode, string(body))
		}
	}

	// Step A (Day 0): Ingest an old event with the SAME vector as 星辰大模型.
	oldFeed := h.HandleExternalXML("/feeds/ev-old.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>远古旧事件：星辰大模型早期预览传闻</title>
  <link>https://example.com/ev-old-1</link>
  <description>十五天前的旧事件，不应出现在 14 天召回候选中。</description>
</item></channel></rss>`)
	srcOld := mustCreateSource(t, h, owner, map[string]any{
		"name":         "旧闻源",
		"kind":         "rss",
		"url":          oldFeed,
		"tier":         1,
		"interest_ids": []int64{aiID},
	})
	mustCollectAndRunPipeline(t, h, owner, srcOld)

	// Advance clock by 15 days -> Event #1 ("远古星辰测试事件") falls strictly outside the 14-day recall window!
	h.Clock.Advance(15 * 24 * time.Hour)
	owner = h.LoginAsOwner()

	// Step B (Day 15): Ingest 5 reports sequentially to exercise UNRELATED, SAME_OCCURRENCE, SAME_STORY, ROUNDUP, and second UNRELATED.
	pushSrc := mustCreateSource(t, h, owner, map[string]any{
		"name":         "快讯源A",
		"kind":         "push",
		"tier":         1,
		"push_token":   "tok-ev-a",
		"interest_ids": []int64{aiID, finID},
	})
	_ = pushSrc

	pushBatch := func(token string, title, link, body string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(fmt.Sprintf(
			`{"materials":[{"title":%q,"url":%q,"body":%q}]}`, title, link, body,
		)))
		if err != nil {
			t.Fatalf("new push req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := guest.Do(req)
		if err != nil {
			t.Fatalf("push %s: %v", title, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("push %s failed: %d", title, resp.StatusCode)
		}
		r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("pipeline run after %s failed: %d %s", title, r.StatusCode, string(b))
		}
	}

	mustCreateSource(t, h, owner, map[string]any{
		"name":         "快讯源B",
		"kind":         "push",
		"tier":         1,
		"push_token":   "tok-ev-b",
		"interest_ids": []int64{aiID, finID},
	})

	// 1. First 星辰大模型 report -> creates Event #2 (must NOT recall 15-day-old Event #1!).
	pushBatch("tok-ev-a", "星辰大模型首发：推理成本腰斩", "https://example.com/xingchen-1", "星辰实验室正式发布新一代星辰大模型并公布完整评测数据。")

	// 2. Second report from Source B on SAME_OCCURRENCE -> deduped in AI, still selected in 财经!
	h.Clock.Advance(30 * time.Minute)
	pushBatch("tok-ev-b", "星辰大模型同次转述：定价冲击云厂商", "https://example.com/xingchen-2", "媒体跟进报道同一场星辰大模型发布会与商业定价。")

	// 3. New progression (SAME_STORY) -> attached to Event #2 AND surfaces as follow-up 精选 in AI!
	h.Clock.Advance(2 * time.Hour)
	pushBatch("tok-ev-a", "星辰大模型开源权重与推理脚本", "https://example.com/xingchen-3", "星辰实验室宣布正式开源星辰大模型全部权重与部署工具。")

	// 4. Multi-event ROUNDUP -> event_group misclassifies as SAME_OCCURRENCE, event_review overrides to ROUNDUP (NOT merged!).
	h.Clock.Advance(30 * time.Minute)
	pushBatch("tok-ev-b", "本周科技综述：星辰发布与海外光缆等五大动态", "https://example.com/roundup-1", "综合盘点本周星辰大模型、深海光缆与芯片行业多件新闻。")

	// 5. Unrelated event -> creates Event #3.
	h.Clock.Advance(30 * time.Minute)
	pushBatch("tok-ev-b", "深海光缆跨太平洋扩容项目启动", "https://example.com/cable-1", "跨太平洋深海光缆宣布新一轮扩容投资计划。")

	// 6. Embedding service outage -> lexical overlap fallback STILL recalls Event #2 ("星辰大模型正式发布")!
	embedDown.Store(true)
	h.Clock.Advance(30 * time.Minute)
	pushBatch("tok-ev-b", "星辰大模型词面降级跟进：发布细节汇总", "https://example.com/xingchen-lexical", "星辰实验室发布新一代星辰大模型并公布基准数据，向量故障时靠词面重合度召回。")

	// Assertions:
	// (a) 15-day-old Event #1 must NEVER appear in any Day-15 event_group candidate prompt.
	mu.Lock()
	gReqs := append([]string(nil), groupRequests...)
	rReqs := append([]string(nil), reviewRequests...)
	scoreCounts := map[string]int{}
	for k, v := range scoreCallsByTitle {
		scoreCounts[k] = v
	}
	mu.Unlock()

	for _, reqText := range gReqs {
		if strings.Contains(reqText, "远古星辰测试事件") {
			t.Fatalf("14-DAY WINDOW BREACH: 15-day-old event was sent as candidate:\n%s", reqText)
		}
	}
	if len(rReqs) == 0 {
		t.Fatalf("expected optional event_review model to be invoked when configured")
	}

	// (b) SAME_OCCURRENCE report #2 must NOT be scored in AI (already has 精选 for Event #2),
	//     but MUST be scored (2 blind calls) in 财经 (no 精选 for Event #2 yet)!
	if scoreCounts["星辰大模型同次转述:AI"] != 0 {
		t.Fatalf("SAME_OCCURRENCE report must skip AI scoring when event already selected in AI, got %d calls", scoreCounts["星辰大模型同次转述:AI"])
	}
	if scoreCounts["星辰大模型同次转述:财经"] != 2 {
		t.Fatalf("SAME_OCCURRENCE report must still be scored in 财经 where event has no selection yet, got %d calls", scoreCounts["星辰大模型同次转述:财经"])
	}
	// (c) SAME_STORY report #3 MUST be scored in AI and surface as follow-up!
	if scoreCounts["星辰大模型开源权重:AI"] != 2 {
		t.Fatalf("SAME_STORY progression must be scored in AI, got %d calls", scoreCounts["星辰大模型开源权重:AI"])
	}

	// (d) Verify diagnostics for all grouping relations, lexical fallback, review override, and dedup status.
	_, diagBody := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var diags []domain.MaterialDiagnostic
	_ = json.Unmarshal(diagBody, &diags)
	byTitle := map[string]domain.MaterialDiagnostic{}
	for _, d := range diags {
		byTitle[d.Material.Title] = d
	}

	// Roundup must have Relation=ROUNDUP, EventID=nil, Reviewed=true.
	roundupDiag := byTitle["本周科技综述：星辰发布与海外光缆等五大动态"]
	if roundupDiag.EventGrouping == nil || roundupDiag.EventGrouping.Relation != domain.EventRelationRoundup || roundupDiag.EventGrouping.EventID != nil || !roundupDiag.EventGrouping.Reviewed {
		t.Fatalf("expected roundup overridden by event_review with nil EventID, got %+v", roundupDiag.EventGrouping)
	}

	// Lexical fallback report must have RecallMode=lexical and attach to Event #2!
	lexDiag := byTitle["星辰大模型词面降级跟进：发布细节汇总"]
	if lexDiag.EventGrouping == nil || lexDiag.EventGrouping.RecallMode != domain.RecallModeLexical || lexDiag.EventGrouping.EventID == nil || *lexDiag.EventGrouping.EventID != 2 {
		t.Fatalf("expected lexical fallback recall to attach to Event #2, got %+v", lexDiag.EventGrouping)
	}

	// Report #2 AI selection must be marked 'deduped' (selected=false), while 财经 selection is 'selected'.
	rep2Diag := byTitle["星辰大模型同次转述：定价冲击云厂商"]
	var aiDeduped, finSelected bool
	for _, sel := range rep2Diag.Selections {
		if sel.InterestName == "AI" && sel.Status == domain.SelectionStatusDeduped && !sel.Selected {
			aiDeduped = true
		}
		if sel.InterestName == "财经" && sel.Status == domain.SelectionStatusSelected && sel.Selected {
			finSelected = true
		}
	}
	if !aiDeduped || !finSelected {
		t.Fatalf("expected report #2 AI=deduped and 财经=selected, got %+v", rep2Diag.Selections)
	}

	// (e) Homepage & AI interest page: shows首发精选 + 进展跟进 (SAME_STORY), does NOT show duplicate AI selection for report #2.
	_, aiHTML := h.GetHTML(guest, "/interests/ai")
	for _, want := range []string{"【首发精选】星辰大模型正式发布并公布核心指标", "【新进展精选】星辰大模型正式开源全部权重与推理代码", "进展跟进"} {
		if !strings.Contains(aiHTML, want) {
			t.Fatalf("GET /interests/ai missing %q", want)
		}
	}
	if strings.Contains(aiHTML, "【财经视角精选】") {
		t.Fatalf("AI interest page must not include 财经 selection")
	}

	// (f) Verify event_group and event_review usage is recorded in monthly budget ledger.
	_, budgetBody := h.DoJSON(owner, http.MethodGet, "/admin/api/budget", nil)
	var bStatus domain.BudgetStatus
	_ = json.Unmarshal(budgetBody, &bStatus)
	var groupCalls, reviewCalls int
	for _, s := range bStatus.StepBreakdown {
		if s.Step == domain.ModelStepEventGroup {
			groupCalls = s.Calls
		}
		if s.Step == domain.ModelStepEventReview {
			reviewCalls = s.Calls
		}
	}
	if groupCalls == 0 || reviewCalls == 0 || bStatus.SpentUSD <= 0 {
		t.Fatalf("expected event_group and event_review billed in budget ledger, got %+v", bStatus)
	}
}

func extractInterestLine(sysMsg string) string {
	for _, line := range strings.Split(sysMsg, "\n") {
		if strings.HasPrefix(line, "关注领域：") {
			return strings.TrimSpace(strings.TrimPrefix(line, "关注领域："))
		}
	}
	return ""
}

func mustCollectAndRunPipeline(t *testing.T, h *testkit.Harness, owner *http.Client, sourceID int64) {
	t.Helper()
	resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", sourceID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("collect source %d failed: %d %s", sourceID, resp.StatusCode, string(body))
	}
	r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run failed: %d %s", r.StatusCode, string(b))
	}
}

func TestGlobalHeatDecaySnapshotsNewAndRising(t *testing.T) {
	h := testkit.NewHarness(t)
	t0 := time.Date(2026, 12, 10, 8, 0, 0, 0, clock.ShanghaiLocation)
	h.Clock.Set(t0)
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	worldID := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "国际要闻",
		"slug":            "world",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 90,
		"threshold_tier2": 90,
		"threshold_tier3": 90,
	})

	llmBase := h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var userMsg string
		for _, m := range req.Messages {
			if m.Role == "user" {
				userMsg += m.Content + "\n"
			}
		}

		var content string
		switch req.Model {
		case "mock-prescreen-model":
			content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"相关"}]}`, worldID)
		case "mock-score-model":
			content = `{"score":50,"reason":"低于门槛，仅用于验证热度"}`
		default:
			switch {
			case strings.Contains(userMsg, "能源峰会首发"):
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"全球能源峰会达成协议","event_summary":"多国在能源峰会签署减排协议。","reason":"新建事件A"}`
			case strings.Contains(userMsg, "能源峰会"):
				content = `{"relation":"SAME_OCCURRENCE","target_event_id":1,"event_title":"全球能源峰会达成协议","event_summary":"同事件报道。","reason":"归入事件A"}`
			case strings.Contains(userMsg, "月球基地"):
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"月球南极科研基地计划公布","event_summary":"多国航天局公布月球南极联合计划。","reason":"新建事件B"}`
			default:
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"其他事件","event_summary":"摘要","reason":"默认"}`
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, 200, 100))
	})
	llmBase = strings.TrimSuffix(llmBase, "/chat/completions")

	configureAllModelSteps(t, h, owner, llmBase, 0.5, 1.0)
	resp, body := h.DoJSON(owner, http.MethodPut, "/admin/api/models/event_group", map[string]any{
		"base_url":            llmBase,
		"model":               "mock-event-group",
		"api_key":             "sk-eg",
		"input_price_per_1m":  0.5,
		"output_price_per_1m": 1.0,
		"enabled":             true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("configure event_group failed: %d %s", resp.StatusCode, string(body))
	}

	// Create 4 independent push sources mounted to 国际新闻.
	tokens := []string{"tok-heat-1", "tok-heat-2", "tok-heat-3", "tok-heat-4"}
	for i, tok := range tokens {
		mustCreateSource(t, h, owner, map[string]any{
			"name":         fmt.Sprintf("独立信源%d", i+1),
			"kind":         "push",
			"tier":         3,
			"push_token":   tok,
			"interest_ids": []int64{worldID},
		})
	}

	pushAndRun := func(tok, title, link, bodyText string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(fmt.Sprintf(
			`{"materials":[{"title":%q,"url":%q,"body":%q}]}`, title, link, bodyText,
		)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		pResp, err := guest.Do(req)
		if err != nil {
			t.Fatalf("push %s: %v", title, err)
		}
		pResp.Body.Close()
		if pResp.StatusCode != http.StatusOK {
			t.Fatalf("push %s status=%d", title, pResp.StatusCode)
		}
		r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("pipeline run failed: %d %s", r.StatusCode, string(b))
		}
	}

	getHot := func() map[string]domain.HotEvent {
		t.Helper()
		r, b := h.DoJSON(guest, http.MethodGet, "/api/events/hot", nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/events/hot failed: %d %s", r.StatusCode, string(b))
		}
		var list []domain.HotEvent
		if err := json.Unmarshal(b, &list); err != nil {
			t.Fatalf("unmarshal hot events: %v", err)
		}
		m := make(map[string]domain.HotEvent, len(list))
		for _, ev := range list {
			m[ev.Title] = ev
		}
		return m
	}

	// T = 0h: Source 1 posts TWICE about Event A -> MUST count only ONCE (heat = 1.0, unique = 1)!
	const energyBody = "全球能源峰会达成协议与多国签署减排承诺细节。"
	pushAndRun("tok-heat-1", "能源峰会首发：协议文本出炉", "https://example.com/energy-1", energyBody)
	pushAndRun("tok-heat-1", "能源峰会追踪：同信源第二篇快讯", "https://example.com/energy-1b", energyBody)

	hot0 := getHot()
	evA := hot0["全球能源峰会达成协议"]
	if evA.UniqueSourceCount != 1 || math.Abs(evA.Heat-1.0) > 1e-4 {
		t.Fatalf("same source posting twice must count once (heat=1.0, unique=1), got %+v", evA)
	}
	if evA.Trend != domain.HeatTrendNew || evA.TrendLabel != "新" {
		t.Fatalf("newly created event must be badged 新, got %+v", evA)
	}

	// T = 0h: Source 2 also reports Event A -> 2 independent sources, heat = 2.0, still "新".
	pushAndRun("tok-heat-2", "能源峰会：第二家独立信源确认协议", "https://example.com/energy-2", energyBody)
	hot0b := getHot()
	evA = hot0b["全球能源峰会达成协议"]
	if evA.UniqueSourceCount != 2 || math.Abs(evA.Heat-2.0) > 1e-4 {
		t.Fatalf("expected heat=2.0 with 2 unique sources, got %+v", evA)
	}

	// Fast-forward +6h:
	// - Event A decays to 2 * 2^(-6/24) = 2 * 2^(-0.25) ~= 1.68179, no longer "新".
	h.Clock.Advance(6 * time.Hour)
	hot6 := getHot()
	evA6 := hot6["全球能源峰会达成协议"]
	want6 := 2.0 * math.Pow(2, -6.0/24.0)
	if math.Abs(evA6.Heat-want6) > 1e-3 {
		t.Fatalf("at +6h expected heat %.4f, got %.4f", want6, evA6.Heat)
	}
	if evA6.Trend != domain.HeatTrendSteady {
		t.Fatalf("at +6h without new sources, expected steady trend (not 新 or 上升), got %+v", evA6)
	}

	// Still at T+6h: Sources 3 and 4 report Event A -> heat jumps to want6 + 2.0 > 2.0 (baseline 6h ago) -> "上升"!
	// Also create brand-new Event B at T+6h -> Event B is "新"!
	pushAndRun("tok-heat-3", "能源峰会：第三家媒体深度解读", "https://example.com/energy-3", energyBody)
	pushAndRun("tok-heat-4", "能源峰会：第四家媒体公布细节", "https://example.com/energy-4", energyBody)
	pushAndRun("tok-heat-1", "月球基地：南极科研站蓝图公布", "https://example.com/moon-1", "多国航天机构公布月球南极科研基地建设蓝图。")

	hot6Rising := getHot()
	evA6R := hot6Rising["全球能源峰会达成协议"]
	want6R := want6 + 2.0
	if evA6R.UniqueSourceCount != 4 || math.Abs(evA6R.Heat-want6R) > 1e-3 {
		t.Fatalf("at +6h with 2 new sources expected heat %.4f (unique=4), got %+v", want6R, evA6R)
	}
	if evA6R.Trend != domain.HeatTrendRising || evA6R.TrendLabel != "上升" {
		t.Fatalf("expected Event A to be marked 上升 compared to 6h ago (%.4f -> %.4f), got %+v", evA6R.PreviousHeat6h, evA6R.Heat, evA6R)
	}
	evB6 := hot6Rising["月球南极科研基地计划公布"]
	if evB6.Trend != domain.HeatTrendNew || evB6.TrendLabel != "新" || math.Abs(evB6.Heat-1.0) > 1e-3 {
		t.Fatalf("expected newly created Event B at T+6h to be marked 新 with heat 1.0, got %+v", evB6)
	}

	// Record snapshots via heat refresh API at T+6h, then fast-forward +24h (now T+30h):
	// Event B (age=24h) MUST have exact half-life decay = 0.5000!
	refResp, refBody := h.DoJSON(owner, http.MethodPost, "/admin/api/events/heat/refresh", nil)
	if refResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/api/events/heat/refresh failed: %d %s", refResp.StatusCode, string(refBody))
	}

	h.Clock.Advance(24 * time.Hour)
	hot30 := getHot()
	evB30 := hot30["月球南极科研基地计划公布"]
	if math.Abs(evB30.Heat-0.5) > 1e-3 {
		t.Fatalf("at +24h half-life expected Event B heat=0.5000, got %.4f", evB30.Heat)
	}
	evA30 := hot30["全球能源峰会达成协议"]
	wantA30 := 2.0*math.Pow(2, -30.0/24.0) + 2.0*math.Pow(2, -24.0/24.0)
	if math.Abs(evA30.Heat-wantA30) > 1e-3 {
		t.Fatalf("at T+30h expected Event A heat=%.4f, got %.4f", wantA30, evA30.Heat)
	}

	// Fast-forward another +24h (now T+54h: T0 sources are 54h old >= 48h, T+6h sources are 48h old >= 48h):
	// Both events are outside the 48-hour sliding window -> heat drops to 0 and excluded from active hot list!
	h.Clock.Advance(24 * time.Hour)
	hot54 := getHot()
	if ev, ok := hot54["全球能源峰会达成协议"]; ok && ev.Heat > 0 {
		t.Fatalf("after 48h window elapsed, Event A heat must be 0, got %+v", ev)
	}
	if ev, ok := hot54["月球南极科研基地计划公布"]; ok && ev.Heat > 0 {
		t.Fatalf("after 48h window elapsed, Event B heat must be 0, got %+v", ev)
	}
}

func TestHomepageHotEventsEventDetailTimelineAndPrivacyIsolation(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 15, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	pubAI := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "AI",
		"slug":            "ai",
		"visibility":      "public",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"threshold_tier2": 65,
		"threshold_tier3": 76,
	})
	privSecret := mustCreateInterest(t, h, owner, map[string]any{
		"name":            "绝密情报",
		"slug":            "secret-intel",
		"visibility":      "private",
		"selection_mode":  "per_item",
		"threshold_tier1": 60,
		"threshold_tier2": 65,
		"threshold_tier3": 76,
	})

	llmBase := h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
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

		var content string
		switch req.Model {
		case "mock-prescreen-model":
			switch {
			case strings.Contains(userMsg, "公开芯片发布"):
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"公开AI"}]}`, pubAI)
			case strings.Contains(userMsg, "跨界后续进展"):
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"公开进展"},{"interest_id":%d,"verdict":"PASS","reason":"私密估值"}]}`, pubAI, privSecret)
			case strings.Contains(userMsg, "私密渠道补充") || strings.Contains(userMsg, "纯私密并购"):
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"私密关注"}]}`, privSecret)
			}
		case "mock-event-group-model":
			switch {
			case strings.Contains(userMsg, "公开芯片发布"):
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"新一代量子芯片架构发布","event_summary":"研究机构公布新一代量子芯片突破。","reason":"公开混合事件"}`
			case strings.Contains(userMsg, "跨界后续进展"):
				content = `{"relation":"SAME_STORY","target_event_id":1,"event_title":"新一代量子芯片架构发布","event_summary":"新进展：首批商业验证集群上线。","reason":"后续进展"}`
			case strings.Contains(userMsg, "私密渠道补充"):
				content = `{"relation":"SAME_OCCURRENCE","target_event_id":1,"event_title":"新一代量子芯片架构发布","event_summary":"私密补充。","reason":"同事件私密来源"}`
			case strings.Contains(userMsg, "纯私密并购"):
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"绝密半导体并购内幕","event_summary":"仅属私密关注领域的内部交易追踪。","reason":"纯私密事件"}`
			}
		case "mock-score-model":
			content = `{"score":88,"reason":"高质量"}`
		case "mock-write-model":
			switch {
			case strings.Contains(sysMsg, "绝密情报") && strings.Contains(userMsg, "纯私密并购"):
				content = `{"zh_title":"【纯私密精选】绝密半导体并购内幕曝光","zh_summary":"答案前置：该私密事件绝不可对访客暴露。","selection_reason":"私密追踪"}`
			case strings.Contains(sysMsg, "绝密情报"):
				content = `{"zh_title":"【绝密情报精选】量子芯片背后保密供应链名单","zh_summary":"答案前置：仅站主可见的私密领域精选关联。","selection_reason":"私密供应链分析"}`
			case strings.Contains(userMsg, "跨界后续进展"):
				content = `{"zh_title":"【公开跟进】量子芯片商业验证集群正式上线","zh_summary":"答案前置：首批商业验证集群已完成实测上线。","selection_reason":"公开进展跟进"}`
			default:
				content = `{"zh_title":"【公开首发】新一代量子芯片架构正式发布","zh_summary":"答案前置：新架构将纠错开销降低 60%。","selection_reason":"公开重大突破"}`
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, 300, 150))
	})
	llmBase = strings.TrimSuffix(llmBase, "/chat/completions")

	configureAllModelSteps(t, h, owner, llmBase, 1.0, 2.0)
	h.DoJSON(owner, http.MethodPut, "/admin/api/models/event_group", map[string]any{
		"base_url": llmBase, "model": "mock-event-group-model", "api_key": "sk-eg", "enabled": true,
	})

	mustCreateSource(t, h, owner, map[string]any{
		"name": "公开科技快讯", "kind": "push", "tier": 1, "push_token": "tok-pub", "interest_ids": []int64{pubAI},
	})
	mustCreateSource(t, h, owner, map[string]any{
		"name": "跨界通讯社", "kind": "push", "tier": 1, "push_token": "tok-shared", "interest_ids": []int64{pubAI, privSecret},
	})
	mustCreateSource(t, h, owner, map[string]any{
		"name": "私密内参渠道", "kind": "push", "tier": 1, "push_token": "tok-priv", "interest_ids": []int64{privSecret},
	})

	push := func(tok, title, link, body string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(fmt.Sprintf(
			`{"materials":[{"title":%q,"url":%q,"body":%q}]}`, title, link, body,
		)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := guest.Do(req)
		if err != nil {
			t.Fatalf("push %s: %v", title, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("push %s status=%d", title, resp.StatusCode)
		}
		r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("pipeline run: %d %s", r.StatusCode, string(b))
		}
	}

	// Event #1 (mixed):
	// 10:00 public initial report
	push("tok-pub", "公开芯片发布：量子芯片纠错突破", "https://example.com/q-1", "研究机构正式发布新一代量子芯片架构。")
	// 11:00 private-only source report on same event
	h.Clock.Advance(1 * time.Hour)
	push("tok-priv", "私密渠道补充：新一代量子芯片架构机密代工厂细节XYZ", "https://example.com/q-priv", "新一代量子芯片架构发布背后，仅私密内参渠道掌握的代工厂机密细节XYZ。")
	// 12:00 shared-source SAME_STORY progression (selected in BOTH AI and 绝密情报!)
	h.Clock.Advance(1 * time.Hour)
	push("tok-shared", "跨界后续进展：量子芯片验证集群上线", "https://example.com/q-2", "首批商业验证集群完成部署并对外开放测试。")

	// Event #2 (purely private):
	h.Clock.Advance(30 * time.Minute)
	push("tok-priv", "纯私密并购：内部交易追踪机密案", "https://example.com/priv-only", "仅属于私密关注领域的内部交易事件。")

	// 1. Owner homepage sees BOTH Event #1 and Event #2 in hot events leaderboard.
	ownerHomeResp, ownerHomeHTML := h.GetHTML(owner, "/")
	if ownerHomeResp.StatusCode != http.StatusOK {
		t.Fatalf("owner GET / status=%d", ownerHomeResp.StatusCode)
	}
	for _, want := range []string{"全站热点事件榜", "新一代量子芯片架构发布", "绝密半导体并购内幕", "/events/1", "/events/2"} {
		if !strings.Contains(ownerHomeHTML, want) {
			t.Fatalf("owner GET / missing %q", want)
		}
	}

	// 2. Guest homepage sees Event #1 in hot events leaderboard + card accordion, ZERO leaks of Event #2 or private reports/selections!
	guestHomeResp, guestHomeHTML := h.GetHTML(guest, "/")
	if guestHomeResp.StatusCode != http.StatusOK {
		t.Fatalf("guest GET / status=%d", guestHomeResp.StatusCode)
	}
	for _, want := range []string{"全站热点事件榜", "新一代量子芯片架构发布", "/events/1", "公开芯片发布：量子芯片纠错突破", "跨界后续进展：量子芯片验证集群上线"} {
		if !strings.Contains(guestHomeHTML, want) {
			t.Fatalf("guest GET / missing expected public event content %q", want)
		}
	}
	for _, forbid := range []string{"绝密半导体并购内幕", "/events/2", "私密内参渠道", "机密代工厂细节XYZ", "绝密情报", "【绝密情报精选】", "【纯私密精选】"} {
		if strings.Contains(guestHomeHTML, forbid) {
			t.Fatalf("PRIVACY LEAK on guest GET /: found forbidden %q", forbid)
		}
	}

	// 3. Guest accessing purely private Event #2 detail page & API MUST receive 404 with zero leak!
	guestPrivEvResp, guestPrivEvHTML := h.GetHTML(guest, "/events/2")
	if guestPrivEvResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected guest GET /events/2 404, got %d", guestPrivEvResp.StatusCode)
	}
	if strings.Contains(guestPrivEvHTML, "绝密半导体并购内幕") || strings.Contains(guestPrivEvHTML, "私密内参渠道") {
		t.Fatalf("PRIVACY LEAK on guest 404 /events/2")
	}
	guestPrivAPIResp, _ := h.DoJSON(guest, http.MethodGet, "/api/events/2", nil)
	if guestPrivAPIResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected guest GET /api/events/2 404, got %d", guestPrivAPIResp.StatusCode)
	}

	// Owner CAN view purely private Event #2 detail page.
	ownerPrivEvResp, ownerPrivEvHTML := h.GetHTML(owner, "/events/2")
	if ownerPrivEvResp.StatusCode != http.StatusOK || !strings.Contains(ownerPrivEvHTML, "绝密半导体并购内幕") {
		t.Fatalf("owner GET /events/2 should return 200 with private event content, status=%d", ownerPrivEvResp.StatusCode)
	}

	// 4. Mixed Event #1 detail page:
	// - Guest sees ONLY public reports and public AI selections, ZERO private reports or 绝密情报 selection links!
	guestEv1DescResp, guestEv1DescHTML := h.GetHTML(guest, "/events/1")
	if guestEv1DescResp.StatusCode != http.StatusOK {
		t.Fatalf("guest GET /events/1 status=%d", guestEv1DescResp.StatusCode)
	}
	for _, want := range []string{"新一代量子芯片架构发布", "最新在前", "最早在前", "【公开首发】新一代量子芯片架构正式发布", "【公开跟进】量子芯片商业验证集群正式上线", "公开芯片发布：量子芯片纠错突破", "跨界后续进展：量子芯片验证集群上线"} {
		if !strings.Contains(guestEv1DescHTML, want) {
			t.Fatalf("guest GET /events/1 missing %q", want)
		}
	}
	for _, forbid := range []string{"私密内参渠道", "私密渠道补充", "机密代工厂细节XYZ", "绝密情报", "secret-intel", "【绝密情报精选】"} {
		if strings.Contains(guestEv1DescHTML, forbid) {
			t.Fatalf("PRIVACY LEAK on guest GET /events/1: found forbidden %q", forbid)
		}
	}

	// Verify default order=desc (最新在前): newer progression appears BEFORE initial report in timeline!
	idxNewerDesc := strings.Index(guestEv1DescHTML, "跨界后续进展：量子芯片验证集群上线")
	idxOlderDesc := strings.Index(guestEv1DescHTML, "公开芯片发布：量子芯片纠错突破")
	if idxNewerDesc < 0 || idxOlderDesc < 0 || idxNewerDesc >= idxOlderDesc {
		t.Fatalf("expected default order=desc (最新在前) to render newer report before older report: newer=%d older=%d", idxNewerDesc, idxOlderDesc)
	}

	// Verify order=asc (最早在前): older initial report appears BEFORE newer progression!
	guestEv1AscResp, guestEv1AscHTML := h.GetHTML(guest, "/events/1?order=asc")
	if guestEv1AscResp.StatusCode != http.StatusOK {
		t.Fatalf("guest GET /events/1?order=asc status=%d", guestEv1AscResp.StatusCode)
	}
	idxNewerAsc := strings.Index(guestEv1AscHTML, "跨界后续进展：量子芯片验证集群上线")
	idxOlderAsc := strings.Index(guestEv1AscHTML, "公开芯片发布：量子芯片纠错突破")
	if idxNewerAsc < 0 || idxOlderAsc < 0 || idxOlderAsc >= idxNewerAsc {
		t.Fatalf("expected order=asc (最早在前) to render older report before newer report: older=%d newer=%d", idxOlderAsc, idxNewerAsc)
	}

	// Owner viewing Event #1 sees ALL 3 reports AND BOTH AI and 绝密情报 selections.
	ownerEv1Resp, ownerEv1HTML := h.GetHTML(owner, "/events/1")
	if ownerEv1Resp.StatusCode != http.StatusOK {
		t.Fatalf("owner GET /events/1 status=%d", ownerEv1Resp.StatusCode)
	}
	for _, want := range []string{"私密内参渠道", "私密渠道补充：新一代量子芯片架构机密代工厂细节XYZ", "绝密情报", "【绝密情报精选】量子芯片背后保密供应链名单"} {
		if !strings.Contains(ownerEv1HTML, want) {
			t.Fatalf("owner GET /events/1 missing %q", want)
		}
	}
}

func TestEventGroupingBudgetTripAndPrivateSeedSanitization(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 20, 9, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	pubAI := mustCreateInterest(t, h, owner, map[string]any{
		"name": "AI", "slug": "ai", "visibility": "public", "selection_mode": "per_item",
		"threshold_tier1": 90, "threshold_tier2": 90, "threshold_tier3": 90,
	})
	privSec := mustCreateInterest(t, h, owner, map[string]any{
		"name": "内部情报", "slug": "internal-intel", "visibility": "private", "selection_mode": "per_item",
		"threshold_tier1": 90, "threshold_tier2": 90, "threshold_tier3": 90,
	})

	var (
		embedCalls        atomic.Int32
		paidEventGrpCalls atomic.Int32
		failEventGrpOnce  atomic.Bool
	)
	embedEndpoint := h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		embedCalls.Add(1)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse([]float32{1.0, 0.0}))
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
		var userMsg string
		for _, m := range req.Messages {
			if m.Role == "user" {
				userMsg += m.Content + "\n"
			}
		}

		var content string
		var inTok, outTok int
		switch req.Model {
		case "mock-prescreen-model":
			if strings.Contains(userMsg, "私密首发种子") || strings.Contains(userMsg, "私密延迟报道") {
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"私密"}]}`, privSec)
			} else {
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"公开"}]}`, pubAI)
			}
			inTok, outTok = 100, 50
		case "mock-score-model":
			content = `{"score":50,"reason":"低于门槛"}`
			inTok, outTok = 100, 50
		case "mock-eg":
			if failEventGrpOnce.CompareAndSwap(true, false) {
				http.Error(w, "transient group outage", http.StatusServiceUnavailable)
				return
			}
			paidEventGrpCalls.Add(1)
			if strings.Contains(userMsg, "私密首发种子") {
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"绝密渠道专属标题SECRET99","event_summary":"绝密渠道专属摘要SECRET99","reason":"私密首发"}`
			} else {
				content = `{"relation":"SAME_OCCURRENCE","target_event_id":1,"event_title":"公开跟进标题","event_summary":"公开跟进摘要","reason":"同事件"}`
			}
			// 1000 in @ $50/1M ($0.05) + 500 out @ $100/1M ($0.05) = $0.10 per event_group call.
			inTok, outTok = 1000, 500
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, inTok, outTok))
	})

	// Configure prescreen/score/write at $0 so only event_group drives budget cap deterministically.
	configureAllModelSteps(t, h, owner, llmBase, 0.0, 0.0)
	h.DoJSON(owner, http.MethodPut, "/admin/api/models/embedding", map[string]any{
		"base_url": llmBase, "model": "BAAI/bge-m3", "enabled": true,
	})
	h.DoJSON(owner, http.MethodPut, "/admin/api/models/event_group", map[string]any{
		"base_url": llmBase, "model": "mock-eg", "api_key": "sk-eg",
		"input_price_per_1m": 50.0, "output_price_per_1m": 100.0, "enabled": true,
	})
	// Cap budget at $0.30 -> allows 3 paid event_group calls.
	h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{"monthly_limit_usd": 0.30})

	mustCreateSource(t, h, owner, map[string]any{
		"name": "私密首发源", "kind": "push", "tier": 1, "push_token": "tok-pseed", "interest_ids": []int64{privSec},
	})
	mustCreateSource(t, h, owner, map[string]any{
		"name": "公开后续源", "kind": "push", "tier": 1, "push_token": "tok-pub2", "interest_ids": []int64{pubAI},
	})

	pushOnly := func(tok, title, link string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(fmt.Sprintf(
			`{"materials":[{"title":%q,"url":%q,"body":"共享事件正文内容。"}]}`, title, link,
		)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := guest.Do(req)
		if err != nil {
			t.Fatalf("push %s: %v", title, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("push %s status=%d", title, resp.StatusCode)
		}
	}

	// 1. Private source seeds Event #1 with secret title "绝密渠道专属标题SECRET99" (1st paid call = $0.10).
	//    Advance 15m between ingest and pipeline run to verify delayed snapshot does NOT cause false "上升" at +6h05m!
	pushOnly("tok-pseed", "私密首发种子：内部独家", "https://example.com/pseed-1")
	h.Clock.Advance(15 * time.Minute)
	r1, _ := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run 1 status=%d", r1.StatusCode)
	}

	// Verify decaying event with delayed snapshot (at T0+6h05m, before snapshot+6h) is NOT falsely badged "上升".
	h.Clock.Advance(5*time.Hour + 50*time.Minute) // now T0 + 6h05m; snapshot was at T0 + 15m
	_, ownerHot6hBody := h.DoJSON(owner, http.MethodGet, "/api/events/hot", nil)
	var ownerHot6h []domain.HotEvent
	_ = json.Unmarshal(ownerHot6hBody, &ownerHot6h)
	if len(ownerHot6h) != 1 || ownerHot6h[0].Trend == domain.HeatTrendRising {
		t.Fatalf("decaying event without 6h baseline snapshot must NOT be falsely badged 上升: %+v", ownerHot6h)
	}

	// 2. Public source joins Event #1 (2nd paid call = $0.20 total).
	pushOnly("tok-pub2", "公开后续标题：正式公告发布", "https://example.com/pub2-1")
	r2, _ := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run 2 status=%d", r2.StatusCode)
	}

	// Verify mixed Event #1 is visible to guest, WITHOUT leaking private seed title/summary "SECRET99" OR private source count!
	gResp, gHTML := h.GetHTML(guest, "/events/1")
	if gResp.StatusCode != http.StatusOK {
		t.Fatalf("guest GET /events/1 status=%d", gResp.StatusCode)
	}
	if !strings.Contains(gHTML, "公开后续标题：正式公告发布") {
		t.Fatalf("guest GET /events/1 should fall back to public material title")
	}
	if strings.Contains(gHTML, "SECRET99") || strings.Contains(gHTML, "私密首发种子") {
		t.Fatalf("PRIVACY LEAK: private seed title/summary leaked into guest GET /events/1")
	}
	_, gHome := h.GetHTML(guest, "/")
	if strings.Contains(gHome, "SECRET99") {
		t.Fatalf("PRIVACY LEAK: private seed title leaked into guest homepage hot events leaderboard")
	}

	// Guest UniqueSourceCount must count ONLY public sources (1), while owner sees both (2)!
	_, guestEvAPIBody := h.DoJSON(guest, http.MethodGet, "/api/events/1", nil)
	var guestDetail domain.EventDetail
	_ = json.Unmarshal(guestEvAPIBody, &guestDetail)
	_, ownerEvAPIBody := h.DoJSON(owner, http.MethodGet, "/api/events/1", nil)
	var ownerDetail domain.EventDetail
	_ = json.Unmarshal(ownerEvAPIBody, &ownerDetail)
	if guestDetail.Event.UniqueSourceCount != 1 || ownerDetail.Event.UniqueSourceCount != 2 {
		t.Fatalf("private source count leaked to guest: guest=%d owner=%d",
			guestDetail.Event.UniqueSourceCount, ownerDetail.Event.UniqueSourceCount)
	}

	// 3. Advance +48h so the public report ages out (>48h), then add ONLY a private-only report (3rd paid call = $0.30 -> trips budget!).
	//    Owner sees Event #1 active on hot list; guest MUST NOT see it on hot list since zero public sources reported in last 48h!
	h.Clock.Advance(48 * time.Hour)
	pushOnly("tok-pseed", "私密延迟报道：48小时后仅私密信源更新", "https://example.com/pseed-late")
	r3, _ := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if r3.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run 3 status=%d", r3.StatusCode)
	}
	_, gHotLateBody := h.DoJSON(guest, http.MethodGet, "/api/events/hot", nil)
	var gHotLate []domain.HotEvent
	_ = json.Unmarshal(gHotLateBody, &gHotLate)
	if len(gHotLate) != 0 {
		t.Fatalf("mixed event with ONLY private activity in last 48h must NOT appear in guest hot events: %+v", gHotLate)
	}
	_, oHotLateBody := h.DoJSON(owner, http.MethodGet, "/api/events/hot", nil)
	var oHotLate []domain.HotEvent
	_ = json.Unmarshal(oHotLateBody, &oHotLate)
	if len(oHotLate) != 1 {
		t.Fatalf("owner should still see active mixed event on hot list, got %+v", oHotLate)
	}

	// 4. Budget is now tripped ($0.30 / $0.30): ingesting a 4th material still embeds (free!)
	//    while making ZERO additional paid event_group calls!
	embedBefore := embedCalls.Load()
	paidBefore := paidEventGrpCalls.Load()
	h.Clock.Advance(15 * time.Minute)
	pushOnly("tok-pub2", "熔断后第四篇资料：免费向量继续但停止付费归组", "https://example.com/pub2-tripped")

	r4, b4 := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if r4.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run 4 status=%d", r4.StatusCode)
	}
	var sum4 domain.PipelineRunSummary
	_ = json.Unmarshal(b4, &sum4)
	if !sum4.BudgetTripped {
		t.Fatalf("expected BudgetTripped=true, got %+v", sum4)
	}
	if embedCalls.Load() != embedBefore+1 {
		t.Fatalf("free embedding should still run during budget trip: before=%d after=%d", embedBefore, embedCalls.Load())
	}
	if paidEventGrpCalls.Load() != paidBefore {
		t.Fatalf("ZERO paid event_group calls allowed during budget trip: before=%d after=%d", paidBefore, paidEventGrpCalls.Load())
	}
}

func TestTransientEventGroupFailureDefersDedupSafely(t *testing.T) {
	h := testkit.NewHarness(t)
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	aiID := mustCreateInterest(t, h, owner, map[string]any{
		"name": "AI", "slug": "ai", "visibility": "public", "selection_mode": "per_item",
		"threshold_tier1": 60, "threshold_tier2": 65, "threshold_tier3": 76,
	})

	var (
		groupOutage    atomic.Bool
		dupScoreCalls  atomic.Int32
	)
	llmBase := h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var userMsg string
		for _, m := range req.Messages {
			if m.Role == "user" {
				userMsg += m.Content + "\n"
			}
		}

		var content string
		switch req.Model {
		case "mock-prescreen-model":
			content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"相关"}]}`, aiID)
		case "mock-eg":
			if groupOutage.Load() {
				http.Error(w, "event_group temporary outage", http.StatusServiceUnavailable)
				return
			}
			if strings.Contains(userMsg, "故障恢复首发") {
				content = `{"relation":"UNRELATED","target_event_id":0,"event_title":"星云编译器发布","event_summary":"发布新一代星云编译器。","reason":"新建"}`
			} else {
				content = `{"relation":"SAME_OCCURRENCE","target_event_id":1,"event_title":"星云编译器发布","event_summary":"同次报道。","reason":"重复报道"}`
			}
		case "mock-score-model":
			if strings.Contains(userMsg, "故障恢复重复") {
				dupScoreCalls.Add(1)
			}
			content = `{"score":88,"reason":"高质量"}`
		case "mock-write-model":
			content = `{"zh_title":"星云编译器正式发布","zh_summary":"答案前置：星云编译器将编译耗时减半。","selection_reason":"核心基建"}`
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(openAIChatResponse(content, 100, 50))
	})
	llmBase = strings.TrimSuffix(llmBase, "/chat/completions")

	configureAllModelSteps(t, h, owner, llmBase, 0.5, 1.0)
	h.DoJSON(owner, http.MethodPut, "/admin/api/models/event_group", map[string]any{
		"base_url": llmBase, "model": "mock-eg", "api_key": "sk-eg", "enabled": true,
	})

	mustCreateSource(t, h, owner, map[string]any{
		"name": "测试推送源", "kind": "push", "tier": 1, "push_token": "tok-eg-retry", "interest_ids": []int64{aiID},
	})

	push := func(title, link string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(fmt.Sprintf(
			`{"materials":[{"title":%q,"url":%q,"body":"星云编译器正式发布并将编译耗时减半。"}]}`, title, link,
		)))
		req.Header.Set("Authorization", "Bearer tok-eg-retry")
		req.Header.Set("Content-Type", "application/json")
		resp, err := guest.Do(req)
		if err != nil {
			t.Fatalf("push: %v", err)
		}
		resp.Body.Close()
	}

	// 1. First report succeeds and becomes 精选 for Event #1 in AI.
	push("故障恢复首发：星云编译器发布", "https://example.com/nebula-1")
	h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)

	// 2. Second report (SAME_OCCURRENCE) arrives while event_group is returning 503.
	//    Pipeline MUST defer scoring/writing (0 score calls) rather than bypassing dedup!
	groupOutage.Store(true)
	push("故障恢复重复：星云编译器同次报道", "https://example.com/nebula-2")
	h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if got := dupScoreCalls.Load(); got != 0 {
		t.Fatalf("transient event_group outage must defer scoring instead of bypassing dedup; got %d score calls", got)
	}

	// 3. event_group recovers -> next pass groups as SAME_OCCURRENCE and marks AI selection 'deduped' with 0 score calls!
	groupOutage.Store(false)
	h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if got := dupScoreCalls.Load(); got != 0 {
		t.Fatalf("recovered SAME_OCCURRENCE report must be deduped with 0 score calls, got %d", got)
	}

	_, diagBody := h.DoJSON(owner, http.MethodGet, "/admin/api/diagnostics", nil)
	var diags []domain.MaterialDiagnostic
	_ = json.Unmarshal(diagBody, &diags)
	foundDeduped := false
	for _, d := range diags {
		if d.Material.Title == "故障恢复重复：星云编译器同次报道" {
			for _, sel := range d.Selections {
				if sel.Status == domain.SelectionStatusDeduped && !sel.Selected {
					foundDeduped = true
				}
			}
		}
	}
	if !foundDeduped {
		t.Fatalf("expected second report to be cleanly marked deduped after event_group recovery")
	}
}






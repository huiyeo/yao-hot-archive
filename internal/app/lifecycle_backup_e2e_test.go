package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/backup"
	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/testkit"
)

func TestLifecycle_ExpiredMaterials72hAndBudgetRecovery(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 27, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	// Create a public per_item interest.
	intResp, intBody := h.DoJSON(owner, http.MethodPost, "/admin/api/interests", map[string]any{
		"name":             "AI 观察",
		"slug":             "ai-watch",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": "关注重要 AI 技术突破",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  70,
		"enabled":          true,
	})
	if intResp.StatusCode != http.StatusCreated {
		t.Fatalf("create interest: %d %s", intResp.StatusCode, string(intBody))
	}
	var interest domain.Interest
	if err := json.Unmarshal(intBody, &interest); err != nil {
		t.Fatalf("unmarshal interest: %v", err)
	}

	// Track every prompt body seen by the mock LLM to verify expired materials never invoke paid models.
	var (
		llmMu      sync.Mutex
		seenBodies []string
	)
	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		llmMu.Lock()
		seenBodies = append(seenBodies, bodyStr)
		llmMu.Unlock()

		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &req)

		var content string
		switch req.Model {
		case "mock-prescreen":
			content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"relevant"}]}`, interest.ID)
		case "mock-score":
			content = `{"score":85,"reason":"high impact"}`
		case "mock-write":
			content = `{"zh_title":"新月重要进展","zh_summary":"这是新月新鲜资料的中文摘要。","selection_reason":"具备行业影响"}`
		default:
			content = `{}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":1000,"completion_tokens":200}}`, content)
	})

	// Configure models with pricing that will trip a $0.05 monthly budget after M0 finishes.
	for _, st := range []struct {
		step  string
		model string
	}{
		{"prescreen", "mock-prescreen"},
		{"score", "mock-score"},
		{"write", "mock-write"},
	} {
		resp, body := h.DoJSON(owner, http.MethodPut, "/admin/api/models/"+st.step, map[string]any{
			"base_url":            h.ExternalMock.URL + "/v1",
			"model":               st.model,
			"api_key":             "sk-test",
			"input_price_per_1m":  20.0,
			"output_price_per_1m": 20.0,
			"enabled":             true,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("configure model %s: %d %s", st.step, resp.StatusCode, string(body))
		}
	}
	bResp, bBody := h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{
		"monthly_limit_usd": 0.05,
	})
	if bResp.StatusCode != http.StatusOK {
		t.Fatalf("update budget: %d %s", bResp.StatusCode, string(bBody))
	}

	// Create a push source so we can inject materials deterministically at exact timestamps.
	srcResp, srcBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", map[string]any{
		"name":         "AI 推送源",
		"kind":         "push",
		"tier":         1,
		"enabled":      true,
		"interest_ids": []int64{interest.ID},
	})
	if srcResp.StatusCode != http.StatusCreated {
		t.Fatalf("create source: %d %s", srcResp.StatusCode, string(srcBody))
	}
	var src domain.Source
	if err := json.Unmarshal(srcBody, &src); err != nil {
		t.Fatalf("unmarshal source: %v", err)
	}

	pushMaterial := func(title, url, body string) {
		t.Helper()
		reqBody, _ := json.Marshal(map[string]any{
			"materials": []map[string]any{{
				"title":        title,
				"url":          url,
				"body":         body,
				"published_at": h.Clock.Now().Format(time.RFC3339),
			}},
		})
		req, _ := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(string(reqBody)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Push-Token", src.PushToken)
		resp, err := guest.Do(req)
		if err != nil {
			t.Fatalf("push material %q: %v", title, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("push material %q: %d %s", title, resp.StatusCode, string(raw))
		}
	}

	// 1. Push M0 on 2026-12-27 and run pipeline until budget trips.
	pushMaterial("December Seed Material", "https://example.com/dec-seed", "Initial December body to trip budget.")
	runResp, runBody := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if runResp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run 1: %d %s", runResp.StatusCode, string(runBody))
	}
	// Verify budget is now tripped in 2026-12.
	bsResp, bsBody := h.DoJSON(owner, http.MethodGet, "/admin/api/budget", nil)
	if bsResp.StatusCode != http.StatusOK {
		t.Fatalf("get budget: %d", bsResp.StatusCode)
	}
	var bs domain.BudgetStatus
	_ = json.Unmarshal(bsBody, &bs)
	if !bs.Tripped {
		t.Fatalf("expected budget tripped in 2026-12, got %+v", bs)
	}

	// 2. While budget is tripped on 2026-12-27 10:00, push M_stale.
	pushMaterial("Stale Budget Material Title", "https://example.com/stale-budget", "This stale material should expire after 72h.")

	// 3. Advance clock into next Asia/Shanghai month (>72h later: 2027-01-01 08:00), so budget resets.
	h.Clock.Set(time.Date(2027, 1, 1, 8, 0, 0, 0, clock.ShanghaiLocation))
	// Raise budget limit so M_fresh can complete all steps cleanly.
	h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{"monthly_limit_usd": 10.0})

	// Push M_fresh at 2027-01-01 08:00 (<= 72h).
	pushMaterial("Fresh January Material Title", "https://example.com/fresh-jan", "Fresh January breakthrough content.")

	// Clear seen LLM prompts before running pipeline after budget recovery.
	llmMu.Lock()
	seenBodies = nil
	llmMu.Unlock()

	run2Resp, run2Body := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
	if run2Resp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run 2: %d %s", run2Resp.StatusCode, string(run2Body))
	}

	// Assert: M_stale NEVER triggered any paid LLM call, while M_fresh DID.
	llmMu.Lock()
	captured := append([]string(nil), seenBodies...)
	llmMu.Unlock()
	if len(captured) == 0 {
		t.Fatalf("expected LLM calls for Fresh January Material, got 0")
	}
	for _, body := range captured {
		if strings.Contains(body, "Stale Budget Material Title") {
			t.Fatalf("expired material must NEVER trigger paid LLM call, but found in prompt: %s", body)
		}
	}

	// Assert: M_stale is still visible by its original title on /materials with 过期资料 badge.
	matResp, matHTML := h.GetHTML(guest, "/materials")
	if matResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /materials: %d", matResp.StatusCode)
	}
	if !strings.Contains(matHTML, "Stale Budget Material Title") {
		t.Fatalf("expected expired material original title on /materials, got:\n%s", matHTML)
	}
	if !strings.Contains(matHTML, "过期资料") {
		t.Fatalf("expected 过期资料 badge on /materials for expired material")
	}

	// Assert: Interest page and daily digest contain M_fresh ("新月重要进展") and NOT M_stale.
	_, intHTML := h.GetHTML(guest, "/interests/ai-watch")
	if !strings.Contains(intHTML, "新月重要进展") {
		t.Fatalf("expected fresh material selected on interest page")
	}
	if strings.Contains(intHTML, "Stale Budget Material Title") {
		t.Fatalf("expired material must not appear on interest selection page")
	}

	// 4. Test manual expiry trigger via POST /admin/api/jobs/expiry/run on another >72h unprocessed material.
	// Disable prescreen model temporarily so the pushed material stays unprocessed.
	h.DoJSON(owner, http.MethodPut, "/admin/api/models/prescreen", map[string]any{
		"base_url": h.ExternalMock.URL + "/v1",
		"model":    "mock-prescreen",
		"enabled":  false,
	})
	pushMaterial("Manual Expiry Candidate", "https://example.com/manual-expiry", "Unprocessed for 73 hours.")
	h.Clock.Advance(73 * time.Hour)
	owner = h.LoginAsOwner()

	expResp, expBody := h.DoJSON(owner, http.MethodPost, "/admin/api/jobs/expiry/run", nil)
	if expResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 POST /admin/api/jobs/expiry/run, got %d: %s", expResp.StatusCode, string(expBody))
	}
	var expResult struct {
		ExpiredCount int `json:"expired_count"`
	}
	if err := json.Unmarshal(expBody, &expResult); err != nil {
		t.Fatalf("unmarshal expiry result: %v", err)
	}
	if expResult.ExpiredCount != 1 {
		t.Fatalf("expected expired_count=1, got %d (%s)", expResult.ExpiredCount, string(expBody))
	}
}

func TestLifecycle_BodyCleanup30DaysPreservesSelectedAndHotEvents(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 2, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	// 1. Create one per_item interest and one heat_driven interest (min 2 sources).
	_, perItemBody := h.DoJSON(owner, http.MethodPost, "/admin/api/interests", map[string]any{
		"name":             "AI 精选",
		"slug":             "ai-cleanup",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": "关注核心 AI 突破",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  70,
		"enabled":          true,
	})
	var perItemInt domain.Interest
	_ = json.Unmarshal(perItemBody, &perItemInt)

	_, heatBody := h.DoJSON(owner, http.MethodPost, "/admin/api/interests", map[string]any{
		"name":             "国际热点",
		"slug":             "world-cleanup",
		"visibility":       "public",
		"selection_mode":   "heat_driven",
		"selection_prompt": "重大国际新闻",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  70,
		"heat_min_sources": 2,
		"enabled":          true,
	})
	var heatInt domain.Interest
	_ = json.Unmarshal(heatBody, &heatInt)

	// 2. Mock OpenAI-compatible chat + embeddings endpoints.
	h.HandleExternal("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		text := string(raw)
		vec := "[0.1, 0.2, 0.3, 0.9]"
		if strings.Contains(text, "Hot Quake") {
			vec = "[0.95, 0.05, 0.0, 0.0]"
		} else if strings.Contains(text, "Unselected Noise") {
			vec = "[0.0, 0.95, 0.05, 0.0]"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[{"embedding":%s,"index":0}]}`, vec)
	})
	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &req)

		var content string
		switch req.Model {
		case "mock-prescreen":
			if strings.Contains(bodyStr, "Unselected Noise Title") {
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"BLOCK","reason":"noise"}]}`, perItemInt.ID)
			} else {
				content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"relevant"}]}`, perItemInt.ID)
			}
		case "mock-score":
			if strings.Contains(bodyStr, "Hot Quake") {
				// Intentionally below threshold so M_hot is NOT selected, only in a qualified_hot event!
				content = `{"score":40,"reason":"not selected but hot event"}`
			} else {
				content = `{"score":88,"reason":"excellent"}`
			}
		case "mock-write":
			content = `{"zh_title":"精选保留中文标题","zh_summary":"这是精选保留摘要。","selection_reason":"高价值"}`
		case "mock-event-group":
			content = `{"relation":"INITIAL","event_id":0,"reason":"new event"}`
		case "mock-event-review":
			content = `{"decisions":[]}`
		default:
			content = `{}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":100,"completion_tokens":50}}`, content)
	})

	for _, st := range []struct {
		step  string
		model string
	}{
		{"prescreen", "mock-prescreen"},
		{"score", "mock-score"},
		{"write", "mock-write"},
		{"embedding", "mock-embed"},
		{"event_group", "mock-event-group"},
		{"event_review", "mock-event-review"},
	} {
		resp, body := h.DoJSON(owner, http.MethodPut, "/admin/api/models/"+st.step, map[string]any{
			"base_url": h.ExternalMock.URL + "/v1",
			"model":    st.model,
			"api_key":  "sk-test",
			"enabled":  true,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("configure model %s: %d %s", st.step, resp.StatusCode, string(body))
		}
	}

	// 3. Create push sources: 1 for per_item, 2 distinct sources for heat_driven.
	createPushSrc := func(name string, interestID int64) domain.Source {
		t.Helper()
		resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", map[string]any{
			"name":         name,
			"kind":         "push",
			"tier":         1,
			"enabled":      true,
			"interest_ids": []int64{interestID},
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create source %s: %d %s", name, resp.StatusCode, string(body))
		}
		var s domain.Source
		_ = json.Unmarshal(body, &s)
		return s
	}
	srcPerItem := createPushSrc("AI 推送源", perItemInt.ID)
	srcHeatA := createPushSrc("国际新闻源 A", heatInt.ID)
	srcHeatB := createPushSrc("国际新闻源 B", heatInt.ID)

	pushTo := func(src domain.Source, title, url, body string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"materials": []map[string]any{{
				"title":        title,
				"url":          url,
				"body":         body,
				"published_at": h.Clock.Now().Format(time.RFC3339),
			}},
		})
		req, _ := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Push-Token", src.PushToken)
		resp, err := guest.Do(req)
		if err != nil {
			t.Fatalf("push %q: %v", title, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("push %q: %d %s", title, resp.StatusCode, string(b))
		}
	}

	// Push 4 materials:
	pushTo(srcPerItem, "Unselected Noise Title", "https://example.com/unselected-noise", "Body with UNSELECTED_BODY_SECRET_TOKEN inside.")
	pushTo(srcPerItem, "Selected Keep Title", "https://example.com/selected-keep", "Body with SELECTED_BODY_KEEP_TOKEN inside.")
	pushTo(srcHeatA, "Hot Quake Report A", "https://example.com/hot-quake-a", "Major earthquake HOT_EVENT_BODY_KEEP_TOKEN report from A.")
	pushTo(srcHeatB, "Hot Quake Report B", "https://example.com/hot-quake-b", "Major earthquake HOT_EVENT_BODY_KEEP_TOKEN report from B.")

	// Run pipeline and recompute embeddings so every material has an embedding vector.
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run: %d %s", resp.StatusCode, string(body))
	}
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/embeddings/recompute", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("embeddings recompute: %d %s", resp.StatusCode, string(body))
	}

	searchIDs := func(q string) []int64 {
		t.Helper()
		resp, html := h.GetHTML(guest, "/search?q="+q)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /search?q=%s: %d", q, resp.StatusCode)
		}
		var ids []int64
		seen := map[int64]bool{}
		rest := html
		for {
			idx := strings.Index(rest, `href="/materials/`)
			if idx < 0 {
				break
			}
			rest = rest[idx+len(`href="/materials/`):]
			end := strings.IndexByte(rest, '"')
			if end <= 0 {
				continue
			}
			var id int64
			if _, err := fmt.Sscanf(rest[:end], "%d", &id); err == nil && id > 0 && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		return ids
	}

	// Before 30 days: all unique body tokens are searchable via FTS5.
	unselectedHits := searchIDs("UNSELECTED_BODY_SECRET_TOKEN")
	if len(unselectedHits) != 1 {
		t.Fatalf("expected 1 FTS hit for UNSELECTED_BODY_SECRET_TOKEN before cleanup, got %v", unselectedHits)
	}
	unselectedID := unselectedHits[0]
	selectedHits := searchIDs("SELECTED_BODY_KEEP_TOKEN")
	if len(selectedHits) != 1 {
		t.Fatalf("expected 1 FTS hit for SELECTED_BODY_KEEP_TOKEN before cleanup, got %v", selectedHits)
	}
	selectedID := selectedHits[0]
	hotHits := searchIDs("HOT_EVENT_BODY_KEEP_TOKEN")
	if len(hotHits) < 2 {
		t.Fatalf("expected >=2 FTS hits for HOT_EVENT_BODY_KEEP_TOKEN before cleanup, got %v", hotHits)
	}

	// 4. Advance clock 30 days + 1 hour and run 30-day body cleanup.
	h.Clock.Advance(30*24*time.Hour + time.Hour)
	owner = h.LoginAsOwner()

	cleanResp, cleanBody := h.DoJSON(owner, http.MethodPost, "/admin/api/jobs/body-cleanup/run", nil)
	if cleanResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 POST /admin/api/jobs/body-cleanup/run, got %d: %s", cleanResp.StatusCode, string(cleanBody))
	}
	var cleanRes domain.BodyCleanupRunResult
	if err := json.Unmarshal(cleanBody, &cleanRes); err != nil {
		t.Fatalf("unmarshal body cleanup result: %v", err)
	}
	if cleanRes.CleanedCount != 1 {
		t.Fatalf("expected cleaned_count=1 (only unselected non-hot material), got %d (%s)", cleanRes.CleanedCount, string(cleanBody))
	}

	// 5. Verify unselected material: body cleared, FTS5 no longer matches body, title/URL/vector preserved.
	if hits := searchIDs("UNSELECTED_BODY_SECRET_TOKEN"); len(hits) != 0 {
		t.Fatalf("expected 0 FTS hits for cleaned body token, got %v", hits)
	}
	if hits := searchIDs("Unselected"); len(hits) != 1 || hits[0] != unselectedID {
		t.Fatalf("expected title still searchable in FTS5 after body cleanup, got %v", hits)
	}
	detResp, detHTML := h.GetHTML(guest, fmt.Sprintf("/materials/%d", unselectedID))
	if detResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /materials/%d: %d", unselectedID, detResp.StatusCode)
	}
	if strings.Contains(detHTML, "UNSELECTED_BODY_SECRET_TOKEN") || strings.Contains(detHTML, "资料原文正文") {
		t.Fatalf("expected cleaned material body to be empty on /materials/%d", unselectedID)
	}
	if !strings.Contains(detHTML, "Unselected Noise Title") || !strings.Contains(detHTML, "https://example.com/unselected-noise") {
		t.Fatalf("expected title & url preserved on /materials/%d", unselectedID)
	}
	_, listHTML := h.GetHTML(guest, "/materials")
	if !strings.Contains(listHTML, "正文已清理") {
		t.Fatalf("expected 正文已清理 badge on /materials after body cleanup")
	}

	// Verify embedding vector is still intact via diagnostics API.
	diagResp, diagBody := h.DoJSON(owner, http.MethodGet, fmt.Sprintf("/admin/api/diagnostics/%d", unselectedID), nil)
	if diagResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/api/diagnostics/%d: %d %s", unselectedID, diagResp.StatusCode, string(diagBody))
	}
	var diag domain.MaterialDiagnostic
	_ = json.Unmarshal(diagBody, &diag)
	if diag.Embedding == nil || diag.Embedding.Dims != 4 {
		t.Fatalf("expected embedding vector preserved after body cleanup, got %+v", diag.Embedding)
	}

	// 6. Verify selected material and qualified-hot event materials retained their full bodies!
	if hits := searchIDs("SELECTED_BODY_KEEP_TOKEN"); len(hits) != 1 || hits[0] != selectedID {
		t.Fatalf("expected selected material body still searchable in FTS5, got %v", hits)
	}
	if hits := searchIDs("HOT_EVENT_BODY_KEEP_TOKEN"); len(hits) < 2 {
		t.Fatalf("expected qualified-hot event material bodies still searchable in FTS5, got %v", hits)
	}
}

func TestLifecycle_R2DailyBackupUploadVerifyAnd30DayRetention(t *testing.T) {
	h := testkit.NewHarness(t, testkit.WithR2Config(backup.R2Config{
		Bucket:          "yao-hot-backups",
		AccessKeyID:     "AKIA_TEST_KEY",
		SecretAccessKey: "SECRET_TEST_KEY_123456",
		Region:          "auto",
		KeyPrefix:       "backups/",
		RetentionDays:   30,
	}))
	now := time.Date(2026, 12, 15, 3, 30, 0, 0, clock.ShanghaiLocation)
	h.Clock.Set(now)
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	// Seed data into the live SQLite DB so the restored backup can be verified for real rows.
	_, intBody := h.DoJSON(owner, http.MethodPost, "/admin/api/interests", map[string]any{
		"name":             "备份验证领域",
		"slug":             "backup-check",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": "验证备份数据完整性",
		"enabled":          true,
	})
	var interest domain.Interest
	_ = json.Unmarshal(intBody, &interest)
	_, srcBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", map[string]any{
		"name":         "备份验证信源",
		"kind":         "push",
		"tier":         1,
		"enabled":      true,
		"interest_ids": []int64{interest.ID},
	})
	var src domain.Source
	_ = json.Unmarshal(srcBody, &src)
	pushRaw, _ := json.Marshal(map[string]any{
		"materials": []map[string]any{{
			"title":        "Backup Integrity Material",
			"url":          "https://example.com/backup-integrity",
			"body":         "Body that must survive SQLite online backup and gzip restore.",
			"published_at": now.Format(time.RFC3339),
		}},
	})
	pushReq, _ := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(string(pushRaw)))
	pushReq.Header.Set("Content-Type", "application/json")
	pushReq.Header.Set("X-Push-Token", src.PushToken)
	pushResp, err := guest.Do(pushReq)
	if err != nil || pushResp.StatusCode != http.StatusOK {
		t.Fatalf("push backup material failed: err=%v resp=%v", err, pushResp)
	}
	pushResp.Body.Close()

	// Mock S3/R2 bucket with one 35-day-old snapshot (must be deleted) and one 10-day-old snapshot (must be kept).
	type mockObj struct {
		data         []byte
		lastModified time.Time
	}
	var (
		s3Mu        sync.Mutex
		objects     = map[string]mockObj{
			"backups/yao-hot-20261110-030000.db.gz": {data: []byte("old-35d"), lastModified: now.Add(-35 * 24 * time.Hour).UTC()},
			"backups/yao-hot-20261205-030000.db.gz": {data: []byte("keep-10d"), lastModified: now.Add(-10 * 24 * time.Hour).UTC()},
		}
		deletedKeys []string
		authHeaders []string
	)

	h.HandleExternalPrefix("/r2/yao-hot-backups", func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIA_TEST_KEY/") {
			http.Error(w, "missing or invalid AWS SigV4 Authorization header", http.StatusForbidden)
			return
		}
		s3Mu.Lock()
		authHeaders = append(authHeaders, auth)
		s3Mu.Unlock()

		key := strings.TrimPrefix(r.URL.Path, "/r2/yao-hot-backups")
		key = strings.TrimPrefix(key, "/")

		switch r.Method {
		case http.MethodPut:
			payload, _ := io.ReadAll(r.Body)
			s3Mu.Lock()
			objects[key] = mockObj{data: payload, lastModified: now.UTC()}
			s3Mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			prefix := r.URL.Query().Get("prefix")
			s3Mu.Lock()
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>yao-hot-backups</Name>`)
			for k, obj := range objects {
				if strings.HasPrefix(k, prefix) {
					fmt.Fprintf(&b, "<Contents><Key>%s</Key><LastModified>%s</LastModified><Size>%d</Size></Contents>",
						k, obj.lastModified.Format(time.RFC3339), len(obj.data))
				}
			}
			b.WriteString(`</ListBucketResult>`)
			s3Mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, b.String())
		case http.MethodDelete:
			s3Mu.Lock()
			delete(objects, key)
			deletedKeys = append(deletedKeys, key)
			s3Mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unsupported method", http.StatusMethodNotAllowed)
		}
	})

	// Trigger R2 backup via owner API.
	bResp, bBody := h.DoJSON(owner, http.MethodPost, "/admin/api/jobs/r2-backup/run", nil)
	if bResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 POST /admin/api/jobs/r2-backup/run, got %d: %s", bResp.StatusCode, string(bBody))
	}
	var res domain.BackupRunResult
	if err := json.Unmarshal(bBody, &res); err != nil {
		t.Fatalf("unmarshal backup result: %v", err)
	}
	if !res.Verified || res.SizeBytes <= 0 || !strings.HasPrefix(res.ObjectKey, "backups/yao-hot-") || !strings.HasSuffix(res.ObjectKey, ".db.gz") {
		t.Fatalf("unexpected backup result: %+v", res)
	}
	if len(res.DeletedKeys) != 1 || res.DeletedKeys[0] != "backups/yao-hot-20261110-030000.db.gz" {
		t.Fatalf("expected 35-day-old backup deleted, got deleted_keys=%v", res.DeletedKeys)
	}

	// Verify uploaded gzipped SQLite snapshot can be restored and read cleanly.
	s3Mu.Lock()
	uploaded, exists := objects[res.ObjectKey]
	_, oldStillExists := objects["backups/yao-hot-20261110-030000.db.gz"]
	_, recentStillExists := objects["backups/yao-hot-20261205-030000.db.gz"]
	sigCount := len(authHeaders)
	s3Mu.Unlock()

	if !exists || len(uploaded.data) == 0 {
		t.Fatalf("expected uploaded object %q in mock S3", res.ObjectKey)
	}
	if oldStillExists {
		t.Fatalf("expected 35-day-old backup object to be deleted from mock S3")
	}
	if !recentStillExists {
		t.Fatalf("expected 10-day-old backup object to remain in mock S3")
	}
	if sigCount < 3 {
		t.Fatalf("expected >=3 SigV4-signed S3 requests (PUT, LIST, DELETE), got %d", sigCount)
	}

	verifyRes, err := backup.VerifyGzipSQLiteBackup(context.Background(), bytes.NewReader(uploaded.data))
	if err != nil {
		t.Fatalf("VerifyGzipSQLiteBackup failed: %v", err)
	}
	if verifyRes.IntegrityCheck != "ok" || verifyRes.InterestCount < 1 || verifyRes.MaterialCount < 1 {
		t.Fatalf("unexpected restore verification result: %+v", verifyRes)
	}
}

func TestLifecycle_AdminJobsPageRunLogsAndScheduledCadence(t *testing.T) {
	h := testkit.NewHarness(t, testkit.WithR2Config(backup.R2Config{
		Bucket:          "yao-hot-jobs-bucket",
		AccessKeyID:     "AKIA_JOBS_KEY",
		SecretAccessKey: "SECRET_JOBS_KEY",
		Region:          "auto",
		KeyPrefix:       "backups/",
		RetentionDays:   30,
	}))
	h.Clock.Set(time.Date(2026, 12, 2, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	// 1. Visitor cannot access /admin/jobs or /admin/api/jobs/*.
	jobsGuestResp, _ := h.GetHTML(guest, "/admin/jobs")
	if jobsGuestResp.StatusCode != http.StatusSeeOther || jobsGuestResp.Header.Get("Location") != "/admin/login" {
		t.Fatalf("expected guest GET /admin/jobs redirect to /admin/login, got %d loc=%q", jobsGuestResp.StatusCode, jobsGuestResp.Header.Get("Location"))
	}
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/admin/api/jobs/runs"},
		{http.MethodPost, "/admin/api/jobs/expiry/run"},
		{http.MethodPost, "/admin/api/jobs/body-cleanup/run"},
		{http.MethodPost, "/admin/api/jobs/r2-backup/run"},
	} {
		resp, _ := h.DoJSON(guest, tc.method, tc.path, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected guest %s %s 401, got %d", tc.method, tc.path, resp.StatusCode)
		}
	}

	// 2. Seed an interest + RSS source so we can trigger ingest, pipeline, digest, expiry, body_cleanup, r2_backup.
	_, intBody := h.DoJSON(owner, http.MethodPost, "/admin/api/interests", map[string]any{
		"name":             "运维测试领域",
		"slug":             "ops-test",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": "运维测试",
		"enabled":          true,
	})
	var interest domain.Interest
	_ = json.Unmarshal(intBody, &interest)

	rssURL := h.HandleExternalXML("/ops.xml", `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>Ops Feed</title>
<item><title>Ops Test Item</title><link>https://example.com/ops-1</link><description>Ops item body.</description></item>
</channel></rss>`)

	_, srcBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", map[string]any{
		"name":         "运维 RSS 源",
		"kind":         "rss",
		"url":          rssURL,
		"tier":         1,
		"enabled":      true,
		"interest_ids": []int64{interest.ID},
	})
	var src domain.Source
	_ = json.Unmarshal(srcBody, &src)

	// Trigger ingest, pipeline, digest, expiry, body_cleanup.
	if resp, body := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", src.ID), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("collect source: %d %s", resp.StatusCode, string(body))
	}
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run: %d %s", resp.StatusCode, string(body))
	}
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", map[string]any{"date": "2026-12-02"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("digest generate: %d %s", resp.StatusCode, string(body))
	}
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/jobs/expiry/run", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("expiry run: %d %s", resp.StatusCode, string(body))
	}
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/jobs/body-cleanup/run", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("body cleanup run: %d %s", resp.StatusCode, string(body))
	}

	// Simulate an R2 failure first (500) to verify error summary is captured and displayed.
	var (
		r2Mu        sync.Mutex
		failR2      = true
		r2Uploaded  int
	)
	h.HandleExternalPrefix("/r2/yao-hot-jobs-bucket", func(w http.ResponseWriter, r *http.Request) {
		r2Mu.Lock()
		shouldFail := failR2
		r2Mu.Unlock()
		if shouldFail {
			http.Error(w, "simulated R2 outage 500", http.StatusInternalServerError)
			return
		}
		switch r.Method {
		case http.MethodPut:
			_, _ = io.ReadAll(r.Body)
			r2Mu.Lock()
			r2Uploaded++
			r2Mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>yao-hot-jobs-bucket</Name></ListBucketResult>`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})

	failResp, _ := h.DoJSON(owner, http.MethodPost, "/admin/api/jobs/r2-backup/run", nil)
	if failResp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 when R2 returns 500, got %d", failResp.StatusCode)
	}

	// 3. Verify GET /admin/api/jobs/runs returns all 6 job types plus the R2 error summary.
	runsResp, runsBody := h.DoJSON(owner, http.MethodGet, "/admin/api/jobs/runs?limit=50", nil)
	if runsResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 GET /admin/api/jobs/runs, got %d: %s", runsResp.StatusCode, string(runsBody))
	}
	var runsPayload struct {
		R2Configured bool               `json:"r2_configured"`
		Runs         []domain.JobRunLog `json:"runs"`
	}
	if err := json.Unmarshal(runsBody, &runsPayload); err != nil {
		t.Fatalf("unmarshal runs payload: %v", err)
	}
	if !runsPayload.R2Configured {
		t.Fatalf("expected r2_configured=true")
	}

	seenTypes := map[domain.JobType]bool{}
	foundR2Error := false
	for _, r := range runsPayload.Runs {
		seenTypes[r.JobType] = true
		if r.JobType == domain.JobTypeR2Backup && r.Status == domain.JobRunStatusFailed && strings.Contains(r.ErrorSummary, "simulated R2 outage 500") {
			foundR2Error = true
		}
	}
	for _, jt := range domain.AllJobTypes {
		if !seenTypes[jt] {
			t.Fatalf("expected job_type %q in /admin/api/jobs/runs, got types=%v", jt, seenTypes)
		}
	}
	if !foundR2Error {
		t.Fatalf("expected failed r2_backup run with error_summary containing 'simulated R2 outage 500', got %+v", runsPayload.Runs)
	}

	// 4. Verify /admin/jobs HTML page displays all 6 job labels, error summary, and manual trigger controls.
	pageResp, pageHTML := h.GetHTML(owner, "/admin/jobs")
	if pageResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 GET /admin/jobs, got %d", pageResp.StatusCode)
	}
	for _, mustContain := range []string{
		"运行记录",
		"信源采集", "模型处理", "每日日报", "过期标记", "正文清理", "R2 备份",
		"simulated R2 outage 500",
		"/admin/api/jobs/expiry/run",
		"/admin/api/jobs/body-cleanup/run",
		"/admin/api/jobs/r2-backup/run",
	} {
		if !strings.Contains(pageHTML, mustContain) {
			t.Fatalf("expected /admin/jobs HTML to contain %q", mustContain)
		}
	}

	// 5. Enable R2 mock and advance clock to next day 08:05 Asia/Shanghai, then start scheduler briefly
	//    and verify scheduled expiry, body_cleanup, r2_backup, and digest all execute automatically.
	r2Mu.Lock()
	failR2 = false
	r2Mu.Unlock()

	h.Clock.Set(time.Date(2026, 12, 3, 8, 5, 0, 0, clock.ShanghaiLocation))
	schedCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.App.StartScheduler(schedCtx, 25*time.Millisecond)

	// Wait until scheduled expiry, body_cleanup, r2_backup, and digest runs are all recorded.
	owner = h.LoginAsOwner()
	expectedSched := []domain.JobType{domain.JobTypeExpiry, domain.JobTypeBodyCleanup, domain.JobTypeR2Backup, domain.JobTypeDigest}
	deadline := time.Now().Add(3 * time.Second)
	var (
		schedOK    bool
		schedTypes map[domain.JobType]bool
		up         int
	)
	for time.Now().Before(deadline) {
		r2Mu.Lock()
		up = r2Uploaded
		r2Mu.Unlock()
		if up >= 1 {
			_, runs2Body := h.DoJSON(owner, http.MethodGet, "/admin/api/jobs/runs?limit=50", nil)
			var runs2 struct {
				Runs []domain.JobRunLog `json:"runs"`
			}
			_ = json.Unmarshal(runs2Body, &runs2)
			schedTypes = map[domain.JobType]bool{}
			for _, r := range runs2.Runs {
				if r.TriggerMode == domain.JobTriggerScheduled && r.Status == domain.JobRunStatusSuccess {
					schedTypes[r.JobType] = true
				}
			}
			allFound := true
			for _, jt := range expectedSched {
				if !schedTypes[jt] {
					allFound = false
					break
				}
			}
			if allFound {
				schedOK = true
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	cancel()
	if !schedOK {
		t.Fatalf("expected scheduled success runs for %v after scheduler tick, got %v (r2Uploaded=%d)", expectedSched, schedTypes, up)
	}
}

func TestLifecycle_PartiallyQueuedMaterialsExpireAfter72hBudgetRecovery(t *testing.T) {
	h := testkit.NewHarness(t)
	h.Clock.Set(time.Date(2026, 12, 27, 10, 0, 0, 0, clock.ShanghaiLocation))
	owner := h.LoginAsOwner()
	guest := h.NewClient()

	intResp, intBody := h.DoJSON(owner, http.MethodPost, "/admin/api/interests", map[string]any{
		"name":             "AI 深度",
		"slug":             "ai-partial-expiry",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": "关注核心 AI 工程进展",
		"threshold_tier1":  60,
		"threshold_tier2":  65,
		"threshold_tier3":  70,
		"enabled":          true,
	})
	if intResp.StatusCode != http.StatusCreated {
		t.Fatalf("create interest: %d %s", intResp.StatusCode, string(intBody))
	}
	var interest domain.Interest
	if err := json.Unmarshal(intBody, &interest); err != nil {
		t.Fatalf("unmarshal interest: %v", err)
	}

	var (
		llmMu      sync.Mutex
		seenBodies []string
	)
	h.HandleExternal("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		llmMu.Lock()
		seenBodies = append(seenBodies, bodyStr)
		llmMu.Unlock()

		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &req)

		var content string
		switch req.Model {
		case "mock-prescreen":
			content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"relevant"}]}`, interest.ID)
		case "mock-score":
			if strings.Contains(bodyStr, "Completed Rejected Material") {
				content = `{"score":30,"reason":"below threshold"}`
			} else {
				content = `{"score":88,"reason":"high impact"}`
			}
		case "mock-write":
			content = `{"zh_title":"已完成精选标题","zh_summary":"已完成精选摘要。","selection_reason":"具备高价值"}`
		default:
			content = `{}`
		}
		w.Header().Set("Content-Type", "application/json")
		// 1000 prompt + 200 completion tokens at $10/1M = $0.012 per call.
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":1000,"completion_tokens":200}}`, content)
	})

	for _, st := range []struct {
		step  string
		model string
	}{
		{"prescreen", "mock-prescreen"},
		{"score", "mock-score"},
		{"write", "mock-write"},
	} {
		resp, body := h.DoJSON(owner, http.MethodPut, "/admin/api/models/"+st.step, map[string]any{
			"base_url":            h.ExternalMock.URL + "/v1",
			"model":               st.model,
			"api_key":             "sk-test",
			"input_price_per_1m":  10.0,
			"output_price_per_1m": 10.0,
			"enabled":             true,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("configure model %s: %d %s", st.step, resp.StatusCode, string(body))
		}
	}

	srcResp, srcBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", map[string]any{
		"name":         "AI Partial Source",
		"kind":         "push",
		"tier":         1,
		"enabled":      true,
		"interest_ids": []int64{interest.ID},
	})
	if srcResp.StatusCode != http.StatusCreated {
		t.Fatalf("create source: %d %s", srcResp.StatusCode, string(srcBody))
	}
	var src domain.Source
	_ = json.Unmarshal(srcBody, &src)

	pushMat := func(title, url, body string) {
		t.Helper()
		reqBody, _ := json.Marshal(map[string]any{
			"materials": []map[string]any{{
				"title":        title,
				"url":          url,
				"body":         body,
				"published_at": h.Clock.Now().Format(time.RFC3339),
			}},
		})
		req, _ := http.NewRequest(http.MethodPost, h.Server.URL+"/api/push", strings.NewReader(string(reqBody)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Push-Token", src.PushToken)
		resp, err := guest.Do(req)
		if err != nil {
			t.Fatalf("push %q: %v", title, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("push %q: %d %s", title, resp.StatusCode, string(raw))
		}
	}

	// 1. First push a completed selected material and a completed rejected material with generous budget.
	h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{"monthly_limit_usd": 1.0})
	pushMat("Completed Selected Material", "https://example.com/completed-selected", "This material finishes selection and writing.")
	pushMat("Completed Rejected Material", "https://example.com/completed-rejected", "This material finishes scoring as rejected.")
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run completed: %d %s", resp.StatusCode, string(body))
	}

	// Query current spend so we can set exact tight budgets that trip mid-pipeline.
	getSpend := func() float64 {
		_, b := h.DoJSON(owner, http.MethodGet, "/admin/api/budget", nil)
		var bs domain.BudgetStatus
		_ = json.Unmarshal(b, &bs)
		return bs.SpentUSD
	}

	// 2. Push Partial Scored Material with budget for exactly 3 calls (1 prescreen + 2 blind scores = $0.036),
	//    so it reaches status='scored' and trips the monthly budget right before writing.
	spendBeforeScored := getSpend()
	h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{"monthly_limit_usd": spendBeforeScored + 0.036})
	pushMat("Partial Scored Material", "https://example.com/partial-scored", "Scored twice then budget tripped before write.")
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run scored: %d %s", resp.StatusCode, string(body))
	}
	var bs domain.BudgetStatus
	_, bsBody := h.DoJSON(owner, http.MethodGet, "/admin/api/budget", nil)
	_ = json.Unmarshal(bsBody, &bs)
	if !bs.Tripped {
		t.Fatalf("expected budget tripped after scoring Partial Scored Material, got %+v", bs)
	}

	// 3. Advance clock >72h into next Asia/Shanghai month (budget resets) and run pipeline.
	h.Clock.Set(time.Date(2027, 1, 1, 9, 0, 0, 0, clock.ShanghaiLocation))
	owner = h.LoginAsOwner()
	h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{"monthly_limit_usd": 10.0})

	llmMu.Lock()
	seenBodies = nil
	llmMu.Unlock()

	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run after Jan recovery: %d %s", resp.StatusCode, string(body))
	}
	llmMu.Lock()
	captured := append([]string(nil), seenBodies...)
	llmMu.Unlock()
	if len(captured) != 0 {
		t.Fatalf("expected 0 paid LLM calls on >72h scored material after monthly recovery, got %d: %v", len(captured), captured)
	}

	// 4. Push Partial Pending Material with budget for exactly 1 call (1 prescreen = $0.012),
	//    so it passes prescreen (status='pending') and trips the monthly budget before scoring.
	spendBeforePending := getSpend()
	h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{"monthly_limit_usd": spendBeforePending + 0.012})
	pushMat("Partial Pending Material", "https://example.com/partial-pending", "Prescreened PASS then budget tripped before score.")
	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run pending: %d %s", resp.StatusCode, string(body))
	}
	_, bsBody = h.DoJSON(owner, http.MethodGet, "/admin/api/budget", nil)
	_ = json.Unmarshal(bsBody, &bs)
	if !bs.Tripped {
		t.Fatalf("expected budget tripped after prescreening Partial Pending Material, got %+v", bs)
	}

	// 5. Advance clock >72h into next Asia/Shanghai month (Feb 2027) and run pipeline.
	h.Clock.Set(time.Date(2027, 2, 1, 9, 0, 0, 0, clock.ShanghaiLocation))
	owner = h.LoginAsOwner()
	h.DoJSON(owner, http.MethodPut, "/admin/api/budget", map[string]any{"monthly_limit_usd": 10.0})

	llmMu.Lock()
	seenBodies = nil
	llmMu.Unlock()

	if resp, body := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("pipeline run after Feb recovery: %d %s", resp.StatusCode, string(body))
	}
	llmMu.Lock()
	captured = append([]string(nil), seenBodies...)
	llmMu.Unlock()
	if len(captured) != 0 {
		t.Fatalf("expected 0 paid LLM calls on >72h pending material after monthly recovery, got %d: %v", len(captured), captured)
	}

	// Assert: Both partially-queued materials are marked expired on /materials, while completed selected/rejected are NOT expired.
	matResp, matHTML := h.GetHTML(guest, "/materials")
	if matResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /materials: %d", matResp.StatusCode)
	}
	cards := strings.Split(matHTML, `<article class="card"`)
	findCard := func(title string) string {
		for _, c := range cards[1:] {
			if strings.Contains(c, title) {
				return c
			}
		}
		t.Fatalf("expected material %q on /materials", title)
		return ""
	}
	if strings.Contains(findCard("Completed Selected Material"), "过期资料") {
		t.Fatalf("already selected material must never be marked expired")
	}
	if strings.Contains(findCard("Completed Rejected Material"), "过期资料") {
		t.Fatalf("already rejected material must never be marked expired")
	}
	if !strings.Contains(findCard("Partial Scored Material"), "过期资料") {
		t.Fatalf("expected >72h scored (unwritten) material to be marked expired on /materials")
	}
	if !strings.Contains(findCard("Partial Pending Material"), "过期资料") {
		t.Fatalf("expected >72h pending (prescreened-only) material to be marked expired on /materials")
	}
}


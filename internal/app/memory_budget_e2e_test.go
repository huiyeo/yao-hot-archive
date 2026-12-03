package app_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/testkit"
)

const (
	adr0003SteadyBudgetBytes uint64 = 400 * 1024 * 1024 // 400 MiB steady-state budget (ADR-0003)
	adr0003PeakBudgetBytes   uint64 = 700 * 1024 * 1024 // 700 MiB peak budget (ADR-0003)
)

type procMemorySnapshot struct {
	VmRSSBytes uint64
	VmHWMBytes uint64
	HasProc    bool
}

func readProcMemory() procMemorySnapshot {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return procMemorySnapshot{}
	}
	defer f.Close()

	var snap procMemorySnapshot
	snap.HasProc = true
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "VmRSS:"):
			snap.VmRSSBytes = parseProcKiB(line)
		case strings.HasPrefix(line, "VmHWM:"):
			snap.VmHWMBytes = parseProcKiB(line)
		}
	}
	return snap
}

func parseProcKiB(line string) uint64 {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	v, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return v * 1024
}

func bytesToMiB(b uint64) float64 {
	return float64(b) / (1024 * 1024)
}

func TestMemoryBudgetAndLoadAcceptance(t *testing.T) {
	// Start a full real app with the built-in four domains imported on first boot.
	h := testkit.NewHarness(t, testkit.WithDefaultSeed())
	owner := h.LoginAsOwner()

	baselineProc := readProcMemory()

	// 1. Inspect seeded domains and expose AI + 国际新闻 as public for realistic guest traffic.
	_, rawInterests := h.DoJSON(owner, http.MethodGet, "/admin/api/interests", nil)
	var interests []domain.Interest
	if err := json.Unmarshal(rawInterests, &interests); err != nil {
		t.Fatalf("unmarshal interests: %v", err)
	}
	bySlug := make(map[string]domain.Interest, len(interests))
	for _, it := range interests {
		bySlug[it.Slug] = it
	}
	for _, slug := range []string{"ai", "world"} {
		it := bySlug[slug]
		resp, body := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/interests/%d", it.ID), map[string]any{
			"name":             it.Name,
			"slug":             it.Slug,
			"visibility":       "public",
			"selection_mode":   it.SelectionMode,
			"selection_prompt": it.SelectionPrompt,
			"threshold_tier1":  it.ThresholdTier1,
			"threshold_tier2":  it.ThresholdTier2,
			"threshold_tier3":  it.ThresholdTier3,
			"heat_min_sources": it.HeatMinSources,
			"enabled":          true,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("make %s public failed: %d %s", slug, resp.StatusCode, string(body))
		}
	}

	// 2. Register fast local mock embedding (1024-dim like BAAI/bge-m3) and chat endpoints.
	const embedDims = 1024
	precomputedVectors := make([]string, 16)
	for bucket := 0; bucket < len(precomputedVectors); bucket++ {
		vec := make([]float64, embedDims)
		for i := 0; i < embedDims; i++ {
			vec[i] = math.Sin(float64(bucket*13+i)*0.07) * 0.1
		}
		// Concentrate energy in bucket-specific dims so cosine similarity clusters realistically.
		vec[bucket*4] = 1.0
		vec[bucket*4+1] = 0.8
		rawVec, _ := json.Marshal(vec)
		precomputedVectors[bucket] = fmt.Sprintf(`{"data":[{"index":0,"embedding":%s}]}`, string(rawVec))
	}

	var embedCalls atomic.Int64
	h.HandleExternal("/mock/embeddings", func(w http.ResponseWriter, r *http.Request) {
		n := embedCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, precomputedVectors[int(n)%len(precomputedVectors)])
	})

	h.HandleExternal("/mock/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		var content string
		switch {
		case strings.Contains(bodyStr, "逐关注领域预筛"):
			content = fmt.Sprintf(`{"results":[{"interest_id":%d,"verdict":"PASS","reason":"高价值模型与产业进展"},{"interest_id":%d,"verdict":"PASS","reason":"具备结构性财经影响"}]}`, bySlug["ai"].ID, bySlug["finance"].ID)
		case strings.Contains(bodyStr, "盲评以下资料"):
			content = `{"score":84,"reason":"具备一手数据与明确行业增量价值"}`
		case strings.Contains(bodyStr, "撰写中文标题"):
			content = `{"zh_title":"前沿推理模型与全球算力政策同步升级","zh_summary":"核心模型推理成本下降 40%，同步引发云厂商与监管机构新一轮资本开支调整。","selection_reason":"符合高价值一手发布与结构性变化标准"}`
		case strings.Contains(bodyStr, "事件成员复核"):
			content = `{"results":[]}`
		default:
			content = `{"relation":"UNRELATED","candidate_event_id":0,"reason":"独立新事件"}`
		}
		respPayload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"role": "assistant", "content": content}},
			},
			"usage": map[string]int{"prompt_tokens": 120, "completion_tokens": 60},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(respPayload)
	})

	// Configure embedding model first (free) so 14-day vector recall index can be populated.
	resp, body := h.DoJSON(owner, http.MethodPut, "/admin/api/models/embedding", map[string]any{
		"base_url":            h.ExternalMock.URL + "/mock",
		"model":               "BAAI/bge-m3",
		"api_key":             "mock-siliconflow-key",
		"input_price_per_1m":  0,
		"output_price_per_1m": 0,
		"enabled":             true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("configure embedding model failed: %d %s", resp.StatusCode, string(body))
	}

	// 3. Ingest production-scale corpus: 3,000 materials across the 4 domains
	//    (1,500 archived >14d + 1,500 recent within the 14-day vector recall window).
	type feedSpec struct {
		name        string
		path        string
		tier        domain.SourceTier
		interestIDs []int64
		count       int
	}
	olderFeeds := []feedSpec{
		{name: "LoadTest Archive AI", path: "/load/archive-ai.xml", tier: domain.SourceTierOfficial, interestIDs: []int64{bySlug["ai"].ID}, count: 500},
		{name: "LoadTest Archive Finance", path: "/load/archive-fin.xml", tier: domain.SourceTierOfficial, interestIDs: []int64{bySlug["finance"].ID}, count: 500},
		{name: "LoadTest Archive World", path: "/load/archive-world.xml", tier: domain.SourceTierMedia, interestIDs: []int64{bySlug["world"].ID, bySlug["china"].ID}, count: 500},
	}
	recentFeeds := []feedSpec{
		{name: "LoadTest Recent AI & Finance", path: "/load/recent-ai.xml", tier: domain.SourceTierMedia, interestIDs: []int64{bySlug["ai"].ID, bySlug["finance"].ID}, count: 500},
		{name: "LoadTest Recent World", path: "/load/recent-world.xml", tier: domain.SourceTierMedia, interestIDs: []int64{bySlug["world"].ID}, count: 500},
		{name: "LoadTest Recent China", path: "/load/recent-china.xml", tier: domain.SourceTierOfficial, interestIDs: []int64{bySlug["china"].ID}, count: 500},
	}

	var totalInserted atomic.Int64
	collectFeeds := func(feeds []feedSpec, idxOffset int) {
		ids := make([]int64, 0, len(feeds))
		for i, f := range feeds {
			rssXML := buildBulkRSSFeed(f.name, idxOffset+i, f.count, h.Clock.Now())
			feedURL := h.HandleExternalXML(f.path, rssXML)
			srcResp, srcBody := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", map[string]any{
				"name":                   f.name,
				"kind":                   "rss",
				"url":                    feedURL,
				"tier":                   f.tier,
				"enabled":                true,
				"fetch_interval_minutes": 60,
				"daily_limit":            1000,
				"interest_ids":           f.interestIDs,
			})
			if srcResp.StatusCode != http.StatusCreated {
				t.Fatalf("create bulk source %s failed: %d %s", f.name, srcResp.StatusCode, string(srcBody))
			}
			var created domain.Source
			_ = json.Unmarshal(srcBody, &created)
			ids = append(ids, created.ID)
		}
		var wg sync.WaitGroup
		var errVal atomic.Value
		for _, srcID := range ids {
			wg.Add(1)
			go func(id int64) {
				defer wg.Done()
				r, b := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", id), nil)
				if r.StatusCode != http.StatusOK {
					errVal.Store(fmt.Errorf("collect source %d: status=%d body=%s", id, r.StatusCode, string(b)))
					return
				}
				var res domain.CollectResult
				if err := json.Unmarshal(b, &res); err == nil {
					totalInserted.Add(int64(res.Inserted))
				}
			}(srcID)
		}
		wg.Wait()
		if v := errVal.Load(); v != nil {
			t.Fatalf("bulk ingest failed: %v", v)
		}
	}

	// Ingest 1,500 older materials first, then advance 12 days and ingest 1,500 recent materials.
	collectFeeds(olderFeeds, 0)
	h.Clock.Advance(12 * 24 * time.Hour)
	owner = h.LoginAsOwner()
	collectFeeds(recentFeeds, 10)

	if totalInserted.Load() < 3000 {
		t.Fatalf("expected >= 3000 bulk materials inserted, got %d", totalInserted.Load())
	}

	// Populate 14-day 1024-dim vector embeddings across the 1,500 recent materials.
	recompResp, recompBody := h.DoJSON(owner, http.MethodPost, "/admin/api/embeddings/recompute", nil)
	if recompResp.StatusCode != http.StatusOK {
		t.Fatalf("recompute embeddings failed: %d %s", recompResp.StatusCode, string(recompBody))
	}
	var recompSummary domain.EmbeddingRecomputeSummary
	_ = json.Unmarshal(recompBody, &recompSummary)

	// Advance clock by 4 days (96h) and expire historical backlog so live pipeline processes fresh arrivals
	// while recalling against all 1,500 1024-dim embeddings still inside the 14-day window.
	h.Clock.Advance(96 * time.Hour)
	owner = h.LoginAsOwner()
	expResp, expBody := h.DoJSON(owner, http.MethodPost, "/admin/api/jobs/expiry/run", nil)
	if expResp.StatusCode != http.StatusOK {
		t.Fatalf("expire historical backlog failed: %d %s", expResp.StatusCode, string(expBody))
	}

	// Enable all paid chat model steps for live pipeline execution.
	for _, step := range []domain.ModelStep{
		domain.ModelStepPrescreen,
		domain.ModelStepScore,
		domain.ModelStepWrite,
		domain.ModelStepEventGroup,
		domain.ModelStepEventReview,
	} {
		r, b := h.DoJSON(owner, http.MethodPut, "/admin/api/models/"+string(step), map[string]any{
			"base_url":            h.ExternalMock.URL + "/mock",
			"model":               "deepseek-chat",
			"api_key":             "mock-deepseek-key",
			"input_price_per_1m":  0.27,
			"output_price_per_1m": 1.10,
			"enabled":             true,
		})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("configure model %s failed: %d %s", step, r.StatusCode, string(b))
		}
	}

	// Create 3 live feeds (1 AI/Finance + 2 World/China) for concurrent live ingest & pipeline processing.
	liveSources := make([]int64, 0, 3)
	liveDefs := []feedSpec{
		{name: "Live AI & Finance Feed", path: "/load/live-ai.xml", tier: domain.SourceTierOfficial, interestIDs: []int64{bySlug["ai"].ID, bySlug["finance"].ID}, count: 15},
		{name: "Live World Wire 1", path: "/load/live-world-1.xml", tier: domain.SourceTierMedia, interestIDs: []int64{bySlug["world"].ID}, count: 15},
		{name: "Live World Wire 2", path: "/load/live-world-2.xml", tier: domain.SourceTierMedia, interestIDs: []int64{bySlug["world"].ID, bySlug["china"].ID}, count: 15},
	}
	for i, ld := range liveDefs {
		feedURL := h.HandleExternalXML(ld.path, buildBulkRSSFeed(ld.name, 100+i, ld.count, h.Clock.Now()))
		sr, sb := h.DoJSON(owner, http.MethodPost, "/admin/api/sources", map[string]any{
			"name":                   ld.name,
			"kind":                   "rss",
			"url":                    feedURL,
			"tier":                   ld.tier,
			"enabled":                true,
			"fetch_interval_minutes": 60,
			"daily_limit":            200,
			"interest_ids":           ld.interestIDs,
		})
		if sr.StatusCode != http.StatusCreated {
			t.Fatalf("create live source %s failed: %d %s", ld.name, sr.StatusCode, string(sb))
		}
		var s domain.Source
		_ = json.Unmarshal(sb, &s)
		liveSources = append(liveSources, s.ID)
	}

	// Initial live ingest + pipeline run + daily digest generation so public pages & RSS are richly populated.
	for _, id := range liveSources {
		r, b := h.DoJSON(owner, http.MethodPost, fmt.Sprintf("/admin/api/sources/%d/collect", id), nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("live collect %d failed: %d %s", id, r.StatusCode, string(b))
		}
	}
	if r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("initial pipeline run failed: %d %s", r.StatusCode, string(b))
	}
	if r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/events/heat/refresh", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("heat refresh failed: %d %s", r.StatusCode, string(b))
	}
	if r, b := h.DoJSON(owner, http.MethodPost, "/admin/api/digests/generate", nil); r.StatusCode != http.StatusOK && r.StatusCode != http.StatusCreated {
		t.Fatalf("digest generate failed: %d %s", r.StatusCode, string(b))
	}

	// 4. Burst load phase: concurrent public pages / RSS / FTS5 search + background pipeline & heat refresh,
	//    while sampling VmRSS continuously every 20ms.
	var peakSampledRSS atomic.Uint64
	if baselineProc.HasProc {
		peakSampledRSS.Store(baselineProc.VmRSSBytes)
	}
	stopSampler := make(chan struct{})
	var samplerWG sync.WaitGroup
	samplerWG.Add(1)
	go func() {
		defer samplerWG.Done()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopSampler:
				return
			case <-ticker.C:
				s := readProcMemory()
				if s.HasProc {
					for {
						cur := peakSampledRSS.Load()
						if s.VmRSSBytes <= cur || peakSampledRSS.CompareAndSwap(cur, s.VmRSSBytes) {
							break
						}
					}
				}
			}
		}
	}()

	const guestWorkers = 20
	const requestsPerWorker = 30 // 600 burst public/RSS/search requests
	publicPaths := []string{
		"/",
		"/interests/ai",
		"/interests/ai/rss.xml",
		"/interests/world",
		"/materials",
		"/digest",
		"/digest/rss.xml",
		"/sitemap.xml",
		"/api/events/hot",
		"/search?q=模型",
	}

	var loadWG sync.WaitGroup
	var burstSuccess atomic.Int64
	var burstErrors atomic.Int64

	// Concurrent background pipeline + heat refresh while guests hit the site.
	loadWG.Add(1)
	go func() {
		defer loadWG.Done()
		for i := 0; i < 3; i++ {
			_, _ = h.DoJSON(owner, http.MethodPost, "/admin/api/pipeline/run", nil)
			_, _ = h.DoJSON(owner, http.MethodPost, "/admin/api/events/heat/refresh", nil)
		}
	}()

	// Concurrent guest burst traffic using distinct X-Forwarded-For IPs per worker.
	for w := 0; w < guestWorkers; w++ {
		loadWG.Add(1)
		go func(workerID int) {
			defer loadWG.Done()
			client := &http.Client{Timeout: 10 * time.Second}
			ip := fmt.Sprintf("198.51.100.%d", 10+workerID)
			for i := 0; i < requestsPerWorker; i++ {
				path := publicPaths[(workerID+i)%len(publicPaths)]
				req, _ := http.NewRequest(http.MethodGet, h.Server.URL+path, nil)
				req.Header.Set("X-Forwarded-For", ip)
				resp, err := client.Do(req)
				if err != nil {
					burstErrors.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					burstSuccess.Add(1)
				} else {
					burstErrors.Add(1)
				}
			}
		}(w)
	}

	loadWG.Wait()
	close(stopSampler)
	samplerWG.Wait()

	if burstErrors.Load() > 0 {
		t.Fatalf("burst load had %d non-200/failed requests (success=%d)", burstErrors.Load(), burstSuccess.Load())
	}

	// 5. Measure steady-state resident memory after GC and assert ADR-0003 budgets.
	runtime.GC()
	debug.FreeOSMemory()
	time.Sleep(50 * time.Millisecond)

	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)
	steadyProc := readProcMemory()

	steadyRSS := steadyProc.VmRSSBytes
	peakRSS := steadyProc.VmHWMBytes
	if sampled := peakSampledRSS.Load(); sampled > peakRSS {
		peakRSS = sampled
	}
	if !steadyProc.HasProc {
		// Fallback for non-Linux environments.
		steadyRSS = memStats.HeapInuse
		peakRSS = memStats.Sys
	}

	t.Logf("\n================ ADR-0003 Memory Budget & Load Acceptance Report ================\n"+
		"Corpus:            %d materials ingested, %d 1024-dim embeddings (14d window)\n"+
		"Burst Traffic:     %d HTTP 200 OK requests (%d concurrent workers, 0 errors)\n"+
		"Baseline VmRSS:    %.2f MiB\n"+
		"Steady-State RSS:  %.2f MiB  (Budget <= %.0f MiB) [%s]\n"+
		"Peak RSS / VmHWM:  %.2f MiB  (Budget <= %.0f MiB) [%s]\n"+
		"Go HeapAlloc:      %.2f MiB | HeapInuse: %.2f MiB | Sys: %.2f MiB | NumGC: %d\n"+
		"=================================================================================",
		totalInserted.Load()+int64(len(liveDefs)*15),
		recompSummary.Updated,
		burstSuccess.Load(), guestWorkers,
		bytesToMiB(baselineProc.VmRSSBytes),
		bytesToMiB(steadyRSS), bytesToMiB(adr0003SteadyBudgetBytes), passLabel(steadyRSS <= adr0003SteadyBudgetBytes),
		bytesToMiB(peakRSS), bytesToMiB(adr0003PeakBudgetBytes), passLabel(peakRSS <= adr0003PeakBudgetBytes),
		bytesToMiB(memStats.HeapAlloc), bytesToMiB(memStats.HeapInuse), bytesToMiB(memStats.Sys), memStats.NumGC,
	)

	if steadyRSS > adr0003SteadyBudgetBytes {
		t.Fatalf("ADR-0003 steady-state memory budget exceeded: %.2f MiB > 400 MiB", bytesToMiB(steadyRSS))
	}
	if peakRSS > adr0003PeakBudgetBytes {
		t.Fatalf("ADR-0003 peak memory budget exceeded: %.2f MiB > 700 MiB", bytesToMiB(peakRSS))
	}
}

func passLabel(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

func buildBulkRSSFeed(feedName string, feedIdx, count int, baseTime time.Time) string {
	safeName := strings.ReplaceAll(feedName, "&", "&amp;")
	var b strings.Builder
	b.Grow(count * 600)
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>`)
	b.WriteString(safeName)
	b.WriteString(`</title>`)
	for i := 0; i < count; i++ {
		pub := baseTime.Add(-time.Duration(i%120) * time.Hour).Format(time.RFC1123Z)
		b.WriteString(`<item><title>`)
		b.WriteString(fmt.Sprintf("%s 第 %d 条：前沿推理模型与全球宏观产业动态 #%d", safeName, i+1, feedIdx*10000+i))
		b.WriteString(`</title><link>`)
		b.WriteString(fmt.Sprintf("https://loadtest.example.com/feed-%d/item-%d", feedIdx, i))
		b.WriteString(`</link><pubDate>`)
		b.WriteString(pub)
		b.WriteString(`</pubDate><description>`)
		b.WriteString(fmt.Sprintf("本条测试资料用于验证 ADR-0003 内存预算与 14 天向量召回性能，编号 %d-%d。核心事实包括开源模型推理延迟降低 38%%、算力集群能效提升与跨区域监管政策进展，正文长度模拟真实 RSS 摘要与新闻通稿。", feedIdx, i))
		b.WriteString(`</description></item>`)
	}
	b.WriteString(`</channel></rss>`)
	return b.String()
}

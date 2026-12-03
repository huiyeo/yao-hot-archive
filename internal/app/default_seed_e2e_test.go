package app_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/app"
	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/testkit"
)

func TestDefaultFourDomainsAutoImportOnFreshDB(t *testing.T) {
	// Use app.New directly with default Config (DisableDefaultSeed=false)
	// to verify production first-boot auto-import behavior.
	dbPath := filepath.Join(t.TempDir(), "fresh-prod.db")
	clk := clock.NewFake(time.Date(2026, 12, 3, 9, 0, 0, 0, clock.ShanghaiLocation))
	application, err := app.New(app.Config{
		DBPath:        dbPath,
		AdminPassword: "prod-owner-password",
		SessionSecret: "prod-session-secret-32bytes-test",
		Clock:         clk,
	})
	if err != nil {
		t.Fatalf("app.New on fresh DB failed: %v", err)
	}
	defer application.Close()

	srv := httptest.NewServer(application.Handler())
	defer srv.Close()

	// 1. Guest homepage must NOT leak any of the 4 private default domains.
	guestResp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("guest GET /: %v", err)
	}
	guestBody := readAllString(t, guestResp)
	if guestResp.StatusCode != http.StatusOK {
		t.Fatalf("expected guest GET / 200, got %d", guestResp.StatusCode)
	}
	for _, hidden := range []string{"/interests/ai", "/interests/finance", "/interests/world", "/interests/china"} {
		if strings.Contains(guestBody, hidden) {
			t.Fatalf("guest homepage leaked private default interest link %q", hidden)
		}
	}

	// 2. Owner logs in and inspects auto-imported 关注领域 & 种子信源.
	owner := loginDirect(t, srv.URL, "prod-owner-password")

	interests := fetchJSON[[]domain.Interest](t, owner, srv.URL+"/admin/api/interests")
	if len(interests) != 4 {
		t.Fatalf("expected 4 default interests, got %d: %+v", len(interests), interests)
	}

	bySlug := make(map[string]domain.Interest, len(interests))
	for _, it := range interests {
		bySlug[it.Slug] = it
		if it.Visibility != domain.VisibilityPrivate {
			t.Errorf("interest %q must default to private, got %q", it.Slug, it.Visibility)
		}
		if !it.Enabled {
			t.Errorf("interest %q must default to enabled=true", it.Slug)
		}
		if strings.TrimSpace(it.SelectionPrompt) == "" {
			t.Errorf("interest %q must have non-empty selection_prompt", it.Slug)
		}
		if !strings.Contains(it.SelectionPrompt, "提示词注入") || !strings.Contains(it.SelectionPrompt, "编造") {
			t.Errorf("interest %q selection_prompt should include anti-injection and anti-hallucination rules, got: %s", it.Slug, it.SelectionPrompt)
		}
	}

	// Verify exact modes, thresholds, and heat_min_sources per Spec #1.
	type wantInterest struct {
		name           string
		mode           domain.SelectionMode
		t1, t2, t3     int
		heatMinSources int
	}
	wants := map[string]wantInterest{
		"ai":      {name: "AI", mode: domain.SelectionModePerItem, t1: 60, t2: 65, t3: 76, heatMinSources: 3},
		"finance": {name: "财经", mode: domain.SelectionModePerItem, t1: 60, t2: 65, t3: 76, heatMinSources: 3},
		"world":   {name: "国际新闻", mode: domain.SelectionModeHeatDriven, t1: 55, t2: 60, t3: 68, heatMinSources: 3},
		"china":   {name: "中国新闻", mode: domain.SelectionModeHeatDriven, t1: 55, t2: 60, t3: 68, heatMinSources: 3},
	}
	for slug, want := range wants {
		got, ok := bySlug[slug]
		if !ok {
			t.Fatalf("missing default interest slug=%q", slug)
		}
		if got.Name != want.name || got.SelectionMode != want.mode ||
			got.ThresholdTier1 != want.t1 || got.ThresholdTier2 != want.t2 || got.ThresholdTier3 != want.t3 ||
			got.HeatMinSources != want.heatMinSources {
			t.Errorf("interest %q mismatch: got %+v, want %+v", slug, got, want)
		}
	}

	// 3. Verify seed sources cover all 4 domains, official + overseas for 中国新闻, and shared sources.
	sources := fetchJSON[[]domain.Source](t, owner, srv.URL+"/admin/api/sources")
	if len(sources) < 25 {
		t.Fatalf("expected comprehensive seed sources (>=25), got %d", len(sources))
	}

	aiID := bySlug["ai"].ID
	finID := bySlug["finance"].ID
	worldID := bySlug["world"].ID
	chinaID := bySlug["china"].ID

	domainSourceCount := map[int64]int{}
	chinaHasOfficial := false
	chinaHasOverseas := false
	foundSharedHN := false
	foundSharedBBCZh := false

	for _, src := range sources {
		if !src.Enabled {
			t.Errorf("seed source %q should be enabled by default", src.Name)
		}
		if len(src.InterestIDs) == 0 {
			t.Errorf("seed source %q has no mounted interests", src.Name)
		}
		for _, iid := range src.InterestIDs {
			domainSourceCount[iid]++
		}
		if slices.Contains(src.InterestIDs, chinaID) {
			if src.Tier == domain.SourceTierOfficial {
				chinaHasOfficial = true
			}
			if src.Tier == domain.SourceTierMedia {
				chinaHasOverseas = true
			}
		}
		if strings.Contains(src.Name, "Hacker News") &&
			slices.Contains(src.InterestIDs, aiID) && slices.Contains(src.InterestIDs, finID) {
			foundSharedHN = true
		}
		if strings.Contains(src.Name, "BBC 中文") &&
			slices.Contains(src.InterestIDs, worldID) && slices.Contains(src.InterestIDs, chinaID) {
			foundSharedBBCZh = true
		}
	}

	for slug, it := range bySlug {
		if domainSourceCount[it.ID] < 5 {
			t.Errorf("interest %q expected at least 5 seed sources, got %d", slug, domainSourceCount[it.ID])
		}
	}
	if !chinaHasOfficial || !chinaHasOverseas {
		t.Errorf("中国新闻 must include both official (tier 1) and overseas (tier 3) seed sources: official=%v overseas=%v", chinaHasOfficial, chinaHasOverseas)
	}
	if !foundSharedHN {
		t.Errorf("expected shared Hacker News source mounted to both AI and 财经")
	}
	if !foundSharedBBCZh {
		t.Errorf("expected shared BBC 中文 source mounted to both 国际新闻 and 中国新闻")
	}
}

func TestDefaultSeedIdempotentAndNeverOverwritesOwnerEdits(t *testing.T) {
	h := testkit.NewHarness(t, testkit.WithDefaultSeed())
	owner := h.LoginAsOwner()

	_, rawInterests := h.DoJSON(owner, http.MethodGet, "/admin/api/interests", nil)
	var initialInterests []domain.Interest
	if err := json.Unmarshal(rawInterests, &initialInterests); err != nil {
		t.Fatalf("unmarshal initial interests: %v", err)
	}
	if len(initialInterests) != 4 {
		t.Fatalf("expected 4 seeded interests, got %d", len(initialInterests))
	}

	_, rawSources := h.DoJSON(owner, http.MethodGet, "/admin/api/sources", nil)
	var initialSources []domain.Source
	if err := json.Unmarshal(rawSources, &initialSources); err != nil {
		t.Fatalf("unmarshal initial sources: %v", err)
	}
	initialSourceCount := len(initialSources)

	var aiInterest, worldInterest domain.Interest
	for _, it := range initialInterests {
		if it.Slug == "ai" {
			aiInterest = it
		}
		if it.Slug == "world" {
			worldInterest = it
		}
	}

	// Owner customizes AI interest (visibility=public, custom prompt, custom thresholds).
	customPrompt := "站主自定义 AI 精选标准：只保留开源大模型发布。"
	updResp, updBody := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/interests/%d", aiInterest.ID), map[string]any{
		"name":             "AI 深度",
		"slug":             "ai",
		"visibility":       "public",
		"selection_mode":   "per_item",
		"selection_prompt": customPrompt,
		"threshold_tier1":  70,
		"threshold_tier2":  75,
		"threshold_tier3":  85,
		"heat_min_sources": 3,
		"enabled":          true,
	})
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("update AI interest failed: %d %s", updResp.StatusCode, string(updBody))
	}

	// Owner deletes 国际新闻.
	delResp, _ := h.DoJSON(owner, http.MethodDelete, fmt.Sprintf("/admin/api/interests/%d", worldInterest.ID), nil)
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete world interest failed: %d", delResp.StatusCode)
	}

	// Owner disables the first seed source.
	firstSrc := initialSources[0]
	srcResp, srcBody := h.DoJSON(owner, http.MethodPut, fmt.Sprintf("/admin/api/sources/%d", firstSrc.ID), map[string]any{
		"name":                   firstSrc.Name,
		"kind":                   firstSrc.Kind,
		"url":                    firstSrc.URL,
		"tier":                   firstSrc.Tier,
		"enabled":                false,
		"fetch_interval_minutes": firstSrc.FetchIntervalMinutes,
		"daily_limit":            firstSrc.DailyLimit,
		"config":                 firstSrc.Config,
		"interest_ids":           firstSrc.InterestIDs,
	})
	if srcResp.StatusCode != http.StatusOK {
		t.Fatalf("disable source failed: %d %s", srcResp.StatusCode, string(srcBody))
	}

	// Restart the application on the same SQLite database.
	h.Restart()
	owner = h.LoginAsOwner()

	// Verify edits are preserved and deleted interest is NOT re-imported.
	_, afterInterestsRaw := h.DoJSON(owner, http.MethodGet, "/admin/api/interests", nil)
	var afterInterests []domain.Interest
	_ = json.Unmarshal(afterInterestsRaw, &afterInterests)
	if len(afterInterests) != 3 {
		t.Fatalf("expected 3 interests after restart (no re-import of deleted world), got %d", len(afterInterests))
	}

	foundEditedAI := false
	for _, it := range afterInterests {
		if it.Slug == "world" {
			t.Fatalf("deleted interest 'world' was re-imported on restart")
		}
		if it.Slug == "ai" {
			foundEditedAI = true
			if it.Name != "AI 深度" || it.Visibility != domain.VisibilityPublic ||
				it.SelectionPrompt != customPrompt || it.ThresholdTier1 != 70 || it.ThresholdTier3 != 85 {
				t.Fatalf("owner edits to AI were overwritten on restart: %+v", it)
			}
		}
	}
	if !foundEditedAI {
		t.Fatalf("edited AI interest missing after restart")
	}

	_, afterSourcesRaw := h.DoJSON(owner, http.MethodGet, "/admin/api/sources", nil)
	var afterSources []domain.Source
	_ = json.Unmarshal(afterSourcesRaw, &afterSources)
	if len(afterSources) != initialSourceCount {
		t.Fatalf("expected source count %d unchanged after restart, got %d", initialSourceCount, len(afterSources))
	}
	for _, s := range afterSources {
		if s.ID == firstSrc.ID && s.Enabled {
			t.Fatalf("disabled source %q was re-enabled on restart", s.Name)
		}
	}

	// Delete ALL remaining interests and restart: still must NOT re-import defaults!
	for _, it := range afterInterests {
		r, _ := h.DoJSON(owner, http.MethodDelete, fmt.Sprintf("/admin/api/interests/%d", it.ID), nil)
		if r.StatusCode != http.StatusNoContent {
			t.Fatalf("delete interest %d failed: %d", it.ID, r.StatusCode)
		}
	}
	h.Restart()
	owner = h.LoginAsOwner()

	_, emptyInterestsRaw := h.DoJSON(owner, http.MethodGet, "/admin/api/interests", nil)
	var emptyInterests []domain.Interest
	_ = json.Unmarshal(emptyInterestsRaw, &emptyInterests)
	if len(emptyInterests) != 0 {
		t.Fatalf("expected 0 interests after deleting all and restarting, got %d", len(emptyInterests))
	}
}

func TestDefaultSeedSkippedOnPreExistingCustomDB(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "custom-existing.db")
	clk := clock.NewFake(time.Date(2026, 12, 3, 9, 0, 0, 0, clock.ShanghaiLocation))

	// Phase 1: create an existing DB with custom interest (simulating pre-seed custom deployment).
	app1, err := app.New(app.Config{
		DBPath:             dbPath,
		AdminPassword:      "owner-pass",
		SessionSecret:      "fixed-secret-32bytes-for-test!!",
		DisableDefaultSeed: true,
		Clock:              clk,
	})
	if err != nil {
		t.Fatalf("app1 init failed: %v", err)
	}
	srv1 := httptest.NewServer(app1.Handler())
	owner1 := loginDirect(t, srv1.URL, "owner-pass")

	reqBody := `{"name":"自定义领域","slug":"custom","visibility":"private","selection_mode":"per_item"}`
	resp, err := owner1.Post(srv1.URL+"/admin/api/interests", "application/json", strings.NewReader(reqBody))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create custom interest failed: err=%v status=%v", err, resp)
	}
	resp.Body.Close()
	srv1.Close()
	_ = app1.Close()

	// Phase 2: reopen the same DB with default DisableDefaultSeed=false.
	app2, err := app.New(app.Config{
		DBPath:        dbPath,
		AdminPassword: "owner-pass",
		SessionSecret: "fixed-secret-32bytes-for-test!!",
		Clock:         clk,
	})
	if err != nil {
		t.Fatalf("app2 init failed: %v", err)
	}
	defer app2.Close()
	srv2 := httptest.NewServer(app2.Handler())
	defer srv2.Close()

	owner2 := loginDirect(t, srv2.URL, "owner-pass")
	interests := fetchJSON[[]domain.Interest](t, owner2, srv2.URL+"/admin/api/interests")
	if len(interests) != 1 || interests[0].Slug != "custom" {
		t.Fatalf("expected only pre-existing custom interest, got %+v", interests)
	}
	sources := fetchJSON[[]domain.Source](t, owner2, srv2.URL+"/admin/api/sources")
	if len(sources) != 0 {
		t.Fatalf("expected 0 sources on pre-existing custom DB, got %d", len(sources))
	}
}

func loginDirect(t *testing.T, baseURL, password string) *http.Client {
	t.Helper()
	h := &testkit.Harness{T: t}
	client := h.NewClient()
	form := url.Values{"password": {password}}
	resp, err := client.Post(baseURL+"/admin/login", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("loginDirect POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther && resp.StatusCode != http.StatusOK {
		t.Fatalf("loginDirect status=%d", resp.StatusCode)
	}
	return client
}

func fetchJSON[T any](t *testing.T, client *http.Client, endpoint string) T {
	t.Helper()
	resp, err := client.Get(endpoint)
	if err != nil {
		t.Fatalf("GET %s: %v", endpoint, err)
	}
	body := readAllString(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", endpoint, resp.StatusCode, body)
	}
	var out T
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal %s: %v (body=%s)", endpoint, err, body)
	}
	return out
}

func readAllString(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			sb.Write(buf[:n])
		}
		if err != nil {
			break
		}
	}
	return sb.String()
}

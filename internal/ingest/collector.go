package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/store"
)

const (
	defaultMaxBodyBytes   int64 = 5 << 20 // 5 MiB
	defaultMaxConcurrency int   = 2       // ADR-0003 memory/CPU discipline
	defaultJinaBaseURL          = "https://r.jina.ai"
	maxPreviewWebItems          = 10
)

// ErrResponseTooLarge indicates an external response exceeded the configured byte cap.
var ErrResponseTooLarge = errors.New("source response exceeds max body limit")

// ErrSourceBusy indicates a collection for the same 信源 is already running.
var ErrSourceBusy = errors.New("source collection already in progress")

// CollectorOptions configures resource limits and external endpoint seams for Collector.
type CollectorOptions struct {
	MaxBodyBytes      int64
	MaxConcurrency    int
	JinaReaderBaseURL string
	JinaAPIKey        string
}

// Collector fetches external 信源 via the injected HTTP client and Clock seams,
// enforcing response body size caps, concurrency caps, daily quotas, and idempotent deduplication.
type Collector struct {
	httpClient   *http.Client
	store        *store.Store
	clk          clock.Clock
	maxBodyBytes int64
	jinaBaseURL  string
	jinaAPIKey   string
	sem          chan struct{}

	activeMu sync.Mutex
	active   map[int64]bool
}

// NewCollector creates a Collector wired to the external HTTP and Clock seams.
func NewCollector(httpClient *http.Client, st *store.Store, clk clock.Clock, opts CollectorOptions) *Collector {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	if clk == nil {
		clk = clock.RealClock{}
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = defaultMaxBodyBytes
	}
	if opts.MaxConcurrency <= 0 {
		opts.MaxConcurrency = defaultMaxConcurrency
	}
	jinaBase := strings.TrimRight(strings.TrimSpace(opts.JinaReaderBaseURL), "/")
	if jinaBase == "" {
		jinaBase = defaultJinaBaseURL
	}
	return &Collector{
		httpClient:   httpClient,
		store:        st,
		clk:          clk,
		maxBodyBytes: opts.MaxBodyBytes,
		jinaBaseURL:  jinaBase,
		jinaAPIKey:   strings.TrimSpace(opts.JinaAPIKey),
		sem:          make(chan struct{}, opts.MaxConcurrency),
		active:       make(map[int64]bool),
	}
}

// MaxConcurrency returns the configured outbound fetch concurrency cap.
func (c *Collector) MaxConcurrency() int {
	return cap(c.sem)
}

// PreviewSource fetches and parses a 信源 without persisting anything to SQLite.
func (c *Collector) PreviewSource(ctx context.Context, kind domain.SourceKind, sourceURL string, cfg domain.SourceConfig) ([]domain.PreviewMaterial, error) {
	switch kind {
	case domain.SourceKindRSS:
		return c.previewRSS(ctx, sourceURL, cfg)
	case domain.SourceKindWebList:
		items, _, err := c.fetchWebListMaterials(ctx, sourceURL, cfg, false, maxPreviewWebItems)
		return items, err
	case domain.SourceKindJSON:
		return c.previewJSON(ctx, sourceURL, cfg)
	default:
		return nil, fmt.Errorf("unsupported source kind %q", kind)
	}
}

// CollectSource fetches a configured 信源, enforces per-source daily limit,
// inserts deduplicated 资料 into SQLite, and records run status.
func (c *Collector) CollectSource(ctx context.Context, sourceID int64) (domain.CollectResult, error) {
	if !c.tryMarkActive(sourceID) {
		return domain.CollectResult{}, ErrSourceBusy
	}
	defer c.unmarkActive(sourceID)

	src, err := c.store.GetSource(ctx, sourceID)
	if err != nil {
		return domain.CollectResult{}, err
	}
	collectedAt := c.clk.Now()

	if src.Kind == domain.SourceKindPush {
		err := errors.New("push source cannot be pulled")
		_ = c.store.RecordSourceRun(ctx, src.ID, collectedAt, 0, err.Error())
		return domain.CollectResult{}, err
	}

	remaining, err := c.remainingDailyQuota(ctx, src, collectedAt)
	if err != nil {
		_ = c.store.RecordSourceRun(ctx, src.ID, collectedAt, 0, err.Error())
		return domain.CollectResult{}, err
	}
	if src.DailyLimit > 0 && remaining <= 0 {
		res := domain.CollectResult{SourceID: src.ID}
		if err := c.store.RecordSourceRun(ctx, src.ID, collectedAt, 0, ""); err != nil {
			return domain.CollectResult{}, err
		}
		return res, nil
	}

	var (
		res    domain.CollectResult
		runErr error
	)
	switch src.Kind {
	case domain.SourceKindRSS:
		res, runErr = c.collectRSS(ctx, src, collectedAt, remaining)
	case domain.SourceKindWebList:
		res, runErr = c.collectWebList(ctx, src, collectedAt, remaining)
	case domain.SourceKindJSON:
		res, runErr = c.collectJSON(ctx, src, collectedAt, remaining)
	default:
		runErr = fmt.Errorf("unsupported source kind %q", src.Kind)
	}

	if runErr != nil {
		_ = c.store.RecordSourceRun(ctx, src.ID, collectedAt, res.Inserted, runErr.Error())
		return domain.CollectResult{}, runErr
	}
	if err := c.store.RecordSourceRun(ctx, src.ID, collectedAt, res.Inserted, ""); err != nil {
		return domain.CollectResult{}, err
	}
	return res, nil
}

func (c *Collector) remainingDailyQuota(ctx context.Context, src domain.Source, now time.Time) (int, error) {
	if src.DailyLimit <= 0 {
		return 0, nil // 0 means unlimited
	}
	used, err := c.store.CountMaterialsCollectedOnDay(ctx, src.ID, now)
	if err != nil {
		return 0, err
	}
	rem := src.DailyLimit - used
	if rem < 0 {
		rem = 0
	}
	return rem, nil
}

func (c *Collector) persistMaterials(ctx context.Context, src domain.Source, items []domain.PreviewMaterial, collectedAt time.Time, remaining int) (domain.CollectResult, error) {
	result := domain.CollectResult{
		SourceID: src.ID,
		Fetched:  len(items),
	}
	for _, it := range items {
		if src.DailyLimit > 0 && result.Inserted >= remaining {
			// Still classify already-known canonical URLs as duplicate rather than skipped if cheap,
			// otherwise count as skipped by daily limit.
			if it.CanonicalURL != "" {
				if exists, err := c.store.MaterialCanonicalURLExists(ctx, it.CanonicalURL); err == nil && exists {
					result.Duplicate++
					continue
				}
			}
			result.SkippedByLimit++
			continue
		}
		mat := domain.Material{
			SourceID:           src.ID,
			Title:              it.Title,
			URL:                it.URL,
			CanonicalURL:       it.CanonicalURL,
			ContentFingerprint: ContentFingerprint(it.Title, it.Body),
			Body:               it.Body,
			PublishedAt:        it.PublishedAt,
			CollectedAt:        collectedAt,
		}
		inserted, err := c.store.InsertMaterialIfNew(ctx, mat)
		if err != nil {
			return result, err
		}
		if inserted {
			result.Inserted++
		} else {
			result.Duplicate++
		}
	}
	return result, nil
}

func (c *Collector) collectWebList(ctx context.Context, src domain.Source, collectedAt time.Time, remaining int) (domain.CollectResult, error) {
	listData, _, err := c.fetchURL(ctx, src.URL, src.Config.UseJinaReader, true)
	if err != nil {
		return domain.CollectResult{}, err
	}
	entries, err := extractWebListLinks(listData, src.URL, src.Config)
	if err != nil {
		return domain.CollectResult{}, err
	}

	result := domain.CollectResult{
		SourceID: src.ID,
		Fetched:  len(entries),
	}
	for _, entry := range entries {
		exists, err := c.store.MaterialCanonicalURLExists(ctx, entry.CanonicalURL)
		if err != nil {
			return result, err
		}
		if exists {
			result.Duplicate++
			continue
		}
		if src.DailyLimit > 0 && result.Inserted >= remaining {
			result.SkippedByLimit++
			continue
		}

		articleData, ct, err := c.fetchURL(ctx, entry.URL, src.Config.UseJinaReader, false)
		if err != nil {
			return result, err
		}
		body, fallbackTitle, err := extractArticleContent(articleData, ct, src.Config.ContentSelector)
		if err != nil {
			return result, err
		}
		title := entry.Title
		if title == "" {
			title = fallbackTitle
		}
		if title == "" && body == "" {
			continue
		}

		mat := domain.Material{
			SourceID:           src.ID,
			Title:              title,
			URL:                entry.URL,
			CanonicalURL:       entry.CanonicalURL,
			ContentFingerprint: ContentFingerprint(title, body),
			Body:               body,
			PublishedAt:        collectedAt,
			CollectedAt:        collectedAt,
		}
		inserted, err := c.store.InsertMaterialIfNew(ctx, mat)
		if err != nil {
			return result, err
		}
		if inserted {
			result.Inserted++
		} else {
			result.Duplicate++
		}
	}
	return result, nil
}

func (c *Collector) fetchURL(ctx context.Context, rawURL string, useJina bool, preferHTML bool) ([]byte, string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, "", errors.New("source url is required")
	}

	targetURL := trimmed
	if useJina {
		targetURL = c.jinaBaseURL + "/" + trimmed
	}

	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("build source request: %w", err)
	}
	req.Header.Set("User-Agent", "yao-hot/0.1 (+https://hot.524070.xyz)")
	if preferHTML {
		req.Header.Set("Accept", "text/html, application/xhtml+xml, application/xml;q=0.9, */*;q=0.1")
		if useJina {
			req.Header.Set("X-Return-Format", "html")
		}
	} else {
		req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/json, text/html, text/plain;q=0.9, */*;q=0.1")
	}
	if useJina && c.jinaAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.jinaAPIKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetch source: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("fetch source status %d", resp.StatusCode)
	}

	limited := io.LimitReader(resp.Body, c.maxBodyBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, "", fmt.Errorf("read source body: %w", err)
	}
	if int64(len(data)) > c.maxBodyBytes {
		return nil, "", fmt.Errorf("%w (%d bytes)", ErrResponseTooLarge, c.maxBodyBytes)
	}
	return data, resp.Header.Get("Content-Type"), nil
}

func (c *Collector) tryMarkActive(sourceID int64) bool {
	c.activeMu.Lock()
	defer c.activeMu.Unlock()
	if c.active[sourceID] {
		return false
	}
	c.active[sourceID] = true
	return true
}

func (c *Collector) unmarkActive(sourceID int64) {
	c.activeMu.Lock()
	defer c.activeMu.Unlock()
	delete(c.active, sourceID)
}

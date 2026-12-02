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

var (
	// ErrResponseTooLarge indicates an external response exceeded the configured byte cap.
	ErrResponseTooLarge = errors.New("source response exceeds max body limit")
	// ErrSourceBusy indicates a collection for the same 信源 is already running.
	ErrSourceBusy = errors.New("source collection already in progress")
	// ErrSourceNotPullable indicates a manual pull was requested on a 外部推送 信源.
	ErrSourceNotPullable = errors.New("push source cannot be pulled")
)

// CollectorOptions configures resource limits and external endpoint seams for Collector.
type CollectorOptions struct {
	MaxBodyBytes        int64
	MaxConcurrency      int
	JinaReaderBaseURL   string
	JinaAPIKey          string
	OnMaterialPersisted func(context.Context, domain.Material)
	OnBatchInserted     func()
}

type fetchOptions struct {
	UseJina    bool
	PreferHTML bool
}

// Collector fetches external 信源 via the injected HTTP client and Clock seams,
// enforcing response body size caps, concurrency caps, daily quotas, and idempotent deduplication.
type Collector struct {
	httpClient          *http.Client
	store               *store.Store
	clk                 clock.Clock
	maxBodyBytes        int64
	jinaBaseURL         string
	jinaAPIKey          string
	onMaterialPersisted func(context.Context, domain.Material)
	onBatchInserted     func()
	sem                 chan struct{}

	activeMu sync.Mutex
	active   map[int64]bool

	pushLockMu sync.Mutex
	pushLocks  map[int64]*sync.Mutex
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
		httpClient:          httpClient,
		store:               st,
		clk:                 clk,
		maxBodyBytes:        opts.MaxBodyBytes,
		jinaBaseURL:         jinaBase,
		jinaAPIKey:          strings.TrimSpace(opts.JinaAPIKey),
		onMaterialPersisted: opts.OnMaterialPersisted,
		onBatchInserted:     opts.OnBatchInserted,
		sem:                 make(chan struct{}, opts.MaxConcurrency),
		active:              make(map[int64]bool),
		pushLocks:           make(map[int64]*sync.Mutex),
	}
}

// MaxConcurrency returns the configured outbound fetch concurrency cap.
func (c *Collector) MaxConcurrency() int {
	return cap(c.sem)
}

// PreviewSource fetches and parses a pullable 信源 without persisting anything to SQLite.
func (c *Collector) PreviewSource(ctx context.Context, kind domain.SourceKind, sourceURL string, cfg domain.SourceConfig) ([]domain.PreviewMaterial, error) {
	switch kind {
	case domain.SourceKindRSS:
		return c.previewRSS(ctx, sourceURL, cfg)
	case domain.SourceKindWebList:
		return c.previewWebList(ctx, sourceURL, cfg)
	case domain.SourceKindJSON:
		return c.previewJSON(ctx, sourceURL, cfg)
	default:
		return nil, fmt.Errorf("unsupported source kind %q", kind)
	}
}

// CollectSource fetches a configured pullable 信源, enforces per-source daily limit,
// inserts deduplicated 资料 into SQLite, and records run status.
func (c *Collector) CollectSource(ctx context.Context, sourceID int64) (domain.CollectResult, error) {
	src, err := c.store.GetSource(ctx, sourceID)
	if err != nil {
		return domain.CollectResult{}, err
	}
	if src.Kind == domain.SourceKindPush {
		return domain.CollectResult{}, ErrSourceNotPullable
	}

	if !c.tryMarkActive(sourceID) {
		return domain.CollectResult{}, ErrSourceBusy
	}
	defer c.unmarkActive(sourceID)

	collectedAt := c.clk.Now()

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
		res        domain.CollectResult
		partialErr string
		runErr     error
	)
	switch src.Kind {
	case domain.SourceKindRSS:
		res, partialErr, runErr = c.collectRSS(ctx, src, collectedAt, remaining)
	case domain.SourceKindWebList:
		res, partialErr, runErr = c.collectWebList(ctx, src, collectedAt, remaining)
	case domain.SourceKindJSON:
		res, partialErr, runErr = c.collectJSON(ctx, src, collectedAt, remaining)
	default:
		runErr = fmt.Errorf("unsupported source kind %q", src.Kind)
	}

	if runErr != nil {
		_ = c.store.RecordSourceRun(ctx, src.ID, collectedAt, res.Inserted, runErr.Error())
		return domain.CollectResult{}, runErr
	}
	if err := c.store.RecordSourceRun(ctx, src.ID, collectedAt, res.Inserted, partialErr); err != nil {
		return domain.CollectResult{}, err
	}
	return res, nil
}

func (c *Collector) remainingDailyQuota(ctx context.Context, src domain.Source, now time.Time) (int, error) {
	if src.DailyLimit <= 0 {
		return 0, nil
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

// materialCandidate represents a candidate 资料 before optional lazy detail/body fetching.
type materialCandidate struct {
	CanonicalURL string
	Resolve      func(ctx context.Context) (domain.PreviewMaterial, bool, error)
}

// collectCandidates enforces canonical-URL dedup, per-source daily quota, and unified persistence
// across RSS, web_list, JSON API, and external push ingestion paths.
func (c *Collector) collectCandidates(
	ctx context.Context,
	src domain.Source,
	candidates []materialCandidate,
	collectedAt time.Time,
	remaining int,
) (result domain.CollectResult, partialErr string, err error) {
	result = domain.CollectResult{
		SourceID: src.ID,
		Fetched:  len(candidates),
	}
	var firstItemErr error

	for _, cand := range candidates {
		if cand.CanonicalURL != "" {
			exists, checkErr := c.store.MaterialCanonicalURLExists(ctx, cand.CanonicalURL)
			if checkErr != nil {
				return result, "", checkErr
			}
			if exists {
				result.Duplicate++
				continue
			}
		}
		if src.DailyLimit > 0 && result.Inserted >= remaining {
			result.SkippedByLimit++
			continue
		}

		item, ok, resolveErr := cand.Resolve(ctx)
		if resolveErr != nil {
			if errors.Is(resolveErr, ErrResponseTooLarge) {
				return result, "", resolveErr
			}
			if firstItemErr == nil {
				firstItemErr = resolveErr
			}
			continue
		}
		if !ok {
			continue
		}

		mat := domain.Material{
			SourceID:           src.ID,
			Title:              item.Title,
			URL:                item.URL,
			CanonicalURL:       item.CanonicalURL,
			ContentFingerprint: ContentFingerprint(item.Title, item.Body),
			Body:               item.Body,
			PublishedAt:        item.PublishedAt,
			CollectedAt:        collectedAt,
		}
		matID, inserted, insErr := c.store.InsertMaterialIfNew(ctx, mat)
		if insErr != nil {
			return result, "", insErr
		}
		if inserted {
			result.Inserted++
			mat.ID = matID
			if c.onMaterialPersisted != nil {
				c.onMaterialPersisted(ctx, mat)
			}
		} else {
			result.Duplicate++
		}
	}

	if result.Inserted > 0 && c.onBatchInserted != nil {
		c.onBatchInserted()
	}
	if firstItemErr != nil {
		if result.Inserted == 0 && result.Duplicate == 0 && result.SkippedByLimit == 0 {
			return result, "", firstItemErr
		}
		return result, firstItemErr.Error(), nil
	}
	return result, "", nil
}

func (c *Collector) persistMaterials(ctx context.Context, src domain.Source, items []domain.PreviewMaterial, collectedAt time.Time, remaining int) (domain.CollectResult, error) {
	candidates := make([]materialCandidate, len(items))
	for i := range items {
		it := items[i]
		candidates[i] = materialCandidate{
			CanonicalURL: it.CanonicalURL,
			Resolve: func(context.Context) (domain.PreviewMaterial, bool, error) {
				return it, true, nil
			},
		}
	}
	res, _, err := c.collectCandidates(ctx, src, candidates, collectedAt, remaining)
	return res, err
}

func (c *Collector) fetch(ctx context.Context, rawURL string, opts fetchOptions) ([]byte, string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, "", errors.New("source url is required")
	}

	targetURL := trimmed
	if opts.UseJina {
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
	if opts.PreferHTML {
		req.Header.Set("Accept", "text/html, application/xhtml+xml, application/xml;q=0.9, */*;q=0.1")
		if opts.UseJina {
			req.Header.Set("X-Return-Format", "html")
		}
	} else {
		req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/json, text/html, text/plain;q=0.9, */*;q=0.1")
	}
	if opts.UseJina && c.jinaAPIKey != "" {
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

func (c *Collector) lockPushSource(sourceID int64) func() {
	c.pushLockMu.Lock()
	mu, ok := c.pushLocks[sourceID]
	if !ok {
		mu = &sync.Mutex{}
		c.pushLocks[sourceID] = mu
	}
	c.pushLockMu.Unlock()

	mu.Lock()
	return mu.Unlock
}

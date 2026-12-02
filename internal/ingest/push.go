package ingest

import (
	"context"
	"crypto/subtle"
	"errors"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/domain"
)

// ErrInvalidPushToken indicates missing, unknown, or disabled external push credentials.
var ErrInvalidPushToken = errors.New("invalid or disabled push token")

// PushItem represents a single 资料 submitted to the external push endpoint.
type PushItem struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Body        string `json:"body"`
	PublishedAt string `json:"published_at"`
}

// NormalizePushItems validates and normalizes pushed 资料 without writing to SQLite.
func NormalizePushItems(items []PushItem, fallbackTime time.Time) ([]domain.PreviewMaterial, error) {
	if len(items) == 0 {
		return nil, errors.New("at least one material is required")
	}
	out := make([]domain.PreviewMaterial, 0, len(items))
	for _, it := range items {
		if m, ok := buildPreviewMaterial(it.Title, it.URL, it.Body, it.PublishedAt, fallbackTime); ok {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("pushed materials must contain title or url")
	}
	return out, nil
}

// IngestPush authenticates token against enabled push 信源, enforces daily quota,
// deduplicates via the unified pipeline, and persists 资料 into SQLite.
func (c *Collector) IngestPush(ctx context.Context, token string, items []PushItem) (domain.CollectResult, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return domain.CollectResult{}, ErrInvalidPushToken
	}

	sources, err := c.store.ListEnabledPushSources(ctx)
	if err != nil {
		return domain.CollectResult{}, err
	}

	var matched *domain.Source
	tokenBytes := []byte(token)
	for i := range sources {
		stored := sources[i].PushToken
		if stored == "" {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(stored), tokenBytes) == 1 {
			matched = &sources[i]
			break
		}
	}
	if matched == nil {
		return domain.CollectResult{}, ErrInvalidPushToken
	}

	now := c.clk.Now()
	normalized, err := NormalizePushItems(items, now)
	if err != nil {
		return domain.CollectResult{}, err
	}

	remaining, err := c.remainingDailyQuota(ctx, *matched, now)
	if err != nil {
		_ = c.store.RecordSourceRun(ctx, matched.ID, now, 0, err.Error())
		return domain.CollectResult{}, err
	}

	res, err := c.persistMaterials(ctx, *matched, normalized, now, remaining)
	if err != nil {
		_ = c.store.RecordSourceRun(ctx, matched.ID, now, res.Inserted, err.Error())
		return domain.CollectResult{}, err
	}
	if err := c.store.RecordSourceRun(ctx, matched.ID, now, res.Inserted, ""); err != nil {
		return domain.CollectResult{}, err
	}
	return res, nil
}

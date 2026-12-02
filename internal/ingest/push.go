package ingest

import (
	"context"
	"crypto/subtle"
	"errors"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/domain"
)

var (
	// ErrInvalidPushToken indicates missing, unknown, or disabled external push credentials.
	ErrInvalidPushToken = errors.New("invalid or disabled push token")
	// ErrInvalidPushPayload indicates pushed 资料 payload validation failed.
	ErrInvalidPushPayload = errors.New("invalid push payload")
)

// PushMaterial represents a single 资料 submitted to the external push endpoint.
type PushMaterial struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Body        string `json:"body"`
	PublishedAt string `json:"published_at"`
}

// NormalizePushMaterials validates and normalizes pushed 资料 without writing to SQLite.
func NormalizePushMaterials(materials []PushMaterial, fallbackTime time.Time) ([]domain.PreviewMaterial, error) {
	if len(materials) == 0 {
		return nil, errors.Join(ErrInvalidPushPayload, errors.New("at least one material is required"))
	}
	out := make([]domain.PreviewMaterial, 0, len(materials))
	for _, it := range materials {
		if m, ok := buildPreviewMaterial(it.Title, it.URL, it.Body, it.PublishedAt, fallbackTime); ok {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, errors.Join(ErrInvalidPushPayload, errors.New("pushed materials must contain title or url"))
	}
	return out, nil
}

// AuthenticatePushToken validates an external push token in constant time and returns its enabled push 信源.
func (c *Collector) AuthenticatePushToken(ctx context.Context, token string) (domain.Source, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return domain.Source{}, ErrInvalidPushToken
	}

	sources, err := c.store.ListEnabledPushSources(ctx)
	if err != nil {
		return domain.Source{}, err
	}

	tokenBytes := []byte(token)
	for i := range sources {
		stored := sources[i].PushToken
		if stored == "" {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(stored), tokenBytes) == 1 {
			return sources[i], nil
		}
	}
	return domain.Source{}, ErrInvalidPushToken
}

// IngestPushForSource serializes per-source push ingestion, enforces daily quota,
// deduplicates via the unified pipeline, and persists 资料 into SQLite.
func (c *Collector) IngestPushForSource(ctx context.Context, src domain.Source, materials []PushMaterial) (domain.CollectResult, error) {
	unlock := c.lockPushSource(src.ID)
	defer unlock()

	now := c.clk.Now()
	normalized, err := NormalizePushMaterials(materials, now)
	if err != nil {
		return domain.CollectResult{}, err
	}

	remaining, err := c.remainingDailyQuota(ctx, src, now)
	if err != nil {
		_ = c.store.RecordSourceRun(ctx, src.ID, now, 0, err.Error())
		return domain.CollectResult{}, err
	}

	res, err := c.persistMaterials(ctx, src, normalized, now, remaining)
	if err != nil {
		_ = c.store.RecordSourceRun(ctx, src.ID, now, res.Inserted, err.Error())
		return domain.CollectResult{}, err
	}
	if err := c.store.RecordSourceRun(ctx, src.ID, now, res.Inserted, ""); err != nil {
		return domain.CollectResult{}, err
	}
	return res, nil
}

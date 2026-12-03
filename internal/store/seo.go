package store

import (
	"context"
	"fmt"
	"time"
)

// SitemapInterest is a public 关注领域 entry for sitemap.xml.
type SitemapInterest struct {
	Slug      string
	UpdatedAt time.Time
}

// SitemapMaterial is a public 精选 material entry for sitemap.xml.
type SitemapMaterial struct {
	MaterialID int64
	UpdatedAt  time.Time
}

// SitemapEvent is a public 事件 entry for sitemap.xml.
type SitemapEvent struct {
	EventID        int64
	LastActivityAt time.Time
}

// SitemapDigest is a public 日报 entry for sitemap.xml.
type SitemapDigest struct {
	DigestDate  string
	GeneratedAt time.Time
}

// PublicSitemapData contains strictly public, guest-visible URLs for sitemap.xml.
type PublicSitemapData struct {
	Interests []SitemapInterest
	Materials []SitemapMaterial
	Events    []SitemapEvent
	Digests   []SitemapDigest
}

// GetPublicSitemapData queries only enabled public 关注领域, public 精选, public 事件, and public 日报.
// It intentionally has no ownerView flag so private content can never leak into sitemap.xml.
func (s *Store) GetPublicSitemapData(ctx context.Context, limit int) (PublicSitemapData, error) {
	if limit <= 0 {
		limit = 500
	}
	var out PublicSitemapData

	// 1. Public enabled 关注领域
	iRows, err := s.db.QueryContext(ctx, `
SELECT slug, updated_at
FROM interests
WHERE enabled = 1 AND visibility = 'public'
ORDER BY id ASC`)
	if err != nil {
		return out, fmt.Errorf("sitemap interests: %w", err)
	}
	for iRows.Next() {
		var slug, ts string
		if err := iRows.Scan(&slug, &ts); err != nil {
			_ = iRows.Close()
			return out, err
		}
		out.Interests = append(out.Interests, SitemapInterest{
			Slug:      slug,
			UpdatedAt: parseTimestamp(ts),
		})
	}
	if err := iRows.Close(); err != nil {
		return out, err
	}

	// 2. Public 精选 materials (selected in at least one enabled public 关注领域)
	mRows, err := s.db.QueryContext(ctx, `
SELECT ms.material_id, MAX(ms.updated_at) AS latest_updated
FROM material_selections ms
JOIN interests i ON i.id = ms.interest_id
WHERE ms.selected = 1 AND ms.status = 'selected'
  AND i.enabled = 1 AND i.visibility = 'public'
GROUP BY ms.material_id
ORDER BY latest_updated DESC, ms.material_id DESC
LIMIT ?`, limit)
	if err != nil {
		return out, fmt.Errorf("sitemap materials: %w", err)
	}
	for mRows.Next() {
		var id int64
		var ts string
		if err := mRows.Scan(&id, &ts); err != nil {
			_ = mRows.Close()
			return out, err
		}
		out.Materials = append(out.Materials, SitemapMaterial{
			MaterialID: id,
			UpdatedAt:  parseTimestamp(ts),
		})
	}
	if err := mRows.Close(); err != nil {
		return out, err
	}

	// 3. Public 事件 (using the single-source-of-truth publicEventExistsSQL predicate)
	eRows, err := s.db.QueryContext(ctx, `
SELECT e.id, e.last_activity_at
FROM events e
WHERE `+publicEventExistsSQL+`
ORDER BY e.last_activity_at DESC, e.id DESC
LIMIT ?`, limit)
	if err != nil {
		return out, fmt.Errorf("sitemap events: %w", err)
	}
	for eRows.Next() {
		var id int64
		var ts string
		if err := eRows.Scan(&id, &ts); err != nil {
			_ = eRows.Close()
			return out, err
		}
		out.Events = append(out.Events, SitemapEvent{
			EventID:        id,
			LastActivityAt: parseTimestamp(ts),
		})
	}
	if err := eRows.Close(); err != nil {
		return out, err
	}

	// 4. Public 日报 (digests that contain at least one public-scope item)
	dRows, err := s.db.QueryContext(ctx, `
SELECT d.digest_date, d.generated_at
FROM daily_digests d
WHERE EXISTS (
	SELECT 1 FROM daily_digest_items di
	JOIN interests i ON i.id = di.interest_id
	WHERE di.digest_date = d.digest_date
	  AND di.scope = 'public'
	  AND i.enabled = 1 AND i.visibility = 'public'
)
ORDER BY d.digest_date DESC
LIMIT ?`, limit)
	if err != nil {
		return out, fmt.Errorf("sitemap digests: %w", err)
	}
	for dRows.Next() {
		var dt, ts string
		if err := dRows.Scan(&dt, &ts); err != nil {
			_ = dRows.Close()
			return out, err
		}
		out.Digests = append(out.Digests, SitemapDigest{
			DigestDate:  dt,
			GeneratedAt: parseTimestamp(ts),
		})
	}
	if err := dRows.Close(); err != nil {
		return out, err
	}

	return out, nil
}

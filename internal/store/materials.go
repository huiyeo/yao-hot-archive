package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

// InsertMaterialIfNew persists a 资料 if neither canonical_url nor content_fingerprint exists.
// It returns (materialID, inserted=true, nil) when a new row was written, or (0, false, nil) on duplicate.
func (s *Store) InsertMaterialIfNew(ctx context.Context, m domain.Material) (int64, bool, error) {
	pubTS := m.PublishedAt.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	colTS := m.CollectedAt.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	canon := sql.NullString{String: m.CanonicalURL, Valid: m.CanonicalURL != ""}

	res, err := s.db.ExecContext(ctx, `
INSERT OR IGNORE INTO materials (
	source_id, title, url, canonical_url, content_fingerprint, body, published_at, collected_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		m.SourceID, m.Title, m.URL, canon, m.ContentFingerprint, m.Body, pubTS, colTS,
	)
	if err != nil {
		return 0, false, fmt.Errorf("insert material: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if affected == 0 {
		return 0, false, nil
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, false, fmt.Errorf("material last insert id: %w", err)
	}
	if err := s.SyncMaterialFTS(ctx, id); err != nil {
		return 0, false, fmt.Errorf("sync material %d fts: %w", id, err)
	}
	return id, true, nil
}

// CountMaterialsCollectedOnDay returns how many 资料 a 信源 collected on the given Asia/Shanghai calendar day.
func (s *Store) CountMaterialsCollectedOnDay(ctx context.Context, sourceID int64, day time.Time) (int, error) {
	dayPrefix := day.In(clock.ShanghaiLocation).Format("2006-01-02")
	var count int
	if err := s.db.QueryRowContext(ctx, `
SELECT COUNT(1)
FROM materials
WHERE source_id = ? AND substr(collected_at, 1, 10) = ?`,
		sourceID, dayPrefix,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count daily materials for source %d: %w", sourceID, err)
	}
	return count, nil
}

// MaterialCanonicalURLExists reports whether a 资料 with the given canonical_url already exists.
func (s *Store) MaterialCanonicalURLExists(ctx context.Context, canonicalURL string) (bool, error) {
	if canonicalURL == "" {
		return false, nil
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM materials WHERE canonical_url = ?`, canonicalURL).Scan(&exists); err != nil {
		return false, fmt.Errorf("check canonical_url exists: %w", err)
	}
	return exists > 0, nil
}

const materialSelectColumns = `
m.id, m.source_id, src.name, src.tier,
m.title, m.url, COALESCE(m.canonical_url, ''), m.content_fingerprint,
m.body, m.published_at, m.collected_at, m.expired_at, m.body_cleaned_at`

func scanMaterial(row scannable) (domain.Material, error) {
	var (
		m           domain.Material
		tierInt     int
		pubText     string
		colText     string
		expiredText string
		cleanedText string
	)
	if err := row.Scan(
		&m.ID, &m.SourceID, &m.SourceName, &tierInt,
		&m.Title, &m.URL, &m.CanonicalURL, &m.ContentFingerprint,
		&m.Body, &pubText, &colText, &expiredText, &cleanedText,
	); err != nil {
		return domain.Material{}, err
	}
	m.SourceTier = domain.SourceTier(tierInt)
	m.PublishedAt = parseTimestamp(pubText)
	m.CollectedAt = parseTimestamp(colText)
	if expiredText != "" {
		t := parseTimestamp(expiredText)
		if !t.IsZero() {
			m.ExpiredAt = &t
		}
	}
	if cleanedText != "" {
		t := parseTimestamp(cleanedText)
		if !t.IsZero() {
			m.BodyCleanedAt = &t
		}
	}
	return m, nil
}

// ListMaterials returns collected 资料 ordered by published_at DESC.
// Visibility isolation is enforced in SQL: when ownerView is false (访客),
// only materials mounted to at least one enabled public 关注领域 are returned,
// and only enabled public 关注领域 tags are attached to each material.
func (s *Store) ListMaterials(ctx context.Context, ownerView bool, limit int) ([]domain.Material, error) {
	if limit <= 0 {
		limit = 200
	}

	query := `
SELECT ` + materialSelectColumns + `
FROM materials m
JOIN sources src ON src.id = m.source_id`
	if !ownerView {
		query += `
WHERE EXISTS (
	SELECT 1
	FROM source_interests si
	JOIN interests i ON i.id = si.interest_id
	WHERE si.source_id = m.source_id
	  AND i.enabled = 1
	  AND i.visibility = 'public'
)`
	}
	query += `
ORDER BY m.published_at DESC, m.id DESC
LIMIT ?`

	rows, err := s.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("list materials: %w", err)
	}
	defer rows.Close()

	out := []domain.Material{}
	for rows.Next() {
		m, err := scanMaterial(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(out) == 0 {
		return out, nil
	}

	interestMap, err := s.listInterestsBySource(ctx, ownerView)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Interests = interestMap[out[i].SourceID]
	}
	return out, nil
}

func (s *Store) listInterestsBySource(ctx context.Context, ownerView bool) (map[int64][]domain.InterestSummary, error) {
	query := `
SELECT si.source_id, i.id, i.name, i.slug, i.visibility
FROM source_interests si
JOIN interests i ON i.id = si.interest_id`
	if !ownerView {
		query += ` WHERE i.enabled = 1 AND i.visibility = 'public'`
	}
	query += ` ORDER BY i.id ASC`

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list interests by source: %w", err)
	}
	defer rows.Close()

	result := make(map[int64][]domain.InterestSummary)
	for rows.Next() {
		var (
			sourceID int64
			summary  domain.InterestSummary
			visStr   string
		)
		if err := rows.Scan(&sourceID, &summary.ID, &summary.Name, &summary.Slug, &visStr); err != nil {
			return nil, err
		}
		summary.Visibility = domain.Visibility(visStr)
		result[sourceID] = append(result[sourceID], summary)
	}
	return result, rows.Err()
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

// CreateInterest persists a new 关注领域. Visibility defaults to private if omitted.
func (s *Store) CreateInterest(ctx context.Context, in domain.Interest, now time.Time) (domain.Interest, error) {
	if in.Visibility == "" {
		in.Visibility = domain.VisibilityPrivate
	}
	if in.SelectionMode == "" {
		in.SelectionMode = domain.SelectionModePerItem
	}
	if in.HeatMinSources <= 0 {
		in.HeatMinSources = domain.DefaultHeatMinSources
	}
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	enabledInt := boolToInt(in.Enabled)
	rssToken, err := generateRSSToken()
	if err != nil {
		return domain.Interest{}, fmt.Errorf("generate interest rss token: %w", err)
	}

	res, err := s.db.ExecContext(ctx, `
INSERT INTO interests (
	name, slug, visibility, selection_mode, selection_prompt,
	threshold_tier1, threshold_tier2, threshold_tier3, heat_min_sources, enabled, rss_token, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.Name, in.Slug, string(in.Visibility), string(in.SelectionMode), in.SelectionPrompt,
		in.ThresholdTier1, in.ThresholdTier2, in.ThresholdTier3, in.HeatMinSources, enabledInt, rssToken, ts, ts,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return domain.Interest{}, ErrConflict
		}
		return domain.Interest{}, fmt.Errorf("insert interest: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return domain.Interest{}, fmt.Errorf("interest last insert id: %w", err)
	}
	in.ID = id
	in.CreatedAt = now.In(clock.ShanghaiLocation)
	in.UpdatedAt = in.CreatedAt
	return in, nil
}

const interestSelectColumns = `
i.id, i.name, i.slug, i.visibility, i.selection_mode, i.selection_prompt,
i.threshold_tier1, i.threshold_tier2, i.threshold_tier3, i.heat_min_sources, i.enabled, i.created_at, i.updated_at`

// ListInterests returns all 关注领域 (when onlyPublicEnabled is false) or only enabled public ones.
func (s *Store) ListInterests(ctx context.Context, onlyPublicEnabled bool) ([]domain.Interest, error) {
	query := `
SELECT ` + interestSelectColumns + `
FROM interests i`
	if onlyPublicEnabled {
		query += ` WHERE i.enabled = 1 AND i.visibility = 'public'`
	}
	query += ` ORDER BY i.id ASC`

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list interests: %w", err)
	}
	defer rows.Close()

	out := []domain.Interest{}
	for rows.Next() {
		item, err := scanInterest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// UpdateInterest updates all mutable fields of a 关注领域.
func (s *Store) UpdateInterest(ctx context.Context, in domain.Interest, now time.Time) (domain.Interest, error) {
	prev, err := s.GetInterest(ctx, in.ID)
	if err != nil {
		return domain.Interest{}, err
	}
	if in.HeatMinSources <= 0 {
		in.HeatMinSources = domain.DefaultHeatMinSources
	}
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
UPDATE interests
SET name = ?, slug = ?, visibility = ?, selection_mode = ?, selection_prompt = ?,
    threshold_tier1 = ?, threshold_tier2 = ?, threshold_tier3 = ?, heat_min_sources = ?, enabled = ?, updated_at = ?
WHERE id = ?`,
		in.Name, in.Slug, string(in.Visibility), string(in.SelectionMode), in.SelectionPrompt,
		in.ThresholdTier1, in.ThresholdTier2, in.ThresholdTier3, in.HeatMinSources, boolToInt(in.Enabled), ts, in.ID,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return domain.Interest{}, ErrConflict
		}
		return domain.Interest{}, fmt.Errorf("update interest %d: %w", in.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return domain.Interest{}, err
	}
	if affected == 0 {
		return domain.Interest{}, ErrNotFound
	}
	if err := s.RebuildMaterialsFTS(ctx); err != nil {
		return domain.Interest{}, fmt.Errorf("rebuild fts after interest update: %w", err)
	}
	if prev.Visibility != in.Visibility || prev.Enabled != in.Enabled {
		if err := s.RefreshPublicDigests(ctx, now); err != nil {
			return domain.Interest{}, fmt.Errorf("refresh public digests after interest update: %w", err)
		}
	}
	return s.GetInterest(ctx, in.ID)
}

// GetInterest fetches a single 关注领域 by ID.
func (s *Store) GetInterest(ctx context.Context, id int64) (domain.Interest, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT `+interestSelectColumns+`
FROM interests i WHERE i.id = ?`, id)
	item, err := scanInterest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Interest{}, ErrNotFound
	}
	return item, err
}

// ListEnabledInterests returns enabled 关注领域 for reading pages.
// When ownerView is false (访客), SQL strictly restricts results to visibility = 'public'.
func (s *Store) ListEnabledInterests(ctx context.Context, ownerView bool) ([]domain.Interest, error) {
	query := `
SELECT ` + interestSelectColumns + `
FROM interests i
WHERE i.enabled = 1`
	if !ownerView {
		query += ` AND i.visibility = 'public'`
	}
	query += ` ORDER BY i.id ASC`

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list enabled interests: %w", err)
	}
	defer rows.Close()

	out := []domain.Interest{}
	for rows.Next() {
		item, err := scanInterest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// GetInterestBySlug loads a 关注领域 by slug with SQL-enforced visibility isolation for 访客.
func (s *Store) GetInterestBySlug(ctx context.Context, slug string, ownerView bool) (domain.Interest, error) {
	query := `
SELECT ` + interestSelectColumns + `
FROM interests i
WHERE i.slug = ?`
	if !ownerView {
		query += ` AND i.enabled = 1 AND i.visibility = 'public'`
	}
	row := s.db.QueryRowContext(ctx, query, slug)
	item, err := scanInterest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Interest{}, ErrNotFound
	}
	return item, err
}

// DeleteInterest removes a 关注领域 by ID.
func (s *Store) DeleteInterest(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM interests WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete interest %d: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	if err := s.RefreshPublicDigests(ctx, time.Now()); err != nil {
		return fmt.Errorf("refresh public digests after interest delete: %w", err)
	}
	return nil
}

type scannable interface {
	Scan(dest ...any) error
}

func scanInterest(row scannable) (domain.Interest, error) {
	var (
		it          domain.Interest
		vis, mode   string
		enabledInt  int
		createdText string
		updatedText string
	)
	if err := row.Scan(
		&it.ID, &it.Name, &it.Slug, &vis, &mode, &it.SelectionPrompt,
		&it.ThresholdTier1, &it.ThresholdTier2, &it.ThresholdTier3, &it.HeatMinSources,
		&enabledInt, &createdText, &updatedText,
	); err != nil {
		return domain.Interest{}, err
	}
	if it.HeatMinSources <= 0 {
		it.HeatMinSources = domain.DefaultHeatMinSources
	}
	it.Visibility = domain.Visibility(vis)
	it.SelectionMode = domain.SelectionMode(mode)
	it.Enabled = enabledInt != 0
	it.CreatedAt = parseTimestamp(createdText)
	it.UpdatedAt = parseTimestamp(updatedText)
	return it, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func parseTimestamp(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.In(clock.ShanghaiLocation)
}

func isUniqueConstraint(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unique")
}

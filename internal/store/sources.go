package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

// CreateSource persists a new 信源 and mounts it to the requested 关注领域 IDs.
func (s *Store) CreateSource(ctx context.Context, in domain.Source, now time.Time) (domain.Source, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Source{}, fmt.Errorf("begin create source: %w", err)
	}
	defer tx.Rollback()

	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `
INSERT INTO sources (name, kind, url, tier, enabled, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
		in.Name, string(in.Kind), in.URL, int(in.Tier), boolToInt(in.Enabled), ts, ts,
	)
	if err != nil {
		return domain.Source{}, fmt.Errorf("insert source: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return domain.Source{}, err
	}

	ids := dedupInt64(in.InterestIDs)
	if err := replaceSourceInterestsTx(ctx, tx, id, ids); err != nil {
		return domain.Source{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.Source{}, fmt.Errorf("commit create source: %w", err)
	}

	return s.GetSource(ctx, id)
}

// GetSource loads a single 信源 along with its mounted 关注领域 IDs.
func (s *Store) GetSource(ctx context.Context, id int64) (domain.Source, error) {
	var (
		src         domain.Source
		kindStr     string
		tierInt     int
		enabledInt  int
		createdText string
		updatedText string
	)
	err := s.db.QueryRowContext(ctx, `
SELECT id, name, kind, url, tier, enabled, created_at, updated_at
FROM sources WHERE id = ?`, id).Scan(
		&src.ID, &src.Name, &kindStr, &src.URL, &tierInt, &enabledInt, &createdText, &updatedText,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Source{}, ErrNotFound
	}
	if err != nil {
		return domain.Source{}, fmt.Errorf("get source %d: %w", id, err)
	}
	src.Kind = domain.SourceKind(kindStr)
	src.Tier = domain.SourceTier(tierInt)
	src.Enabled = enabledInt != 0
	src.CreatedAt = parseTimestamp(createdText)
	src.UpdatedAt = parseTimestamp(updatedText)

	ids, err := s.listSourceInterestIDs(ctx, id)
	if err != nil {
		return domain.Source{}, err
	}
	src.InterestIDs = ids
	return src, nil
}

// ListSources returns all configured 信源 along with their mounted 关注领域 IDs.
func (s *Store) ListSources(ctx context.Context) ([]domain.Source, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, name, kind, url, tier, enabled, created_at, updated_at
FROM sources ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	defer rows.Close()

	out := []domain.Source{}
	for rows.Next() {
		var (
			src         domain.Source
			kindStr     string
			tierInt     int
			enabledInt  int
			createdText string
			updatedText string
		)
		if err := rows.Scan(
			&src.ID, &src.Name, &kindStr, &src.URL, &tierInt, &enabledInt, &createdText, &updatedText,
		); err != nil {
			return nil, err
		}
		src.Kind = domain.SourceKind(kindStr)
		src.Tier = domain.SourceTier(tierInt)
		src.Enabled = enabledInt != 0
		src.CreatedAt = parseTimestamp(createdText)
		src.UpdatedAt = parseTimestamp(updatedText)
		out = append(out, src)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for i := range out {
		ids, err := s.listSourceInterestIDs(ctx, out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i].InterestIDs = ids
	}
	return out, nil
}

// UpdateSource updates a 信源 and replaces its mounted 关注领域 list atomically.
func (s *Store) UpdateSource(ctx context.Context, in domain.Source, now time.Time) (domain.Source, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Source{}, fmt.Errorf("begin update source: %w", err)
	}
	defer tx.Rollback()

	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `
UPDATE sources
SET name = ?, kind = ?, url = ?, tier = ?, enabled = ?, updated_at = ?
WHERE id = ?`,
		in.Name, string(in.Kind), in.URL, int(in.Tier), boolToInt(in.Enabled), ts, in.ID,
	)
	if err != nil {
		return domain.Source{}, fmt.Errorf("update source %d: %w", in.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return domain.Source{}, err
	}
	if affected == 0 {
		return domain.Source{}, ErrNotFound
	}

	if err := replaceSourceInterestsTx(ctx, tx, in.ID, dedupInt64(in.InterestIDs)); err != nil {
		return domain.Source{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.Source{}, fmt.Errorf("commit update source: %w", err)
	}
	return s.GetSource(ctx, in.ID)
}

// DeleteSource deletes a 信源 by ID.
func (s *Store) DeleteSource(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sources WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete source %d: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) listSourceInterestIDs(ctx context.Context, sourceID int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT interest_id FROM source_interests WHERE source_id = ? ORDER BY interest_id ASC`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("list source_interests for %d: %w", sourceID, err)
	}
	defer rows.Close()

	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func replaceSourceInterestsTx(ctx context.Context, tx *sql.Tx, sourceID int64, interestIDs []int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM source_interests WHERE source_id = ?`, sourceID); err != nil {
		return fmt.Errorf("clear source_interests: %w", err)
	}
	for _, iid := range interestIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO source_interests (source_id, interest_id) VALUES (?, ?)`, sourceID, iid); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "foreign key") {
				return fmt.Errorf("%w: interest %d", ErrNotFound, iid)
			}
			return fmt.Errorf("mount source %d to interest %d: %w", sourceID, iid, err)
		}
	}
	return nil
}

func dedupInt64(in []int64) []int64 {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(in))
	out := make([]int64, 0, len(in))
	for _, v := range in {
		if v <= 0 {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

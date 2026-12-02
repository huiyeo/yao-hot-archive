package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

const sourceColumns = `
id, name, kind, url, tier, enabled,
fetch_interval_minutes, daily_limit, config_json, push_token,
last_collected_at, last_inserted_count, last_error,
created_at, updated_at`

func prepareSourceWrite(in domain.Source) (interval, dailyLimit int, cfgJSON string, err error) {
	cfgJSON, err = marshalSourceConfig(in.Config)
	if err != nil {
		return 0, 0, "", err
	}
	interval = in.FetchIntervalMinutes
	if interval <= 0 {
		interval = domain.DefaultSourceFetchIntervalMinutes
	}
	dailyLimit = in.DailyLimit
	if dailyLimit <= 0 {
		dailyLimit = domain.DefaultSourceDailyLimit
	}
	return interval, dailyLimit, cfgJSON, nil
}

// CreateSource persists a new 信源 and mounts it to the requested 关注领域 IDs.
func (s *Store) CreateSource(ctx context.Context, in domain.Source, now time.Time) (domain.Source, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Source{}, fmt.Errorf("begin create source: %w", err)
	}
	defer tx.Rollback()

	interval, dailyLimit, cfgJSON, err := prepareSourceWrite(in)
	if err != nil {
		return domain.Source{}, err
	}

	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `
INSERT INTO sources (
	name, kind, url, tier, enabled,
	fetch_interval_minutes, daily_limit, config_json, push_token,
	created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.Name, string(in.Kind), in.URL, int(in.Tier), boolToInt(in.Enabled),
		interval, dailyLimit, cfgJSON, in.PushToken,
		ts, ts,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return domain.Source{}, ErrConflict
		}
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
	row := s.db.QueryRowContext(ctx, `SELECT `+sourceColumns+` FROM sources WHERE id = ?`, id)
	src, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Source{}, ErrNotFound
	}
	if err != nil {
		return domain.Source{}, fmt.Errorf("get source %d: %w", id, err)
	}

	ids, err := s.listSourceInterestIDs(ctx, id)
	if err != nil {
		return domain.Source{}, err
	}
	src.InterestIDs = ids
	return src, nil
}

// ListSources returns all configured 信源 along with their mounted 关注领域 IDs.
func (s *Store) ListSources(ctx context.Context) ([]domain.Source, error) {
	return s.querySources(ctx, `SELECT `+sourceColumns+` FROM sources ORDER BY id ASC`)
}

// ListEnabledPushSources returns all enabled 外部推送 信源.
func (s *Store) ListEnabledPushSources(ctx context.Context) ([]domain.Source, error) {
	return s.querySources(ctx, `SELECT `+sourceColumns+` FROM sources WHERE kind = 'push' AND enabled = 1 ORDER BY id ASC`)
}

func (s *Store) querySources(ctx context.Context, query string, args ...any) ([]domain.Source, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	defer rows.Close()

	out := []domain.Source{}
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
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

func scanSource(row scannable) (domain.Source, error) {
	var (
		src              domain.Source
		kindStr          string
		tierInt          int
		enabledInt       int
		cfgJSON          string
		lastCollectedStr string
		createdText      string
		updatedText      string
	)
	if err := row.Scan(
		&src.ID, &src.Name, &kindStr, &src.URL, &tierInt, &enabledInt,
		&src.FetchIntervalMinutes, &src.DailyLimit, &cfgJSON, &src.PushToken,
		&lastCollectedStr, &src.LastInsertedCount, &src.LastError,
		&createdText, &updatedText,
	); err != nil {
		return domain.Source{}, err
	}
	src.Kind = domain.SourceKind(kindStr)
	src.Tier = domain.SourceTier(tierInt)
	src.Enabled = enabledInt != 0
	if cfgJSON != "" && cfgJSON != "{}" {
		if err := json.Unmarshal([]byte(cfgJSON), &src.Config); err != nil {
			return domain.Source{}, fmt.Errorf("unmarshal source config for %d: %w", src.ID, err)
		}
	}
	if lastCollectedStr != "" {
		if t := parseTimestamp(lastCollectedStr); !t.IsZero() {
			src.LastCollectedAt = &t
		}
	}
	src.CreatedAt = parseTimestamp(createdText)
	src.UpdatedAt = parseTimestamp(updatedText)
	return src, nil
}

// UpdateSource updates a 信源 and replaces its mounted 关注领域 list atomically.
func (s *Store) UpdateSource(ctx context.Context, in domain.Source, now time.Time) (domain.Source, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Source{}, fmt.Errorf("begin update source: %w", err)
	}
	defer tx.Rollback()

	interval, dailyLimit, cfgJSON, err := prepareSourceWrite(in)
	if err != nil {
		return domain.Source{}, err
	}

	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `
UPDATE sources
SET name = ?, kind = ?, url = ?, tier = ?, enabled = ?,
    fetch_interval_minutes = ?, daily_limit = ?, config_json = ?, push_token = ?,
    updated_at = ?
WHERE id = ?`,
		in.Name, string(in.Kind), in.URL, int(in.Tier), boolToInt(in.Enabled),
		interval, dailyLimit, cfgJSON, in.PushToken,
		ts, in.ID,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return domain.Source{}, ErrConflict
		}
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

// RecordSourceRun updates the latest collection timestamp, inserted count, and error message for a 信源.
func (s *Store) RecordSourceRun(ctx context.Context, sourceID int64, collectedAt time.Time, insertedCount int, lastErr string) error {
	ts := collectedAt.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
UPDATE sources
SET last_collected_at = ?, last_inserted_count = ?, last_error = ?
WHERE id = ?`,
		ts, insertedCount, strings.TrimSpace(lastErr), sourceID,
	)
	if err != nil {
		return fmt.Errorf("record source run %d: %w", sourceID, err)
	}
	return nil
}

func marshalSourceConfig(cfg domain.SourceConfig) (string, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("marshal source config: %w", err)
	}
	return string(raw), nil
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

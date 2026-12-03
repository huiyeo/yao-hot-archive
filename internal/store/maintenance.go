package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

const (
	// MaterialExpiryAge is the 72-hour window after which unprocessed 资料 become 过期资料.
	MaterialExpiryAge = 72 * time.Hour
	// MaterialBodyRetentionAge is the 30-day window after which unselected, non-hot 资料 have their body cleared (ADR-0006).
	MaterialBodyRetentionAge = 30 * 24 * time.Hour
)

// MarkExpiredMaterials scans 资料 collected more than 72 hours before now that have not
// completed selection/writing (unprocessed, only prescreened, or holding pending/scored
// selections) and marks them as 过期资料.
// Materials that are already selected, rejected, deduped, manual-locked, or belonging to a
// qualified-hot 事件 are never expired.
// Expired materials retain their original title and metadata for browsing on /materials,
// but never enter paid model processing, selection, or daily digests.
func (s *Store) MarkExpiredMaterials(ctx context.Context, now time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT m.id, m.collected_at
FROM materials m
WHERE m.expired_at = ''
  AND NOT EXISTS (
    SELECT 1 FROM material_selections ms
    WHERE ms.material_id = m.id
      AND (ms.selected = 1 OR ms.status IN ('selected', 'rejected', 'deduped', 'failed') OR ms.manual_locked = 1)
  )
  AND NOT EXISTS (
    SELECT 1
    FROM event_materials em
    JOIN events e ON e.id = em.event_id
    WHERE em.material_id = m.id
      AND (
        e.qualified_hot = 1
        OR EXISTS (SELECT 1 FROM event_heat_qualifications q WHERE q.event_id = e.id)
      )
  )
  AND (
    NOT EXISTS (SELECT 1 FROM material_prescreens p WHERE p.material_id = m.id)
    OR EXISTS (
      SELECT 1 FROM material_selections ms
      WHERE ms.material_id = m.id
        AND ms.manual_locked = 0
        AND ms.status IN ('pending', 'scored')
    )
    OR EXISTS (
      SELECT 1 FROM material_prescreens p
      WHERE p.material_id = m.id AND p.verdict = 'PASS'
    )
    OR EXISTS (
      SELECT 1
      FROM source_interests si
      JOIN interests i ON i.id = si.interest_id
      WHERE si.source_id = m.source_id
        AND i.enabled = 1
        AND i.selection_mode = 'per_item'
        AND NOT EXISTS (
          SELECT 1 FROM material_prescreens p
          WHERE p.material_id = m.id AND p.interest_id = i.id
        )
    )
  )
ORDER BY m.id ASC`)
	if err != nil {
		return 0, fmt.Errorf("query candidate expired materials: %w", err)
	}

	var toExpire []int64
	for rows.Next() {
		var (
			id     int64
			colStr string
		)
		if err := rows.Scan(&id, &colStr); err != nil {
			rows.Close()
			return 0, err
		}
		collectedAt := parseTimestamp(colStr)
		if collectedAt.IsZero() {
			continue
		}
		if now.Sub(collectedAt) > MaterialExpiryAge {
			toExpire = append(toExpire, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	if len(toExpire) == 0 {
		return 0, nil
	}

	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin mark expired materials: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	expiredCount := 0
	for _, id := range toExpire {
		res, err := tx.ExecContext(ctx, `
UPDATE materials
SET expired_at = ?
WHERE id = ? AND expired_at = ''`, ts, id)
		if err != nil {
			return 0, fmt.Errorf("mark material %d expired: %w", id, err)
		}
		if affected, err := res.RowsAffected(); err == nil && affected > 0 {
			expiredCount++
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit mark expired materials: %w", err)
	}
	return expiredCount, nil
}

// CleanStaleUnselectedBodies clears body text (and removes body text from FTS5) for 资料
// collected at least 30 days before now that were never 精选 and never belong to any
// qualified-hot 事件 (ADR-0006). Title, URL, metadata, and embedding vectors are preserved.
func (s *Store) CleanStaleUnselectedBodies(ctx context.Context, now time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT m.id, m.collected_at
FROM materials m
WHERE m.body_cleaned_at = ''
  AND NOT EXISTS (
    SELECT 1 FROM material_selections ms
    WHERE ms.material_id = m.id
      AND (ms.selected = 1 OR ms.status = 'selected')
  )
  AND NOT EXISTS (
    SELECT 1
    FROM event_materials em
    JOIN events e ON e.id = em.event_id
    WHERE em.material_id = m.id
      AND (
        e.qualified_hot = 1
        OR EXISTS (SELECT 1 FROM event_heat_qualifications q WHERE q.event_id = e.id)
      )
  )
ORDER BY m.id ASC`)
	if err != nil {
		return 0, fmt.Errorf("query candidate body cleanup materials: %w", err)
	}

	var toClean []int64
	for rows.Next() {
		var (
			id     int64
			colStr string
		)
		if err := rows.Scan(&id, &colStr); err != nil {
			rows.Close()
			return 0, err
		}
		collectedAt := parseTimestamp(colStr)
		if collectedAt.IsZero() {
			continue
		}
		if now.Sub(collectedAt) >= MaterialBodyRetentionAge {
			toClean = append(toClean, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	if len(toClean) == 0 {
		return 0, nil
	}

	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin clean stale bodies: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cleanedIDs := make([]int64, 0, len(toClean))
	for _, id := range toClean {
		res, err := tx.ExecContext(ctx, `
UPDATE materials
SET body = '', body_cleaned_at = ?
WHERE id = ? AND body_cleaned_at = ''`, ts, id)
		if err != nil {
			return 0, fmt.Errorf("clean body for material %d: %w", id, err)
		}
		if affected, err := res.RowsAffected(); err == nil && affected > 0 {
			cleanedIDs = append(cleanedIDs, id)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit clean stale bodies: %w", err)
	}

	for _, id := range cleanedIDs {
		if err := s.SyncMaterialFTS(ctx, id); err != nil {
			return len(cleanedIDs), fmt.Errorf("sync fts after body cleanup for material %d: %w", id, err)
		}
	}
	return len(cleanedIDs), nil
}

// RecordJobRun persists one operational task execution log and returns the stored row.
func (s *Store) RecordJobRun(ctx context.Context, run domain.JobRunLog) (domain.JobRunLog, error) {
	if !run.JobType.Valid() {
		return domain.JobRunLog{}, fmt.Errorf("%w: invalid job_type %q", ErrInvalidOperation, run.JobType)
	}
	if run.TriggerMode != domain.JobTriggerManual {
		run.TriggerMode = domain.JobTriggerScheduled
	}
	if run.Status == "" {
		run.Status = domain.JobRunStatusSuccess
	}
	startedTS := run.StartedAt.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	finishedTS := run.FinishedAt.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	if run.DurationMS < 0 {
		run.DurationMS = 0
	}

	res, err := s.db.ExecContext(ctx, `
INSERT INTO job_run_logs (
	job_type, trigger_mode, status, started_at, finished_at, duration_ms, processed_count, detail, error_summary
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		string(run.JobType), string(run.TriggerMode), string(run.Status),
		startedTS, finishedTS, run.DurationMS, run.ProcessedCount,
		strings.TrimSpace(run.Detail), strings.TrimSpace(run.ErrorSummary),
	)
	if err != nil {
		return domain.JobRunLog{}, fmt.Errorf("insert job_run_logs: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return domain.JobRunLog{}, err
	}
	run.ID = id
	run.JobLabel = run.JobType.Label()
	run.StartedAt = run.StartedAt.In(clock.ShanghaiLocation)
	run.FinishedAt = run.FinishedAt.In(clock.ShanghaiLocation)
	return run, nil
}

// ListJobRuns returns recent job execution records ordered newest first.
// If jobType is non-empty, only records matching that JobType are returned.
func (s *Store) ListJobRuns(ctx context.Context, jobType domain.JobType, limit int) ([]domain.JobRunLog, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		rows *sql.Rows
		err  error
	)
	if jobType != "" {
		if !jobType.Valid() {
			return nil, fmt.Errorf("%w: invalid job_type %q", ErrInvalidOperation, jobType)
		}
		rows, err = s.db.QueryContext(ctx, `
SELECT id, job_type, trigger_mode, status, started_at, finished_at, duration_ms, processed_count, detail, error_summary
FROM job_run_logs
WHERE job_type = ?
ORDER BY id DESC
LIMIT ?`, string(jobType), limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
SELECT id, job_type, trigger_mode, status, started_at, finished_at, duration_ms, processed_count, detail, error_summary
FROM job_run_logs
ORDER BY id DESC
LIMIT ?`, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list job_run_logs: %w", err)
	}
	defer rows.Close()

	out := []domain.JobRunLog{}
	for rows.Next() {
		var (
			rec        domain.JobRunLog
			jt, tm, st string
			startStr   string
			endStr     string
		)
		if err := rows.Scan(
			&rec.ID, &jt, &tm, &st,
			&startStr, &endStr, &rec.DurationMS, &rec.ProcessedCount, &rec.Detail, &rec.ErrorSummary,
		); err != nil {
			return nil, err
		}
		rec.JobType = domain.JobType(jt)
		rec.JobLabel = rec.JobType.Label()
		rec.TriggerMode = domain.JobTriggerMode(tm)
		rec.Status = domain.JobRunStatus(st)
		rec.StartedAt = parseTimestamp(startStr)
		rec.FinishedAt = parseTimestamp(endStr)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// HasScheduledJobRunOnDate reports whether a scheduled run for jobType already executed
// on the given Asia/Shanghai calendar date ("YYYY-MM-DD").
func (s *Store) HasScheduledJobRunOnDate(ctx context.Context, jobType domain.JobType, datePrefix string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(1)
FROM job_run_logs
WHERE job_type = ?
  AND trigger_mode = 'scheduled'
  AND substr(started_at, 1, 10) = ?`, string(jobType), datePrefix).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("check scheduled job run %s on %s: %w", jobType, datePrefix, err)
	}
	return count > 0, nil
}

// LastScheduledJobRunAt returns the most recent scheduled run start timestamp for jobType, if any.
func (s *Store) LastScheduledJobRunAt(ctx context.Context, jobType domain.JobType) (*time.Time, error) {
	var startStr string
	err := s.db.QueryRowContext(ctx, `
SELECT started_at
FROM job_run_logs
WHERE job_type = ?
  AND trigger_mode = 'scheduled'
ORDER BY id DESC
LIMIT 1`, string(jobType)).Scan(&startStr)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query last scheduled run for %s: %w", jobType, err)
	}
	t := parseTimestamp(startStr)
	if t.IsZero() {
		return nil, nil
	}
	return &t, nil
}

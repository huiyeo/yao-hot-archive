package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

// PendingMaterial holds a 资料 and its enabled per_item 关注领域 waiting for pipeline work.
type PendingMaterial struct {
	Material         domain.Material
	PerItemInterests []domain.Interest
}

// ListPendingPerItemMaterials returns a bounded batch of 资料 (with id > afterID) mounted to at least
// one enabled per_item 关注领域 that still needs prescreening, blind scoring, or Chinese writing.
func (s *Store) ListPendingPerItemMaterials(ctx context.Context, afterID int64, limit int) ([]PendingMaterial, error) {
	if limit <= 0 {
		limit = 100
	}

	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT `+materialSelectColumns+`
FROM materials m
JOIN sources src ON src.id = m.source_id
JOIN source_interests si ON si.source_id = m.source_id
JOIN interests i ON i.id = si.interest_id
WHERE m.id > ?
  AND m.expired_at = ''
  AND i.enabled = 1
  AND i.selection_mode = 'per_item'
  AND NOT EXISTS (
    SELECT 1 FROM material_selections ms
    WHERE ms.material_id = m.id
      AND ms.interest_id = i.id
      AND ms.manual_locked = 1
  )
  AND (
    NOT EXISTS (
      SELECT 1 FROM material_prescreens p
      WHERE p.material_id = m.id AND p.interest_id = i.id
    )
    OR EXISTS (
      SELECT 1 FROM material_selections sel
      WHERE sel.material_id = m.id
        AND sel.interest_id = i.id
        AND sel.manual_locked = 0
        AND sel.status IN ('pending', 'scored')
    )
  )
ORDER BY m.id ASC
LIMIT ?`, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("list pending per_item materials: %w", err)
	}
	defer rows.Close()

	mats := []domain.Material{}
	for rows.Next() {
		m, err := scanMaterial(rows)
		if err != nil {
			return nil, err
		}
		mats = append(mats, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]PendingMaterial, 0, len(mats))
	for _, mat := range mats {
		interests, err := s.listEnabledPerItemInterestsForSource(ctx, mat.SourceID)
		if err != nil {
			return nil, err
		}
		if len(interests) == 0 {
			continue
		}
		out = append(out, PendingMaterial{
			Material:         mat,
			PerItemInterests: interests,
		})
	}
	return out, nil
}

func (s *Store) listEnabledPerItemInterestsForSource(ctx context.Context, sourceID int64) ([]domain.Interest, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+interestSelectColumns+`
FROM source_interests si
JOIN interests i ON i.id = si.interest_id
WHERE si.source_id = ?
  AND i.enabled = 1
  AND i.selection_mode = 'per_item'
ORDER BY i.id ASC`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("list per_item interests for source %d: %w", sourceID, err)
	}
	defer rows.Close()

	out := []domain.Interest{}
	for rows.Next() {
		it, err := scanInterest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// SavePrescreenResults persists 预筛 verdicts for one 资料 and initializes pending selection rows for PASS verdicts.
func (s *Store) SavePrescreenResults(ctx context.Context, materialID int64, records []domain.PrescreenRecord, now time.Time) error {
	if len(records) == 0 {
		return nil
	}
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin save prescreens: %w", err)
	}
	defer tx.Rollback()

	if err := savePrescreenRecordsTx(ctx, tx, materialID, records, ts); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit prescreens: %w", err)
	}
	return nil
}

func isSelectionManualLockedTx(ctx context.Context, tx *sql.Tx, materialID, interestID int64) (bool, error) {
	var locked int
	err := tx.QueryRowContext(ctx, `
SELECT manual_locked FROM material_selections WHERE material_id = ? AND interest_id = ?`,
		materialID, interestID,
	).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check selection manual lock (%d,%d): %w", materialID, interestID, err)
	}
	return locked != 0, nil
}

func savePrescreenRecordsTx(ctx context.Context, tx *sql.Tx, materialID int64, records []domain.PrescreenRecord, ts string) error {
	for _, rec := range records {
		if !rec.Verdict.Valid() {
			return fmt.Errorf("invalid prescreen verdict %q", rec.Verdict)
		}
		locked, err := isSelectionManualLockedTx(ctx, tx, materialID, rec.InterestID)
		if err != nil {
			return err
		}
		if locked {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO material_prescreens (material_id, interest_id, verdict, reason, created_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(material_id, interest_id) DO UPDATE SET
	verdict = excluded.verdict,
	reason = excluded.reason`,
			materialID, rec.InterestID, string(rec.Verdict), rec.Reason, ts,
		); err != nil {
			return fmt.Errorf("upsert prescreen (%d,%d): %w", materialID, rec.InterestID, err)
		}

		if rec.Verdict == domain.PrescreenPass {
			if _, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO material_selections (
	material_id, interest_id, status, created_at, updated_at
) VALUES (?, ?, 'pending', ?, ?)`,
				materialID, rec.InterestID, ts, ts,
			); err != nil {
				return fmt.Errorf("init selection (%d,%d): %w", materialID, rec.InterestID, err)
			}
		}
	}
	return nil
}

// GetSelection loads a single (material_id, interest_id) evaluation record.
func (s *Store) GetSelection(ctx context.Context, materialID, interestID int64) (domain.MaterialSelection, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT `+selectionSelectColumns+`
FROM material_selections sel
JOIN interests i ON i.id = sel.interest_id
WHERE sel.material_id = ? AND sel.interest_id = ?`, materialID, interestID)
	rec, err := scanMaterialSelection(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MaterialSelection{}, ErrNotFound
	}
	return rec, err
}

// SaveScoreAttempt persists either blind scoring attempt 1 or 2.
// Once both scores exist, it applies the exact rule: score1 + score2 >= 2 * threshold.
// Records locked by 人工修正 are never overwritten.
func (s *Store) SaveScoreAttempt(
	ctx context.Context,
	materialID, interestID int64,
	attempt, score int,
	reason string,
	threshold int,
	now time.Time,
) (domain.MaterialSelection, error) {
	if attempt != 1 && attempt != 2 {
		return domain.MaterialSelection{}, fmt.Errorf("invalid score attempt %d", attempt)
	}
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MaterialSelection{}, fmt.Errorf("begin save score: %w", err)
	}
	defer tx.Rollback()

	locked, err := isSelectionManualLockedTx(ctx, tx, materialID, interestID)
	if err != nil {
		return domain.MaterialSelection{}, err
	}
	if locked {
		_ = tx.Rollback()
		return s.GetSelection(ctx, materialID, interestID)
	}

	if _, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO material_selections (
	material_id, interest_id, status, created_at, updated_at
) VALUES (?, ?, 'pending', ?, ?)`,
		materialID, interestID, ts, ts,
	); err != nil {
		return domain.MaterialSelection{}, fmt.Errorf("ensure selection row: %w", err)
	}

	if attempt == 1 {
		if _, err := tx.ExecContext(ctx, `
UPDATE material_selections
SET score1 = ?, score1_reason = ?, updated_at = ?
WHERE material_id = ? AND interest_id = ? AND manual_locked = 0`,
			score, reason, ts, materialID, interestID,
		); err != nil {
			return domain.MaterialSelection{}, fmt.Errorf("update score1: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
UPDATE material_selections
SET score2 = ?, score2_reason = ?, updated_at = ?
WHERE material_id = ? AND interest_id = ? AND manual_locked = 0`,
			score, reason, ts, materialID, interestID,
		); err != nil {
			return domain.MaterialSelection{}, fmt.Errorf("update score2: %w", err)
		}
	}

	var s1, s2 sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
SELECT score1, score2 FROM material_selections WHERE material_id = ? AND interest_id = ?`,
		materialID, interestID,
	).Scan(&s1, &s2); err != nil {
		return domain.MaterialSelection{}, fmt.Errorf("read scores in tx: %w", err)
	}

	if s1.Valid && s2.Valid {
		sum := int(s1.Int64 + s2.Int64)
		avg := float64(sum) / 2.0
		nextStatus := string(domain.SelectionStatusRejected)
		if sum >= 2*threshold {
			nextStatus = string(domain.SelectionStatusScored)
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE material_selections
SET average_score = ?, threshold_applied = ?, selected = 0, status = ?, updated_at = ?
WHERE material_id = ? AND interest_id = ? AND manual_locked = 0`,
			avg, threshold, nextStatus, ts, materialID, interestID,
		); err != nil {
			return domain.MaterialSelection{}, fmt.Errorf("finalize score evaluation: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return domain.MaterialSelection{}, fmt.Errorf("commit score attempt: %w", err)
	}
	return s.GetSelection(ctx, materialID, interestID)
}

// SaveSelectionWriting stores the generated Chinese title, answer-first summary, and selection reason,
// promoting the record to an active 精选 (selected=1, status='selected').
// Records locked by 人工修正 are never overwritten.
func (s *Store) SaveSelectionWriting(
	ctx context.Context,
	materialID, interestID int64,
	zhTitle, zhSummary, selectionReason string,
	now time.Time,
) (domain.MaterialSelection, error) {
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
UPDATE material_selections
SET zh_title = ?, zh_summary = ?, selection_reason = ?, last_error = '', selected = 1, status = 'selected', updated_at = ?
WHERE material_id = ? AND interest_id = ? AND manual_locked = 0`,
		zhTitle, zhSummary, selectionReason, ts, materialID, interestID,
	)
	if err != nil {
		return domain.MaterialSelection{}, fmt.Errorf("save selection writing (%d,%d): %w", materialID, interestID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return domain.MaterialSelection{}, err
	}
	if affected == 0 {
		// Return the existing locked selection untouched instead of failing or overwriting.
		return s.GetSelection(ctx, materialID, interestID)
	}
	if err := s.SyncMaterialFTS(ctx, materialID); err != nil {
		return domain.MaterialSelection{}, fmt.Errorf("sync material %d fts after writing: %w", materialID, err)
	}
	return s.GetSelection(ctx, materialID, interestID)
}

// RecordSelectionFailure transitions a (material_id, interest_id) selection to terminal 'failed' status
// so invalid/poison-pill model outputs do not infinitely re-bill or starve newer materials.
// Records locked by 人工修正 are never overwritten.
func (s *Store) RecordSelectionFailure(ctx context.Context, materialID, interestID int64, errMsg string, now time.Time) error {
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
UPDATE material_selections
SET selected = 0, status = 'failed', last_error = ?, updated_at = ?
WHERE material_id = ? AND interest_id = ? AND manual_locked = 0`,
		errMsg, ts, materialID, interestID,
	)
	if err != nil {
		return fmt.Errorf("record selection failure (%d,%d): %w", materialID, interestID, err)
	}
	return nil
}

// MarkSelectionDeduped transitions a pending (material_id, interest_id) selection to 'deduped'
// when the same global 事件 already has a 精选 in this 关注领域 and the new 资料 is SAME_OCCURRENCE.
// Records locked by 人工修正 are never overwritten.
func (s *Store) MarkSelectionDeduped(ctx context.Context, materialID, interestID int64, reason string, now time.Time) error {
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
UPDATE material_selections
SET selected = 0, status = 'deduped', selection_reason = ?, last_error = '', updated_at = ?
WHERE material_id = ? AND interest_id = ? AND manual_locked = 0`,
		reason, ts, materialID, interestID,
	)
	if err != nil {
		return fmt.Errorf("mark selection deduped (%d,%d): %w", materialID, interestID, err)
	}
	return nil
}

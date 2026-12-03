package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

// ManualSelectionCorrectionInput specifies a 站主 人工修正 to a 资料's score or 精选 status
// within a single 关注领域.
type ManualSelectionCorrectionInput struct {
	MaterialID int64
	InterestID int64
	Action     domain.ManualSelectionAction
	Score      *float64
	Note       string
	Now        time.Time
}

// MoveMaterialEventInput specifies moving one 资料 into another existing global 事件.
type MoveMaterialEventInput struct {
	MaterialID    int64
	TargetEventID int64
	Relation      domain.EventRelation
	Note          string
	Now           time.Time
}

// SplitMaterialEventInput specifies splitting one 资料 out into a standalone new global 事件.
type SplitMaterialEventInput struct {
	MaterialID int64
	Title      string
	Note       string
	Now        time.Time
}

type correctionLogEntry struct {
	TargetType domain.ManualCorrectionTarget
	Action     domain.ManualCorrectionAction
	MaterialID *int64
	InterestID *int64
	EventID    *int64
	Detail     string
	Note       string
	CreatedTS  string
}

// CorrectMaterialSelection persists a 站主 人工修正 for a (资料, 关注领域) selection,
// creates the selection row if missing, fills fallback title/summary when promoted without
// prior Chinese writing, enables the non-overwritable manual_locked flag, and logs the action.
func (s *Store) CorrectMaterialSelection(ctx context.Context, in ManualSelectionCorrectionInput) (domain.MaterialSelection, error) {
	if in.MaterialID <= 0 || in.InterestID <= 0 {
		return domain.MaterialSelection{}, fmt.Errorf("%w: material_id and interest_id are required", ErrInvalidOperation)
	}
	if !in.Action.Valid() {
		return domain.MaterialSelection{}, fmt.Errorf("%w: invalid action %q", ErrInvalidOperation, in.Action)
	}
	if in.Score != nil && (math.IsNaN(*in.Score) || math.IsInf(*in.Score, 0) || *in.Score < 0 || *in.Score > 100) {
		return domain.MaterialSelection{}, fmt.Errorf("%w: score must be between 0 and 100", ErrInvalidOperation)
	}
	if in.Action == domain.ManualSelectionSetScore && in.Score == nil {
		return domain.MaterialSelection{}, fmt.Errorf("%w: score is required when action is score", ErrInvalidOperation)
	}

	mat, err := s.GetMaterial(ctx, in.MaterialID)
	if err != nil {
		return domain.MaterialSelection{}, err
	}
	interest, err := s.GetInterest(ctx, in.InterestID)
	if err != nil {
		return domain.MaterialSelection{}, err
	}

	threshold := interest.ThresholdForTier(mat.SourceTier)
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	note := strings.TrimSpace(in.Note)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MaterialSelection{}, fmt.Errorf("begin manual selection correction: %w", err)
	}
	defer tx.Rollback()

	var (
		exists       bool
		curAvg       float64
		curManualSc  sql.NullFloat64
		curZhTitle   string
		curZhSummary string
		curReason    string
	)
	err = tx.QueryRowContext(ctx, `
SELECT average_score, manual_score, zh_title, zh_summary, selection_reason
FROM material_selections
WHERE material_id = ? AND interest_id = ?`, in.MaterialID, in.InterestID).Scan(
		&curAvg, &curManualSc, &curZhTitle, &curZhSummary, &curReason,
	)
	if err == nil {
		exists = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return domain.MaterialSelection{}, fmt.Errorf("load existing selection (%d,%d): %w", in.MaterialID, in.InterestID, err)
	}

	nextAvg := curAvg
	nextManualScore := curManualSc
	if in.Score != nil {
		nextAvg = *in.Score
		nextManualScore = sql.NullFloat64{Float64: *in.Score, Valid: true}
	}

	var nextSelected bool
	var nextStatus domain.SelectionStatus
	switch in.Action {
	case domain.ManualSelectionSetScore:
		nextSelected = nextAvg >= float64(threshold)
		if nextSelected {
			nextStatus = domain.SelectionStatusSelected
		} else {
			nextStatus = domain.SelectionStatusRejected
		}
	case domain.ManualSelectionForceSelect:
		nextSelected = true
		nextStatus = domain.SelectionStatusSelected
	case domain.ManualSelectionForceExclude:
		nextSelected = false
		nextStatus = domain.SelectionStatusRejected
	}

	nextTitle := strings.TrimSpace(curZhTitle)
	nextSummary := strings.TrimSpace(curZhSummary)
	nextReason := strings.TrimSpace(curReason)

	if nextSelected {
		if nextTitle == "" {
			nextTitle = strings.TrimSpace(mat.Title)
		}
		if nextSummary == "" {
			nextSummary = excerptText(mat.Body, 160)
			if nextSummary == "" {
				nextSummary = nextTitle
			}
		}
		if nextReason == "" {
			if note != "" {
				nextReason = "站主人工修正：" + note
			} else {
				nextReason = "站主人工修正设为精选"
			}
		}
	}

	if exists {
		if _, err := tx.ExecContext(ctx, `
UPDATE material_selections
SET average_score = ?, threshold_applied = ?, selected = ?,
    zh_title = ?, zh_summary = ?, selection_reason = ?,
    last_error = '', status = ?,
    manual_locked = 1, manual_decision = ?, manual_score = ?, manual_note = ?, manual_updated_at = ?,
    updated_at = ?
WHERE material_id = ? AND interest_id = ?`,
			nextAvg, threshold, boolToInt(nextSelected),
			nextTitle, nextSummary, nextReason,
			string(nextStatus),
			string(in.Action), nextManualScore, note, nowTS,
			nowTS, in.MaterialID, in.InterestID,
		); err != nil {
			return domain.MaterialSelection{}, fmt.Errorf("update manual selection (%d,%d): %w", in.MaterialID, in.InterestID, err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO material_selections (
	material_id, interest_id, average_score, threshold_applied, selected,
	zh_title, zh_summary, selection_reason, last_error, status,
	manual_locked, manual_decision, manual_score, manual_note, manual_updated_at,
	created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?, 1, ?, ?, ?, ?, ?, ?)`,
			in.MaterialID, in.InterestID, nextAvg, threshold, boolToInt(nextSelected),
			nextTitle, nextSummary, nextReason, string(nextStatus),
			string(in.Action), nextManualScore, note, nowTS,
			nowTS, nowTS,
		); err != nil {
			return domain.MaterialSelection{}, fmt.Errorf("insert manual selection (%d,%d): %w", in.MaterialID, in.InterestID, err)
		}
	}

	detail := fmt.Sprintf("关注领域「%s」：均分 %.1f（门槛 %d），状态为「%s」", interest.Name, nextAvg, threshold, nextStatus.Label())
	if err := insertCorrectionLogTx(ctx, tx, correctionLogEntry{
		TargetType: domain.ManualCorrectionTargetSelection,
		Action:     domain.ManualCorrectionAction(in.Action),
		MaterialID: &in.MaterialID,
		InterestID: &in.InterestID,
		Detail:     detail,
		Note:       note,
		CreatedTS:  nowTS,
	}); err != nil {
		return domain.MaterialSelection{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.MaterialSelection{}, fmt.Errorf("commit manual selection correction: %w", err)
	}
	if err := s.SyncMaterialFTS(ctx, in.MaterialID); err != nil {
		return domain.MaterialSelection{}, fmt.Errorf("sync material %d fts after correction: %w", in.MaterialID, err)
	}
	return s.GetSelection(ctx, in.MaterialID, in.InterestID)
}

// UnlockMaterialSelection removes the 人工修正 lock from a (资料, 关注领域) selection.
// When reprocess is true, the selection is also reset to 'pending' so the next pipeline pass
// can re-evaluate and rewrite it automatically.
func (s *Store) UnlockMaterialSelection(
	ctx context.Context,
	materialID, interestID int64,
	reprocess bool,
	note string,
	now time.Time,
) (domain.MaterialSelection, error) {
	if materialID <= 0 || interestID <= 0 {
		return domain.MaterialSelection{}, fmt.Errorf("%w: material_id and interest_id are required", ErrInvalidOperation)
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	note = strings.TrimSpace(note)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MaterialSelection{}, fmt.Errorf("begin unlock selection: %w", err)
	}
	defer tx.Rollback()

	var interestName string
	if err := tx.QueryRowContext(ctx, `
SELECT i.name
FROM material_selections sel
JOIN interests i ON i.id = sel.interest_id
WHERE sel.material_id = ? AND sel.interest_id = ?`, materialID, interestID).Scan(&interestName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.MaterialSelection{}, ErrNotFound
		}
		return domain.MaterialSelection{}, fmt.Errorf("lookup selection (%d,%d) to unlock: %w", materialID, interestID, err)
	}

	if reprocess {
		if _, err := tx.ExecContext(ctx, `
UPDATE material_selections
SET score1 = NULL, score1_reason = '', score2 = NULL, score2_reason = '',
    average_score = 0, selected = 0, status = 'pending', last_error = '',
    manual_locked = 0, manual_decision = '', manual_score = NULL, manual_note = ?, manual_updated_at = ?,
    updated_at = ?
WHERE material_id = ? AND interest_id = ?`,
			note, nowTS, nowTS, materialID, interestID,
		); err != nil {
			return domain.MaterialSelection{}, fmt.Errorf("unlock and reset selection (%d,%d): %w", materialID, interestID, err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
UPDATE material_selections
SET manual_locked = 0, manual_decision = '', manual_score = NULL, manual_note = ?, manual_updated_at = ?,
    updated_at = ?
WHERE material_id = ? AND interest_id = ?`,
			note, nowTS, nowTS, materialID, interestID,
		); err != nil {
			return domain.MaterialSelection{}, fmt.Errorf("unlock selection (%d,%d): %w", materialID, interestID, err)
		}
	}

	detail := fmt.Sprintf("关注领域「%s」已解除人工修正锁定", interestName)
	if reprocess {
		detail += "，并重置为待自动处理"
	}
	if err := insertCorrectionLogTx(ctx, tx, correctionLogEntry{
		TargetType: domain.ManualCorrectionTargetSelection,
		Action:     domain.ManualActionUnlockSelection,
		MaterialID: &materialID,
		InterestID: &interestID,
		Detail:     detail,
		Note:       note,
		CreatedTS:  nowTS,
	}); err != nil {
		return domain.MaterialSelection{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.MaterialSelection{}, fmt.Errorf("commit unlock selection: %w", err)
	}
	return s.GetSelection(ctx, materialID, interestID)
}

// MoveMaterialToEvent moves a 资料 into target_event_id, enables its event-grouping 人工修正 lock,
// recalculates centroids, qualifications, and heat for affected events (deleting an emptied source event),
// and logs the action.
func (s *Store) MoveMaterialToEvent(ctx context.Context, in MoveMaterialEventInput) (domain.EventMoveResult, error) {
	if in.MaterialID <= 0 || in.TargetEventID <= 0 {
		return domain.EventMoveResult{}, fmt.Errorf("%w: material_id and target_event_id are required", ErrInvalidOperation)
	}
	rel := in.Relation
	if rel == "" {
		rel = domain.EventRelationSameOccurrence
	}
	if rel != domain.EventRelationSameOccurrence && rel != domain.EventRelationSameStory {
		return domain.EventMoveResult{}, fmt.Errorf("%w: relation must be SAME_OCCURRENCE or SAME_STORY", ErrInvalidOperation)
	}

	mat, err := s.GetMaterial(ctx, in.MaterialID)
	if err != nil {
		return domain.EventMoveResult{}, err
	}

	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	note := strings.TrimSpace(in.Note)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.EventMoveResult{}, fmt.Errorf("begin move material to event: %w", err)
	}
	defer tx.Rollback()

	var targetTitle string
	if err := tx.QueryRowContext(ctx, `SELECT title FROM events WHERE id = ?`, in.TargetEventID).Scan(&targetTitle); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.EventMoveResult{}, ErrNotFound
		}
		return domain.EventMoveResult{}, fmt.Errorf("load target event %d: %w", in.TargetEventID, err)
	}

	var (
		hasRow      bool
		oldEventID  sql.NullInt64
		oldOccurred string
		oldRecall   string
		oldReason   string
	)
	err = tx.QueryRowContext(ctx, `
SELECT event_id, occurred_at, recall_mode, reason
FROM event_materials
WHERE material_id = ?`, in.MaterialID).Scan(&oldEventID, &oldOccurred, &oldRecall, &oldReason)
	if err == nil {
		hasRow = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return domain.EventMoveResult{}, fmt.Errorf("load existing event_material %d: %w", in.MaterialID, err)
	}

	occurredTS := oldOccurred
	if occurredTS == "" {
		occ := mat.CollectedAt
		if occ.IsZero() {
			occ = now
		}
		occurredTS = occ.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	}
	reason := "站主人工修正移入事件"
	if note != "" {
		reason = "站主人工修正：" + note
	} else if oldReason != "" && oldEventID.Valid && oldEventID.Int64 == in.TargetEventID {
		reason = oldReason
	}

	if hasRow {
		if _, err := tx.ExecContext(ctx, `
UPDATE event_materials
SET event_id = ?, relation = ?, reviewed = 1, reason = ?,
    manual_locked = 1, manual_note = ?, manual_updated_at = ?
WHERE material_id = ?`,
			in.TargetEventID, string(rel), reason, note, nowTS, in.MaterialID,
		); err != nil {
			return domain.EventMoveResult{}, fmt.Errorf("update event_material %d to event %d: %w", in.MaterialID, in.TargetEventID, err)
		}
	} else {
		recall := oldRecall
		if recall == "" {
			recall = string(domain.RecallModeNone)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO event_materials (
	material_id, event_id, relation, recall_mode, reviewed, reason,
	manual_locked, manual_note, manual_updated_at, occurred_at, created_at
) VALUES (?, ?, ?, ?, 1, ?, 1, ?, ?, ?, ?)`,
			in.MaterialID, in.TargetEventID, string(rel), recall, reason, note, nowTS, occurredTS, nowTS,
		); err != nil {
			return domain.EventMoveResult{}, fmt.Errorf("insert manual event_material %d to event %d: %w", in.MaterialID, in.TargetEventID, err)
		}
	}

	var prevID *int64
	deletedPrev := false
	if oldEventID.Valid && oldEventID.Int64 != in.TargetEventID {
		v := oldEventID.Int64
		prevID = &v
		deleted, err := reconcileEventStateTx(ctx, tx, oldEventID.Int64, now, eventReconcileOptions{DeleteIfEmpty: true})
		if err != nil {
			return domain.EventMoveResult{}, err
		}
		deletedPrev = deleted
	}

	if _, err := reconcileEventStateTx(ctx, tx, in.TargetEventID, now, eventReconcileOptions{}); err != nil {
		return domain.EventMoveResult{}, err
	}

	detail := fmt.Sprintf("移入事件 #%d「%s」（%s）", in.TargetEventID, targetTitle, rel.Label())
	if prevID != nil {
		detail = fmt.Sprintf("从事件 #%d 移入事件 #%d「%s」（%s）", *prevID, in.TargetEventID, targetTitle, rel.Label())
	}
	if err := insertCorrectionLogTx(ctx, tx, correctionLogEntry{
		TargetType: domain.ManualCorrectionTargetEventGrouping,
		Action:     domain.ManualActionMoveEvent,
		MaterialID: &in.MaterialID,
		EventID:    &in.TargetEventID,
		Detail:     detail,
		Note:       note,
		CreatedTS:  nowTS,
	}); err != nil {
		return domain.EventMoveResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.EventMoveResult{}, fmt.Errorf("commit move material to event: %w", err)
	}

	targetEvent, err := s.loadHotEventByID(ctx, in.TargetEventID, now)
	if err != nil {
		return domain.EventMoveResult{}, err
	}
	return domain.EventMoveResult{
		MaterialID:         in.MaterialID,
		PreviousEventID:    prevID,
		DeletedPreviousEvt: deletedPrev,
		TargetEvent:        targetEvent,
	}, nil
}

// MergeEvents merges sourceEventID into targetEventID, locks all participating members' event
// grouping against automatic overwrites, migrates qualification flags, removes sourceEventID,
// records audit logs for all locked members, and synchronously recomputes targetEventID's centroid and heat.
func (s *Store) MergeEvents(ctx context.Context, sourceEventID, targetEventID int64, note string, now time.Time) (domain.EventMergeResult, error) {
	if sourceEventID <= 0 || targetEventID <= 0 {
		return domain.EventMergeResult{}, fmt.Errorf("%w: source_event_id and target_event_id are required", ErrInvalidOperation)
	}
	if sourceEventID == targetEventID {
		return domain.EventMergeResult{}, fmt.Errorf("%w: source_event_id and target_event_id must be different", ErrInvalidOperation)
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	note = strings.TrimSpace(note)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.EventMergeResult{}, fmt.Errorf("begin merge events: %w", err)
	}
	defer tx.Rollback()

	var srcTitle string
	var srcQualHot int
	var srcQualAt string
	if err := tx.QueryRowContext(ctx, `SELECT title, qualified_hot, qualified_hot_at FROM events WHERE id = ?`, sourceEventID).Scan(&srcTitle, &srcQualHot, &srcQualAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.EventMergeResult{}, ErrNotFound
		}
		return domain.EventMergeResult{}, fmt.Errorf("load source event %d: %w", sourceEventID, err)
	}
	var dstTitle string
	var dstQualHot int
	var dstQualAt string
	if err := tx.QueryRowContext(ctx, `SELECT title, qualified_hot, qualified_hot_at FROM events WHERE id = ?`, targetEventID).Scan(&dstTitle, &dstQualHot, &dstQualAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.EventMergeResult{}, ErrNotFound
		}
		return domain.EventMergeResult{}, fmt.Errorf("load target event %d: %w", targetEventID, err)
	}

	movedIDs, err := listEventMemberIDsTx(ctx, tx, sourceEventID)
	if err != nil {
		return domain.EventMergeResult{}, err
	}
	existingTargetIDs, err := listEventMemberIDsTx(ctx, tx, targetEventID)
	if err != nil {
		return domain.EventMergeResult{}, err
	}

	mergeReason := fmt.Sprintf("站主人工修正合并事件 #%d 至 #%d", sourceEventID, targetEventID)
	if note != "" {
		mergeReason = "站主人工修正：" + note
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE event_materials
SET event_id = ?,
    relation = CASE WHEN relation = 'INITIAL' THEN 'SAME_OCCURRENCE' ELSE relation END,
    reviewed = 1,
    reason = ?,
    manual_locked = 1,
    manual_note = ?,
    manual_updated_at = ?
WHERE event_id = ?`,
		targetEventID, mergeReason, note, nowTS, sourceEventID,
	); err != nil {
		return domain.EventMergeResult{}, fmt.Errorf("move members from event %d to %d: %w", sourceEventID, targetEventID, err)
	}

	// Lock existing target event members too so subsequent automatic member review cannot split the merged event apart.
	if _, err := tx.ExecContext(ctx, `
UPDATE event_materials
SET reviewed = 1,
    manual_locked = 1,
    manual_note = CASE WHEN manual_note = '' AND ? != '' THEN ? ELSE manual_note END,
    manual_updated_at = ?
WHERE event_id = ?`,
		note, note, nowTS, targetEventID,
	); err != nil {
		return domain.EventMergeResult{}, fmt.Errorf("lock target event %d members after merge: %w", targetEventID, err)
	}

	if srcQualHot != 0 {
		nextQualAt := dstQualAt
		if nextQualAt == "" || (srcQualAt != "" && srcQualAt < nextQualAt) {
			nextQualAt = srcQualAt
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE events SET qualified_hot = 1, qualified_hot_at = ?, updated_at = ? WHERE id = ?`,
			nextQualAt, nowTS, targetEventID,
		); err != nil {
			return domain.EventMergeResult{}, fmt.Errorf("preserve qualified_hot on merged event %d: %w", targetEventID, err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO event_heat_qualifications (
	event_id, interest_id, representative_material_id, unique_source_count,
	qualified_at, cross_domain_checked, cross_domain_checked_at, updated_at
)
SELECT ?, interest_id, representative_material_id, unique_source_count,
       qualified_at, cross_domain_checked, cross_domain_checked_at, ?
FROM event_heat_qualifications
WHERE event_id = ?`, targetEventID, nowTS, sourceEventID); err != nil {
		return domain.EventMergeResult{}, fmt.Errorf("migrate heat qualifications %d->%d: %w", sourceEventID, targetEventID, err)
	}

	if _, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO event_cross_domain_checks (
	event_id, target_interest_id, source_material_id, verdict, checked_at
)
SELECT ?, target_interest_id, source_material_id, verdict, checked_at
FROM event_cross_domain_checks
WHERE event_id = ?`, targetEventID, sourceEventID); err != nil {
		return domain.EventMergeResult{}, fmt.Errorf("migrate cross-domain checks %d->%d: %w", sourceEventID, targetEventID, err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE id = ?`, sourceEventID); err != nil {
		return domain.EventMergeResult{}, fmt.Errorf("delete merged source event %d: %w", sourceEventID, err)
	}

	if _, err := reconcileEventStateTx(ctx, tx, targetEventID, now, eventReconcileOptions{}); err != nil {
		return domain.EventMergeResult{}, err
	}

	detail := fmt.Sprintf("事件 #%d「%s」合并至事件 #%d「%s」", sourceEventID, srcTitle, targetEventID, dstTitle)
	allLockedIDs := make([]int64, 0, len(movedIDs)+len(existingTargetIDs))
	allLockedIDs = append(allLockedIDs, movedIDs...)
	allLockedIDs = append(allLockedIDs, existingTargetIDs...)
	if len(allLockedIDs) == 0 {
		if err := insertCorrectionLogTx(ctx, tx, correctionLogEntry{
			TargetType: domain.ManualCorrectionTargetEventGrouping,
			Action:     domain.ManualActionMergeEvents,
			EventID:    &targetEventID,
			Detail:     detail,
			Note:       note,
			CreatedTS:  nowTS,
		}); err != nil {
			return domain.EventMergeResult{}, err
		}
	} else {
		for _, mid := range allLockedIDs {
			mID := mid
			if err := insertCorrectionLogTx(ctx, tx, correctionLogEntry{
				TargetType: domain.ManualCorrectionTargetEventGrouping,
				Action:     domain.ManualActionMergeEvents,
				MaterialID: &mID,
				EventID:    &targetEventID,
				Detail:     detail,
				Note:       note,
				CreatedTS:  nowTS,
			}); err != nil {
				return domain.EventMergeResult{}, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return domain.EventMergeResult{}, fmt.Errorf("commit merge events: %w", err)
	}

	targetEvent, err := s.loadHotEventByID(ctx, targetEventID, now)
	if err != nil {
		return domain.EventMergeResult{}, err
	}
	return domain.EventMergeResult{
		SourceEventID:    sourceEventID,
		TargetEventID:    targetEventID,
		MovedMaterialIDs: movedIDs,
		TargetEvent:      targetEvent,
	}, nil
}

// SplitMaterialToNewEvent detaches a 资料 from its current 事件 (or assigns an ungrouped/roundup 资料)
// into a brand-new standalone global 事件, enables its event-grouping 人工修正 lock, and recomputes
// both the previous and newly created events' centroids, qualifications, and heat.
func (s *Store) SplitMaterialToNewEvent(ctx context.Context, in SplitMaterialEventInput) (domain.EventSplitResult, error) {
	if in.MaterialID <= 0 {
		return domain.EventSplitResult{}, fmt.Errorf("%w: material_id is required", ErrInvalidOperation)
	}
	mat, err := s.GetMaterial(ctx, in.MaterialID)
	if err != nil {
		return domain.EventSplitResult{}, err
	}

	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	note := strings.TrimSpace(in.Note)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.EventSplitResult{}, fmt.Errorf("begin split material event: %w", err)
	}
	defer tx.Rollback()

	var (
		hasRow      bool
		oldEventID  sql.NullInt64
		oldOccurred string
		oldRecall   string
	)
	err = tx.QueryRowContext(ctx, `
SELECT event_id, occurred_at, recall_mode
FROM event_materials
WHERE material_id = ?`, in.MaterialID).Scan(&oldEventID, &oldOccurred, &oldRecall)
	if err == nil {
		hasRow = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return domain.EventSplitResult{}, fmt.Errorf("load event_material %d for split: %w", in.MaterialID, err)
	}

	if oldEventID.Valid {
		var memberCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM event_materials WHERE event_id = ?`, oldEventID.Int64).Scan(&memberCount); err != nil {
			return domain.EventSplitResult{}, fmt.Errorf("count members of event %d: %w", oldEventID.Int64, err)
		}
		if memberCount <= 1 {
			return domain.EventSplitResult{}, fmt.Errorf("%w: 该资料已是当前事件唯一成员，无需拆分", ErrInvalidOperation)
		}
	}

	title := strings.TrimSpace(in.Title)
	summary := ""
	if title == "" {
		var selTitle, selSummary string
		_ = tx.QueryRowContext(ctx, `
SELECT zh_title, zh_summary
FROM material_selections
WHERE material_id = ? AND zh_title != ''
ORDER BY selected DESC, updated_at DESC
LIMIT 1`, in.MaterialID).Scan(&selTitle, &selSummary)
		title = strings.TrimSpace(selTitle)
		summary = strings.TrimSpace(selSummary)
	}
	if title == "" {
		title = strings.TrimSpace(mat.Title)
	}
	if summary == "" {
		summary = excerptText(mat.Body, 160)
	}

	occurredTS := oldOccurred
	if occurredTS == "" {
		occ := mat.CollectedAt
		if occ.IsZero() {
			occ = now
		}
		occurredTS = occ.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	}

	newEventID, err := createStandaloneEventTx(ctx, tx, in.MaterialID, title, summary, occurredTS, now)
	if err != nil {
		return domain.EventSplitResult{}, err
	}

	reason := "站主人工修正拆分为独立事件"
	if note != "" {
		reason = "站主人工修正：" + note
	}
	if hasRow {
		if _, err := tx.ExecContext(ctx, `
UPDATE event_materials
SET event_id = ?, relation = 'INITIAL', reviewed = 1, reason = ?,
    manual_locked = 1, manual_note = ?, manual_updated_at = ?
WHERE material_id = ?`,
			newEventID, reason, note, nowTS, in.MaterialID,
		); err != nil {
			return domain.EventSplitResult{}, fmt.Errorf("rebind split material %d to event %d: %w", in.MaterialID, newEventID, err)
		}
	} else {
		recall := oldRecall
		if recall == "" {
			recall = string(domain.RecallModeNone)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO event_materials (
	material_id, event_id, relation, recall_mode, reviewed, reason,
	manual_locked, manual_note, manual_updated_at, occurred_at, created_at
) VALUES (?, ?, 'INITIAL', ?, 1, ?, 1, ?, ?, ?, ?)`,
			in.MaterialID, newEventID, recall, reason, note, nowTS, occurredTS, nowTS,
		); err != nil {
			return domain.EventSplitResult{}, fmt.Errorf("insert split event_material %d: %w", in.MaterialID, err)
		}
	}

	if _, _, err := updateEventHeatTx(ctx, tx, newEventID, now, true); err != nil {
		return domain.EventSplitResult{}, err
	}

	var prevID *int64
	if oldEventID.Valid {
		v := oldEventID.Int64
		prevID = &v
		if _, err := reconcileEventStateTx(ctx, tx, oldEventID.Int64, now, eventReconcileOptions{DeleteIfEmpty: true}); err != nil {
			return domain.EventSplitResult{}, err
		}
	}

	detail := fmt.Sprintf("拆分为独立新事件 #%d「%s」", newEventID, title)
	if prevID != nil {
		detail = fmt.Sprintf("从事件 #%d 拆分为独立新事件 #%d「%s」", *prevID, newEventID, title)
	}
	if err := insertCorrectionLogTx(ctx, tx, correctionLogEntry{
		TargetType: domain.ManualCorrectionTargetEventGrouping,
		Action:     domain.ManualActionSplitEvent,
		MaterialID: &in.MaterialID,
		EventID:    &newEventID,
		Detail:     detail,
		Note:       note,
		CreatedTS:  nowTS,
	}); err != nil {
		return domain.EventSplitResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.EventSplitResult{}, fmt.Errorf("commit split material event: %w", err)
	}

	newEvent, err := s.loadHotEventByID(ctx, newEventID, now)
	if err != nil {
		return domain.EventSplitResult{}, err
	}
	return domain.EventSplitResult{
		MaterialID:      in.MaterialID,
		PreviousEventID: prevID,
		NewEvent:        newEvent,
	}, nil
}

// UnlockMaterialEventGrouping removes the event-grouping 人工修正 lock for one 资料.
// When reprocess is true, the event_materials link is cleared and the former event is reconciled
// so the next automatic pipeline pass can re-group the 资料 from scratch.
func (s *Store) UnlockMaterialEventGrouping(
	ctx context.Context,
	materialID int64,
	reprocess bool,
	note string,
	now time.Time,
) (*domain.MaterialEventGrouping, error) {
	if materialID <= 0 {
		return nil, fmt.Errorf("%w: material_id is required", ErrInvalidOperation)
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	note = strings.TrimSpace(note)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin unlock event grouping: %w", err)
	}
	defer tx.Rollback()

	var oldEventID sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT event_id FROM event_materials WHERE material_id = ?`, materialID).Scan(&oldEventID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lookup event_material %d to unlock: %w", materialID, err)
	}

	var logEventID *int64
	if oldEventID.Valid {
		v := oldEventID.Int64
		logEventID = &v
	}

	detail := "已解除事件归属人工修正锁定"
	if reprocess {
		if _, err := tx.ExecContext(ctx, `DELETE FROM event_materials WHERE material_id = ?`, materialID); err != nil {
			return nil, fmt.Errorf("delete event_material %d for reprocess: %w", materialID, err)
		}
		if oldEventID.Valid {
			deleted, err := reconcileEventStateTx(ctx, tx, oldEventID.Int64, now, eventReconcileOptions{DeleteIfEmpty: true})
			if err != nil {
				return nil, err
			}
			if deleted {
				logEventID = nil
			}
		}
		detail += "，并重置为待自动归组"
	} else {
		if _, err := tx.ExecContext(ctx, `
UPDATE event_materials
SET manual_locked = 0, reviewed = 0, manual_note = ?, manual_updated_at = ?
WHERE material_id = ?`, note, nowTS, materialID); err != nil {
			return nil, fmt.Errorf("unlock event_material %d: %w", materialID, err)
		}
	}

	if err := insertCorrectionLogTx(ctx, tx, correctionLogEntry{
		TargetType: domain.ManualCorrectionTargetEventGrouping,
		Action:     domain.ManualActionUnlockEvent,
		MaterialID: &materialID,
		EventID:    logEventID,
		Detail:     detail,
		Note:       note,
		CreatedTS:  nowTS,
	}); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit unlock event grouping: %w", err)
	}
	if reprocess {
		return nil, nil
	}
	return s.GetMaterialEventGrouping(ctx, materialID)
}

// ListCorrectionLogsForMaterial returns persisted 人工修正 audit logs for one 资料 (newest first).
func (s *Store) ListCorrectionLogsForMaterial(ctx context.Context, materialID int64) ([]domain.ManualCorrectionLog, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT l.id, l.target_type, l.action, l.material_id, l.interest_id, COALESCE(i.name, ''),
       l.event_id, COALESCE(e.title, ''), l.detail, l.note, l.created_at
FROM manual_correction_logs l
LEFT JOIN interests i ON i.id = l.interest_id
LEFT JOIN events e ON e.id = l.event_id
WHERE l.material_id = ?
ORDER BY l.id DESC`, materialID)
	if err != nil {
		return nil, fmt.Errorf("list correction logs for material %d: %w", materialID, err)
	}
	defer rows.Close()

	out := []domain.ManualCorrectionLog{}
	for rows.Next() {
		var (
			rec        domain.ManualCorrectionLog
			targetStr  string
			actionStr  string
			matID      sql.NullInt64
			intID      sql.NullInt64
			evID       sql.NullInt64
			createdStr string
		)
		if err := rows.Scan(
			&rec.ID, &targetStr, &actionStr, &matID, &intID, &rec.InterestName,
			&evID, &rec.EventTitle, &rec.Detail, &rec.Note, &createdStr,
		); err != nil {
			return nil, err
		}
		rec.TargetType = domain.ManualCorrectionTarget(targetStr)
		rec.Action = domain.ManualCorrectionAction(actionStr)
		rec.ActionLabel = rec.Action.Label()
		if matID.Valid {
			v := matID.Int64
			rec.MaterialID = &v
		}
		if intID.Valid {
			v := intID.Int64
			rec.InterestID = &v
		}
		if evID.Valid {
			v := evID.Int64
			rec.EventID = &v
		}
		rec.CreatedAt = parseTimestamp(createdStr)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func listEventMemberIDsTx(ctx context.Context, tx *sql.Tx, eventID int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT material_id FROM event_materials WHERE event_id = ? ORDER BY occurred_at ASC, material_id ASC`, eventID)
	if err != nil {
		return nil, fmt.Errorf("list event %d members: %w", eventID, err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var mid int64
		if err := rows.Scan(&mid); err != nil {
			return nil, err
		}
		ids = append(ids, mid)
	}
	return ids, rows.Err()
}

func insertCorrectionLogTx(ctx context.Context, tx *sql.Tx, entry correctionLogEntry) error {
	var matVal, intVal, evVal sql.NullInt64
	if entry.MaterialID != nil && *entry.MaterialID > 0 {
		matVal = sql.NullInt64{Int64: *entry.MaterialID, Valid: true}
	}
	if entry.InterestID != nil && *entry.InterestID > 0 {
		intVal = sql.NullInt64{Int64: *entry.InterestID, Valid: true}
	}
	if entry.EventID != nil && *entry.EventID > 0 {
		evVal = sql.NullInt64{Int64: *entry.EventID, Valid: true}
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO manual_correction_logs (
	target_type, action, material_id, interest_id, event_id, detail, note, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		string(entry.TargetType), string(entry.Action), matVal, intVal, evVal, entry.Detail, entry.Note, entry.CreatedTS,
	); err != nil {
		return fmt.Errorf("insert manual correction log (%s/%s): %w", entry.TargetType, entry.Action, err)
	}
	return nil
}

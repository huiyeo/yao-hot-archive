package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/vector"
)

// Shared SQL visibility predicates for 访客 isolation (single source of truth).
const (
	publicMaterialExistsSQL = `EXISTS (
    SELECT 1
    FROM source_interests si
    JOIN interests i ON i.id = si.interest_id
    WHERE si.source_id = m.source_id
      AND i.enabled = 1
      AND i.visibility = 'public'
  )`

	publicEventExistsSQL = `EXISTS (
    SELECT 1
    FROM event_materials em
    JOIN materials m ON m.id = em.material_id
    WHERE em.event_id = e.id
      AND ` + publicMaterialExistsSQL + `
  )`
)

// EventGroupingWrite bundles the shared arguments for persisting an event grouping outcome.
type EventGroupingWrite struct {
	Material        domain.Material
	EventID         int64
	Title           string
	Summary         string
	Relation        domain.EventRelation
	EmbeddingModel  string
	EmbeddingVector []float32
	RecallMode      domain.RecallMode
	Reviewed        bool
	Reason          string
	Now             time.Time
}

type eventRow struct {
	id             int64
	title          string
	summary        string
	seedMatID      sql.NullInt64
	qualifiedHot   bool
	qualifiedHotAt *time.Time
	firstSeenAt    time.Time
	lastActAt      time.Time
}

// GetMaterialEventGrouping loads the persisted event grouping outcome for one 资料.
func (s *Store) GetMaterialEventGrouping(ctx context.Context, materialID int64) (*domain.MaterialEventGrouping, error) {
	var (
		rec         domain.MaterialEventGrouping
		eventID     sql.NullInt64
		eventTitle  sql.NullString
		relStr      string
		recallStr   string
		reviewedInt int
		occurredStr string
		createdStr  string
	)
	err := s.db.QueryRowContext(ctx, `
SELECT em.material_id, em.event_id, e.title, em.relation, em.recall_mode, em.reviewed, em.reason, em.occurred_at, em.created_at
FROM event_materials em
LEFT JOIN events e ON e.id = em.event_id
WHERE em.material_id = ?`, materialID).Scan(
		&rec.MaterialID, &eventID, &eventTitle, &relStr, &recallStr, &reviewedInt, &rec.Reason, &occurredStr, &createdStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get material event grouping %d: %w", materialID, err)
	}
	if eventID.Valid {
		v := eventID.Int64
		rec.EventID = &v
	}
	if eventTitle.Valid {
		rec.EventTitle = eventTitle.String
	}
	rec.Relation = domain.EventRelation(relStr)
	rec.RecallMode = domain.RecallMode(recallStr)
	rec.Reviewed = reviewedInt != 0
	rec.OccurredAt = parseTimestamp(occurredStr)
	rec.CreatedAt = parseTimestamp(createdStr)
	return &rec, nil
}

// ListRecentEventCandidates returns global 事件 whose last_activity_at is within the 14-day recall window (>= cutoff).
func (s *Store) ListRecentEventCandidates(ctx context.Context, cutoff time.Time) ([]domain.EventCandidate, error) {
	cutoffTS := cutoff.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	rows, err := s.db.QueryContext(ctx, `
SELECT id, title, summary, embedding_model, embedding_vector, last_activity_at
FROM events
WHERE last_activity_at >= ?
ORDER BY last_activity_at DESC, id DESC`, cutoffTS)
	if err != nil {
		return nil, fmt.Errorf("list recent event candidates: %w", err)
	}
	defer rows.Close()

	out := []domain.EventCandidate{}
	for rows.Next() {
		var (
			c       domain.EventCandidate
			blob    []byte
			lastStr string
		)
		if err := rows.Scan(&c.ID, &c.Title, &c.Summary, &c.EmbeddingModel, &blob, &lastStr); err != nil {
			return nil, err
		}
		if len(blob) > 0 {
			if vec, err := vector.DecodeFloat32s(blob); err == nil {
				c.EmbeddingVector = vec
			}
		}
		c.LastActivityAt = parseTimestamp(lastStr)
		out = append(out, c)
	}
	return out, rows.Err()
}

// CreateEventWithMaterial creates a new global 事件 seeded by w.Material and records its initial heat snapshot.
func (s *Store) CreateEventWithMaterial(ctx context.Context, w EventGroupingWrite) (domain.MaterialEventGrouping, error) {
	title := strings.TrimSpace(w.Title)
	if title == "" {
		title = strings.TrimSpace(w.Material.Title)
	}
	summary := strings.TrimSpace(w.Summary)
	if summary == "" {
		summary = excerptText(w.Material.Body, 160)
	}
	occurredAt := w.Material.CollectedAt
	if occurredAt.IsZero() {
		occurredAt = w.Now
	}
	occTS := occurredAt.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	nowTS := w.Now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	var embBlob []byte
	var embDims, embCount int
	embModel := w.EmbeddingModel
	if len(w.EmbeddingVector) > 0 && embModel != "" {
		embBlob = vector.EncodeFloat32s(w.EmbeddingVector)
		embDims = len(w.EmbeddingVector)
		embCount = 1
	} else {
		embModel = ""
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("begin create event: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
INSERT INTO events (
	title, summary, seed_material_id,
	embedding_model, embedding_dims, embedding_vector, embedding_count,
	heat, unique_sources, first_seen_at, last_activity_at, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?, ?)`,
		title, summary, w.Material.ID,
		embModel, embDims, embBlob, embCount,
		occTS, occTS, nowTS, nowTS,
	)
	if err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("insert event: %w", err)
	}
	eventID, err := res.LastInsertId()
	if err != nil {
		return domain.MaterialEventGrouping{}, err
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO event_materials (
	material_id, event_id, relation, recall_mode, reviewed, reason, occurred_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		w.Material.ID, eventID, string(domain.EventRelationInitial), string(w.RecallMode), boolToInt(w.Reviewed), w.Reason, occTS, nowTS,
	); err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("insert initial event_material: %w", err)
	}

	if _, _, err := updateEventHeatTx(ctx, tx, eventID, w.Now, true); err != nil {
		return domain.MaterialEventGrouping{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("commit create event: %w", err)
	}

	return domain.MaterialEventGrouping{
		MaterialID: w.Material.ID,
		EventID:    &eventID,
		EventTitle: title,
		Relation:   domain.EventRelationInitial,
		RecallMode: w.RecallMode,
		Reviewed:   w.Reviewed,
		Reason:     w.Reason,
		OccurredAt: occurredAt.In(clock.ShanghaiLocation),
		CreatedAt:  w.Now.In(clock.ShanghaiLocation),
	}, nil
}

// AttachMaterialToEvent attaches w.Material to an existing global 事件 as SAME_OCCURRENCE or SAME_STORY,
// updates centroid embedding, last_activity_at, and records the updated heat snapshot.
func (s *Store) AttachMaterialToEvent(ctx context.Context, w EventGroupingWrite) (domain.MaterialEventGrouping, error) {
	if w.Relation != domain.EventRelationSameOccurrence && w.Relation != domain.EventRelationSameStory {
		return domain.MaterialEventGrouping{}, fmt.Errorf("invalid attach relation %q", w.Relation)
	}
	occurredAt := w.Material.CollectedAt
	if occurredAt.IsZero() {
		occurredAt = w.Now
	}
	occTS := occurredAt.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	nowTS := w.Now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("begin attach material: %w", err)
	}
	defer tx.Rollback()

	var (
		evTitle    string
		curModel   string
		curBlob    []byte
		curCount   int
		curLastStr string
	)
	if err := tx.QueryRowContext(ctx, `
SELECT title, embedding_model, embedding_vector, embedding_count, last_activity_at
FROM events WHERE id = ?`, w.EventID).Scan(&evTitle, &curModel, &curBlob, &curCount, &curLastStr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.MaterialEventGrouping{}, ErrNotFound
		}
		return domain.MaterialEventGrouping{}, fmt.Errorf("load event %d: %w", w.EventID, err)
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO event_materials (
	material_id, event_id, relation, recall_mode, reviewed, reason, occurred_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		w.Material.ID, w.EventID, string(w.Relation), string(w.RecallMode), boolToInt(w.Reviewed), w.Reason, occTS, nowTS,
	); err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("insert event_material (%d,%d): %w", w.EventID, w.Material.ID, err)
	}

	nextLast := curLastStr
	if occurredAt.After(parseTimestamp(curLastStr)) {
		nextLast = occTS
	}

	nextModel := curModel
	nextBlob := curBlob
	nextDims := len(curBlob) / 4
	nextCount := curCount
	if len(w.EmbeddingVector) > 0 && w.EmbeddingModel != "" {
		if curModel == "" || len(curBlob) == 0 || curModel != w.EmbeddingModel {
			nextModel = w.EmbeddingModel
			nextBlob = vector.EncodeFloat32s(w.EmbeddingVector)
			nextDims = len(w.EmbeddingVector)
			nextCount = 1
		} else if existingVec, decErr := vector.DecodeFloat32s(curBlob); decErr == nil && len(existingVec) == len(w.EmbeddingVector) {
			updated := vector.RunningMean(existingVec, curCount, w.EmbeddingVector)
			nextBlob = vector.EncodeFloat32s(updated)
			nextDims = len(updated)
			nextCount = curCount + 1
		}
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE events
SET embedding_model = ?, embedding_dims = ?, embedding_vector = ?, embedding_count = ?,
    last_activity_at = ?, updated_at = ?
WHERE id = ?`,
		nextModel, nextDims, nextBlob, nextCount, nextLast, nowTS, w.EventID,
	); err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("update event %d metadata: %w", w.EventID, err)
	}

	if _, _, err := updateEventHeatTx(ctx, tx, w.EventID, w.Now, true); err != nil {
		return domain.MaterialEventGrouping{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("commit attach material: %w", err)
	}

	eventID := w.EventID
	return domain.MaterialEventGrouping{
		MaterialID: w.Material.ID,
		EventID:    &eventID,
		EventTitle: evTitle,
		Relation:   w.Relation,
		RecallMode: w.RecallMode,
		Reviewed:   w.Reviewed,
		Reason:     w.Reason,
		OccurredAt: occurredAt.In(clock.ShanghaiLocation),
		CreatedAt:  w.Now.In(clock.ShanghaiLocation),
	}, nil
}

// RecordRoundupMaterial marks a 资料 as a multi-event ROUNDUP (event_id = NULL) so it never merges
// into any single 事件 and will not be re-billed on future pipeline passes.
func (s *Store) RecordRoundupMaterial(ctx context.Context, w EventGroupingWrite) (domain.MaterialEventGrouping, error) {
	occurredAt := w.Material.CollectedAt
	if occurredAt.IsZero() {
		occurredAt = w.Now
	}
	occTS := occurredAt.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	nowTS := w.Now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	_, err := s.db.ExecContext(ctx, `
INSERT INTO event_materials (
	material_id, event_id, relation, recall_mode, reviewed, reason, occurred_at, created_at
) VALUES (?, NULL, ?, ?, ?, ?, ?, ?)
ON CONFLICT(material_id) DO UPDATE SET
	event_id = NULL,
	relation = excluded.relation,
	recall_mode = excluded.recall_mode,
	reviewed = excluded.reviewed,
	reason = excluded.reason`,
		w.Material.ID, string(domain.EventRelationRoundup), string(w.RecallMode), boolToInt(w.Reviewed), w.Reason, occTS, nowTS,
	)
	if err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("record roundup material %d: %w", w.Material.ID, err)
	}
	return domain.MaterialEventGrouping{
		MaterialID: w.Material.ID,
		EventID:    nil,
		Relation:   domain.EventRelationRoundup,
		RecallMode: w.RecallMode,
		Reviewed:   w.Reviewed,
		Reason:     w.Reason,
		OccurredAt: occurredAt.In(clock.ShanghaiLocation),
		CreatedAt:  w.Now.In(clock.ShanghaiLocation),
	}, nil
}

// HasSelectedMaterialInEvent reports whether the given global 事件 already has an active 精选
// in the specified 关注领域.
func (s *Store) HasSelectedMaterialInEvent(ctx context.Context, eventID, interestID int64) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(1)
FROM event_materials em
JOIN material_selections sel ON sel.material_id = em.material_id
WHERE em.event_id = ?
  AND sel.interest_id = ?
  AND sel.selected = 1
  AND sel.status = 'selected'`, eventID, interestID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check selected material in event (%d,%d): %w", eventID, interestID, err)
	}
	return exists > 0, nil
}

// ListHotEvents returns the global 热点事件榜 ranked by live 48-hour decayed 热度 as of now.
// When ownerView is false (访客), SQL strictly excludes any 事件 without public 资料,
// and only public 信源 contribute to guest-visible heat, counts, and timestamps.
func (s *Store) ListHotEvents(ctx context.Context, ownerView bool, now time.Time, limit int) ([]domain.HotEvent, error) {
	if limit <= 0 {
		limit = 20
	}
	windowCutoff := now.Add(-time.Duration(domain.HeatWindowHours) * time.Hour)
	cutoffTS := windowCutoff.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	// Exclude unqualified 热度驱动-only candidate events (1-2 source noise) from 全站热点事件榜 (ADR-0005):
	// an event enters the leaderboard once it is a 达标热门事件, has an active 精选, or contains a 逐条评分 资料.
	query := `
SELECT e.id, e.title, e.summary, e.seed_material_id, e.qualified_hot, e.qualified_hot_at, e.first_seen_at, e.last_activity_at
FROM events e
WHERE e.last_activity_at >= ?`
	if ownerView {
		query += `
  AND (
    e.qualified_hot = 1
    OR EXISTS (
      SELECT 1
      FROM event_materials em
      JOIN material_selections sel ON sel.material_id = em.material_id
      WHERE em.event_id = e.id AND sel.selected = 1 AND sel.status = 'selected'
    )
    OR EXISTS (
      SELECT 1
      FROM event_materials em
      JOIN materials m ON m.id = em.material_id
      JOIN source_interests si ON si.source_id = m.source_id
      JOIN interests i ON i.id = si.interest_id
      WHERE em.event_id = e.id AND i.enabled = 1 AND i.selection_mode = 'per_item'
    )
  )`
	} else {
		query += `
  AND ` + publicEventExistsSQL + `
  AND (
    EXISTS (
      SELECT 1
      FROM event_heat_qualifications q
      JOIN interests i ON i.id = q.interest_id
      WHERE q.event_id = e.id AND i.enabled = 1 AND i.visibility = 'public'
    )
    OR EXISTS (
      SELECT 1
      FROM event_materials em
      JOIN material_selections sel ON sel.material_id = em.material_id
      JOIN interests i ON i.id = sel.interest_id
      WHERE em.event_id = e.id AND sel.selected = 1 AND sel.status = 'selected'
        AND i.enabled = 1 AND i.visibility = 'public'
    )
    OR EXISTS (
      SELECT 1
      FROM event_materials em
      JOIN materials m ON m.id = em.material_id
      JOIN source_interests si ON si.source_id = m.source_id
      JOIN interests i ON i.id = si.interest_id
      WHERE em.event_id = e.id AND i.enabled = 1 AND i.visibility = 'public' AND i.selection_mode = 'per_item'
    )
  )`
	}
	query += ` ORDER BY e.last_activity_at DESC, e.id DESC`

	rows, err := s.db.QueryContext(ctx, query, cutoffTS)
	if err != nil {
		return nil, fmt.Errorf("list hot events: %w", err)
	}
	defer rows.Close()

	var candidates []eventRow
	for rows.Next() {
		r, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]domain.HotEvent, 0, len(candidates))
	for _, r := range candidates {
		ev, err := s.buildHotEvent(ctx, r, ownerView, now)
		if err != nil {
			return nil, err
		}
		if ev.Heat <= 0 || ev.UniqueSourceCount == 0 {
			continue
		}
		out = append(out, ev)
	}

	sort.Slice(out, func(i, j int) bool {
		if math.Abs(out[i].Heat-out[j].Heat) > 1e-9 {
			return out[i].Heat > out[j].Heat
		}
		if !out[i].LastActivityAt.Equal(out[j].LastActivityAt) {
			return out[i].LastActivityAt.After(out[j].LastActivityAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// GetEventDetail loads a single global 事件 along with its visibility-filtered associated 精选
// and report/progression timeline ordered either TimelineOrderDesc (最新在前) or TimelineOrderAsc (最早在前).
// Returns ErrNotFound when the event does not exist or is invisible to 访客.
func (s *Store) GetEventDetail(ctx context.Context, eventID int64, ownerView bool, order domain.TimelineOrder, now time.Time) (domain.EventDetail, error) {
	if order != domain.TimelineOrderAsc {
		order = domain.TimelineOrderDesc
	}

	query := `
SELECT e.id, e.title, e.summary, e.seed_material_id, e.qualified_hot, e.qualified_hot_at, e.first_seen_at, e.last_activity_at
FROM events e
WHERE e.id = ?`
	if !ownerView {
		query += ` AND ` + publicEventExistsSQL
	}

	row, err := scanEventRow(s.db.QueryRowContext(ctx, query, eventID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.EventDetail{}, ErrNotFound
	}
	if err != nil {
		return domain.EventDetail{}, fmt.Errorf("get event %d: %w", eventID, err)
	}

	hot, err := s.buildHotEvent(ctx, row, ownerView, now)
	if err != nil {
		return domain.EventDetail{}, err
	}

	timeline, err := s.listEventTimelineItems(ctx, eventID, ownerView, order)
	if err != nil {
		return domain.EventDetail{}, err
	}
	selections, err := s.listSelectionsForEvent(ctx, eventID, ownerView)
	if err != nil {
		return domain.EventDetail{}, err
	}

	return domain.EventDetail{
		Event:      hot,
		Order:      order,
		Selections: selections,
		Timeline:   timeline,
	}, nil
}

func scanEventRow(row scannable) (eventRow, error) {
	var (
		r       eventRow
		qualInt int
		qualTS  string
		firstTS string
		lastTS  string
	)
	if err := row.Scan(&r.id, &r.title, &r.summary, &r.seedMatID, &qualInt, &qualTS, &firstTS, &lastTS); err != nil {
		return eventRow{}, err
	}
	r.qualifiedHot = qualInt != 0
	if qualTS != "" {
		if t := parseTimestamp(qualTS); !t.IsZero() {
			r.qualifiedHotAt = &t
		}
	}
	r.firstSeenAt = parseTimestamp(firstTS)
	r.lastActAt = parseTimestamp(lastTS)
	return r, nil
}

func (s *Store) buildHotEvent(ctx context.Context, row eventRow, ownerView bool, now time.Time) (domain.HotEvent, error) {
	heat, uniqueSources, err := computeEventHeatAt(ctx, s.db, row.id, ownerView, now)
	if err != nil {
		return domain.HotEvent{}, err
	}

	visibleReports, followUps, visFirst, visLast, err := s.summarizeVisibleEventReports(ctx, row.id, ownerView)
	if err != nil {
		return domain.HotEvent{}, err
	}

	firstSeenAt := row.firstSeenAt
	lastActAt := row.lastActAt
	if !ownerView {
		if !visFirst.IsZero() {
			firstSeenAt = visFirst
		}
		if !visLast.IsZero() {
			lastActAt = visLast
		}
	}

	prevHeat, hasBaseline, err := s.lookupHeatBaseline6h(ctx, row.id, now)
	if err != nil {
		return domain.HotEvent{}, err
	}
	// When viewing as 访客, compute the 6h-ago public baseline directly so private spikes never leak trend badges.
	if !ownerView && hasBaseline {
		prevHeat, _, err = computeEventHeatAt(ctx, s.db, row.id, false, now.Add(-time.Duration(domain.HeatCompareHours)*time.Hour))
		if err != nil {
			return domain.HotEvent{}, err
		}
	}

	trend := domain.HeatTrendSteady
	if heat > 0 {
		compareWindow := time.Duration(domain.HeatCompareHours) * time.Hour
		if !hasBaseline && now.Sub(firstSeenAt) < compareWindow {
			trend = domain.HeatTrendNew
		} else if hasBaseline && heat > prevHeat+0.05 {
			trend = domain.HeatTrendRising
		}
	}

	title, summary, err := s.sanitizeEventTextForGuest(ctx, row.id, row.seedMatID, row.title, row.summary, ownerView)
	if err != nil {
		return domain.HotEvent{}, err
	}

	qualifiedHot := row.qualifiedHot
	qualifiedHotAt := row.qualifiedHotAt
	if !ownerView && qualifiedHot {
		pubQual, pubAt, err := s.lookupPublicHeatQualification(ctx, row.id)
		if err != nil {
			return domain.HotEvent{}, err
		}
		qualifiedHot = pubQual
		qualifiedHotAt = pubAt
	}

	return domain.HotEvent{
		ID:                 row.id,
		Title:              title,
		Summary:            summary,
		Heat:               heat,
		PreviousHeat6h:     prevHeat,
		HeatDelta6h:        heat - prevHeat,
		Trend:              trend,
		TrendLabel:         trend.Label(),
		UniqueSourceCount:  uniqueSources,
		VisibleReportCount: visibleReports,
		FollowUpCount:      followUps,
		QualifiedHot:       qualifiedHot,
		QualifiedHotAt:     qualifiedHotAt,
		FirstSeenAt:        firstSeenAt,
		LastActivityAt:     lastActAt,
	}, nil
}

// sanitizeEventTextForGuest ensures a mixed event never exposes private-only seed title/summary to 访客,
// including when seed_material_id became NULL after deletion.
func (s *Store) sanitizeEventTextForGuest(
	ctx context.Context,
	eventID int64,
	seedMatID sql.NullInt64,
	title, summary string,
	ownerView bool,
) (string, string, error) {
	if ownerView {
		return title, summary, nil
	}
	if seedMatID.Valid {
		pubSeed, err := s.isMaterialPubliclyVisible(ctx, seedMatID.Int64)
		if err != nil {
			return "", "", err
		}
		if pubSeed {
			return title, summary, nil
		}
	}
	pubTitle, pubSummary, err := s.lookupPublicFallbackEventText(ctx, eventID)
	if err != nil {
		return "", "", err
	}
	if pubTitle != "" {
		title = pubTitle
	}
	if pubSummary != "" {
		summary = pubSummary
	}
	return title, summary, nil
}

func (s *Store) summarizeVisibleEventReports(ctx context.Context, eventID int64, ownerView bool) (total, followUps int, firstSeen, lastAct time.Time, err error) {
	query := `
SELECT COUNT(1),
       COALESCE(SUM(CASE WHEN em.relation = 'SAME_STORY' THEN 1 ELSE 0 END), 0),
       COALESCE(MIN(em.occurred_at), ''),
       COALESCE(MAX(em.occurred_at), '')
FROM event_materials em
JOIN materials m ON m.id = em.material_id
WHERE em.event_id = ?`
	if !ownerView {
		query += ` AND ` + publicMaterialExistsSQL
	}
	var minStr, maxStr string
	if err := s.db.QueryRowContext(ctx, query, eventID).Scan(&total, &followUps, &minStr, &maxStr); err != nil {
		return 0, 0, time.Time{}, time.Time{}, fmt.Errorf("summarize visible reports for event %d: %w", eventID, err)
	}
	if minStr != "" {
		firstSeen = parseTimestamp(minStr)
	}
	if maxStr != "" {
		lastAct = parseTimestamp(maxStr)
	}
	return total, followUps, firstSeen, lastAct, nil
}

func (s *Store) isMaterialPubliclyVisible(ctx context.Context, materialID int64) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(1)
FROM materials m
WHERE m.id = ? AND `+publicMaterialExistsSQL, materialID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check material %d public visibility: %w", materialID, err)
	}
	return exists > 0, nil
}

func (s *Store) lookupPublicFallbackEventText(ctx context.Context, eventID int64) (string, string, error) {
	var title, summary string
	err := s.db.QueryRowContext(ctx, `
SELECT sel.zh_title, sel.zh_summary
FROM event_materials em
JOIN material_selections sel ON sel.material_id = em.material_id
JOIN interests i ON i.id = sel.interest_id
WHERE em.event_id = ?
  AND sel.selected = 1
  AND sel.status = 'selected'
  AND i.enabled = 1
  AND i.visibility = 'public'
ORDER BY em.occurred_at ASC, sel.id ASC
LIMIT 1`, eventID).Scan(&title, &summary)
	if err == nil && strings.TrimSpace(title) != "" {
		return title, summary, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}

	var matTitle, matBody string
	err = s.db.QueryRowContext(ctx, `
SELECT m.title, m.body
FROM event_materials em
JOIN materials m ON m.id = em.material_id
WHERE em.event_id = ?
  AND `+publicMaterialExistsSQL+`
ORDER BY em.occurred_at ASC, m.id ASC
LIMIT 1`, eventID).Scan(&matTitle, &matBody)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return matTitle, excerptText(matBody, 160), nil
}

func (s *Store) listEventTimelineItems(ctx context.Context, eventID int64, ownerView bool, order domain.TimelineOrder) ([]domain.EventTimelineItem, error) {
	query := `
SELECT m.id, m.title, m.url, m.body, m.source_id, src.name, src.tier,
       em.relation, em.reason, m.published_at, em.occurred_at
FROM event_materials em
JOIN materials m ON m.id = em.material_id
JOIN sources src ON src.id = m.source_id
WHERE em.event_id = ?`
	if !ownerView {
		query += ` AND ` + publicMaterialExistsSQL
	}
	if order == domain.TimelineOrderAsc {
		query += ` ORDER BY em.occurred_at ASC, m.id ASC`
	} else {
		query += ` ORDER BY em.occurred_at DESC, m.id DESC`
	}

	rows, err := s.db.QueryContext(ctx, query, eventID)
	if err != nil {
		return nil, fmt.Errorf("list timeline for event %d: %w", eventID, err)
	}
	defer rows.Close()

	out := []domain.EventTimelineItem{}
	for rows.Next() {
		var (
			item    domain.EventTimelineItem
			body    string
			tierInt int
			relStr  string
			pubStr  string
			occStr  string
		)
		if err := rows.Scan(
			&item.MaterialID, &item.Title, &item.URL, &body, &item.SourceID, &item.SourceName, &tierInt,
			&relStr, &item.Reason, &pubStr, &occStr,
		); err != nil {
			return nil, err
		}
		item.Excerpt = excerptText(body, 220)
		item.SourceTier = domain.SourceTier(tierInt)
		item.Relation = domain.EventRelation(relStr)
		item.PublishedAt = parseTimestamp(pubStr)
		item.OccurredAt = parseTimestamp(occStr)
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(out) > 0 {
		interestMap, err := s.listInterestsBySource(ctx, ownerView)
		if err != nil {
			return nil, err
		}
		for i := range out {
			out[i].Interests = interestMap[out[i].SourceID]
		}
	}
	return out, nil
}

func (s *Store) listSelectionsForEvent(ctx context.Context, eventID int64, ownerView bool) ([]domain.SelectedCard, error) {
	query := `
SELECT sel.id, sel.material_id, i.id, i.name, i.slug, i.visibility,
       sel.zh_title, m.title, sel.zh_summary, sel.selection_reason, sel.average_score,
       src.name, src.tier, m.url, m.published_at, sel.updated_at, em.relation
FROM event_materials em
JOIN material_selections sel ON sel.material_id = em.material_id
JOIN materials m ON m.id = sel.material_id
JOIN sources src ON src.id = m.source_id
JOIN interests i ON i.id = sel.interest_id
WHERE em.event_id = ?
  AND sel.selected = 1
  AND sel.status = 'selected'`
	if !ownerView {
		query += `
  AND i.enabled = 1
  AND i.visibility = 'public'`
	}
	query += ` ORDER BY em.occurred_at DESC, sel.id DESC`

	rows, err := s.db.QueryContext(ctx, query, eventID)
	if err != nil {
		return nil, fmt.Errorf("list selections for event %d: %w", eventID, err)
	}
	defer rows.Close()

	out := []domain.SelectedCard{}
	for rows.Next() {
		var (
			card        domain.SelectedCard
			visStr      string
			tierInt     int
			pubStr      string
			selectedStr string
			relStr      string
		)
		if err := rows.Scan(
			&card.SelectionID, &card.MaterialID, &card.InterestID, &card.InterestName, &card.InterestSlug, &visStr,
			&card.ZhTitle, &card.OriginalTitle, &card.ZhSummary, &card.SelectionReason, &card.AverageScore,
			&card.SourceName, &tierInt, &card.URL, &pubStr, &selectedStr, &relStr,
		); err != nil {
			return nil, err
		}
		card.InterestVis = domain.Visibility(visStr)
		card.SourceTier = domain.SourceTier(tierInt)
		card.PublishedAt = parseTimestamp(pubStr)
		card.SelectedAt = parseTimestamp(selectedStr)
		card.EventID = eventID
		card.EventRelation = domain.EventRelation(relStr)
		card.IsFollowUp = card.EventRelation == domain.EventRelationSameStory
		out = append(out, card)
	}
	return out, rows.Err()
}

func excerptText(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	runes := []rune(s)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return s
}

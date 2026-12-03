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
	"github.com/huiyeo/yao-hot/internal/vector"
)

// HeatQualification tracks a global 事件 that reached a 热度驱动 关注领域's 48-hour independent 信源 minimum.
type HeatQualification struct {
	EventID                  int64
	InterestID               int64
	RepresentativeMaterialID int64
	UniqueSourceCount        int
	QualifiedAt              time.Time
	CrossDomainChecked       bool
	CrossDomainCheckedAt     *time.Time
}

// HeatEventMember represents one 资料 attached to a global 事件 within the 48-hour evaluation window.
type HeatEventMember struct {
	Material   domain.Material
	OccurredAt time.Time
	Reviewed   bool
	Relation   domain.EventRelation
	InInterest bool
}

// HeatQualificationCandidate pairs a global 事件 with a 热度驱动 关注领域 that either newly meets
// the 48-hour independent 信源 minimum or has pending scoring/writing/cross-domain work to resume.
type HeatQualificationCandidate struct {
	EventID       int64
	Interest      domain.Interest
	Qualification *HeatQualification
}

// IsHeatDrivenOnlySource reports whether a 信源 is mounted to at least one enabled 热度驱动 关注领域
// and zero enabled 逐条评分 关注领域.
func (s *Store) IsHeatDrivenOnlySource(ctx context.Context, sourceID int64) (bool, error) {
	var heatCount, perItemCount int
	err := s.db.QueryRowContext(ctx, `
SELECT
	COALESCE(SUM(CASE WHEN i.selection_mode = 'heat_driven' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN i.selection_mode = 'per_item' THEN 1 ELSE 0 END), 0)
FROM source_interests si
JOIN interests i ON i.id = si.interest_id
WHERE si.source_id = ?
  AND i.enabled = 1`, sourceID).Scan(&heatCount, &perItemCount)
	if err != nil {
		return false, fmt.Errorf("check heat_driven only source %d: %w", sourceID, err)
	}
	return heatCount > 0 && perItemCount == 0, nil
}

// ListUngroupedHeatDrivenMaterials returns a bounded batch of 资料 (id > afterID) that do not yet
// belong to any global 事件 and should be grouped via zero-cost vector/lexical similarity:
// either mounted exclusively to enabled 热度驱动 关注领域, or mounted to both modes where all
// enabled 逐条评分 关注领域 were already prescreened without producing a selection.
func (s *Store) ListUngroupedHeatDrivenMaterials(ctx context.Context, afterID int64, limit int) ([]domain.Material, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT `+materialSelectColumns+`
FROM materials m
JOIN sources src ON src.id = m.source_id
JOIN source_interests si ON si.source_id = m.source_id
JOIN interests i ON i.id = si.interest_id
WHERE m.id > ?
  AND i.enabled = 1
  AND i.selection_mode = 'heat_driven'
  AND NOT EXISTS (
    SELECT 1 FROM event_materials em WHERE em.material_id = m.id
  )
  AND NOT EXISTS (
    SELECT 1
    FROM source_interests si2
    JOIN interests i2 ON i2.id = si2.interest_id
    WHERE si2.source_id = m.source_id
      AND i2.enabled = 1
      AND i2.selection_mode = 'per_item'
      AND (
        NOT EXISTS (
          SELECT 1 FROM material_prescreens p
          WHERE p.material_id = m.id AND p.interest_id = i2.id
        )
        OR EXISTS (
          SELECT 1 FROM material_selections sel
          WHERE sel.material_id = m.id AND sel.interest_id = i2.id
        )
      )
  )
ORDER BY m.id ASC
LIMIT ?`, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("list ungrouped heat_driven materials: %w", err)
	}
	defer rows.Close()

	out := []domain.Material{}
	for rows.Next() {
		mat, err := scanMaterial(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, mat)
	}
	return out, rows.Err()
}

// ListHeatDrivenCandidates finds all (事件, 热度驱动关注领域) pairs that either:
// 1. Are already qualified and still have pending/scored heat selection or unchecked cross-domain discovery, OR
// 2. Are not yet qualified but currently have >= heat_min_sources distinct mounted 信源 within the 48-hour window.
func (s *Store) ListHeatDrivenCandidates(ctx context.Context, now time.Time) ([]HeatQualificationCandidate, error) {
	heatInterests, err := s.listEnabledInterestsByMode(ctx, domain.SelectionModeHeatDriven)
	if err != nil {
		return nil, err
	}
	if len(heatInterests) == 0 {
		return nil, nil
	}

	const window = time.Duration(domain.HeatWindowHours) * time.Hour
	// Use a slight 2-hour SQL prefilter margin; exact [0, 48h) bounds are enforced with time.Time in Go.
	sqlCutoff := now.Add(-(window + 2*time.Hour)).In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	var out []HeatQualificationCandidate
	for _, it := range heatInterests {
		minSources := it.HeatMinSources
		if minSources <= 0 {
			minSources = domain.DefaultHeatMinSources
		}

		// 1. Existing qualifications that still need scoring/writing or cross-domain prescreening.
		resumed, err := s.listPendingHeatQualificationsForInterest(ctx, it)
		if err != nil {
			return nil, err
		}
		seenEvents := make(map[int64]struct{}, len(resumed))
		for _, c := range resumed {
			seenEvents[c.EventID] = struct{}{}
			out = append(out, c)
		}

		// 2. Unqualified recent events with mounted-source reports in the 48h window.
		rows, err := s.db.QueryContext(ctx, `
SELECT em.event_id, m.source_id, em.occurred_at
FROM event_materials em
JOIN materials m ON m.id = em.material_id
JOIN source_interests si ON si.source_id = m.source_id AND si.interest_id = ?
WHERE em.event_id IS NOT NULL
  AND em.occurred_at >= ?
  AND NOT EXISTS (
    SELECT 1 FROM event_heat_qualifications q
    WHERE q.event_id = em.event_id AND q.interest_id = ?
  )
ORDER BY em.event_id ASC`, it.ID, sqlCutoff, it.ID)
		if err != nil {
			return nil, fmt.Errorf("query heat candidates for interest %d: %w", it.ID, err)
		}

		sourcesByEvent := make(map[int64]map[int64]struct{})
		var eventOrder []int64
		for rows.Next() {
			var (
				eid    int64
				srcID  int64
				occStr string
			)
			if err := rows.Scan(&eid, &srcID, &occStr); err != nil {
				rows.Close()
				return nil, err
			}
			occ := parseTimestamp(occStr)
			if occ.IsZero() {
				continue
			}
			age := now.Sub(occ)
			if age < 0 || age >= window {
				continue
			}
			set, ok := sourcesByEvent[eid]
			if !ok {
				set = make(map[int64]struct{})
				sourcesByEvent[eid] = set
				eventOrder = append(eventOrder, eid)
			}
			set[srcID] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		for _, eid := range eventOrder {
			if _, already := seenEvents[eid]; already {
				continue
			}
			if len(sourcesByEvent[eid]) >= minSources {
				out = append(out, HeatQualificationCandidate{
					EventID:  eid,
					Interest: it,
				})
			}
		}
	}
	return out, nil
}

func (s *Store) listPendingHeatQualificationsForInterest(ctx context.Context, it domain.Interest) ([]HeatQualificationCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT q.event_id, q.interest_id, q.representative_material_id, q.unique_source_count,
       q.qualified_at, q.cross_domain_checked, q.cross_domain_checked_at
FROM event_heat_qualifications q
LEFT JOIN material_selections sel
  ON sel.material_id = q.representative_material_id AND sel.interest_id = q.interest_id
WHERE q.interest_id = ?
  AND (
    sel.id IS NULL
    OR sel.status IN ('pending', 'scored')
    OR (sel.status = 'selected' AND q.cross_domain_checked = 0)
  )
ORDER BY q.event_id ASC`, it.ID)
	if err != nil {
		return nil, fmt.Errorf("list pending heat qualifications for interest %d: %w", it.ID, err)
	}
	defer rows.Close()

	var out []HeatQualificationCandidate
	for rows.Next() {
		var (
			q           HeatQualification
			qualStr     string
			checkedInt  int
			checkedStr  string
		)
		if err := rows.Scan(
			&q.EventID, &q.InterestID, &q.RepresentativeMaterialID, &q.UniqueSourceCount,
			&qualStr, &checkedInt, &checkedStr,
		); err != nil {
			return nil, err
		}
		q.QualifiedAt = parseTimestamp(qualStr)
		q.CrossDomainChecked = checkedInt != 0
		if checkedStr != "" {
			if t := parseTimestamp(checkedStr); !t.IsZero() {
				q.CrossDomainCheckedAt = &t
			}
		}
		qualCopy := q
		out = append(out, HeatQualificationCandidate{
			EventID:       q.EventID,
			Interest:      it,
			Qualification: &qualCopy,
		})
	}
	return out, rows.Err()
}

func (s *Store) listEnabledInterestsByMode(ctx context.Context, mode domain.SelectionMode) ([]domain.Interest, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+interestSelectColumns+`
FROM interests i
WHERE i.enabled = 1 AND i.selection_mode = ?
ORDER BY i.id ASC`, string(mode))
	if err != nil {
		return nil, fmt.Errorf("list enabled %s interests: %w", mode, err)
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

// GetEventBasicInfo returns the stored title and summary of a global 事件.
func (s *Store) GetEventBasicInfo(ctx context.Context, eventID int64) (string, string, error) {
	var title, summary string
	err := s.db.QueryRowContext(ctx, `SELECT title, summary FROM events WHERE id = ?`, eventID).Scan(&title, &summary)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("get event %d info: %w", eventID, err)
	}
	return title, summary, nil
}

// ListHeatEventMembers48h returns all 资料 attached to eventID within the exact [0, 48h) window
// relative to now, marking which members belong to 信源 mounted to interestID.
func (s *Store) ListHeatEventMembers48h(ctx context.Context, eventID, interestID int64, now time.Time) ([]HeatEventMember, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+materialSelectColumns+`,
       em.occurred_at, em.reviewed, em.relation,
       EXISTS (
         SELECT 1 FROM source_interests si
         WHERE si.source_id = m.source_id AND si.interest_id = ?
       ) AS in_interest
FROM event_materials em
JOIN materials m ON m.id = em.material_id
JOIN sources src ON src.id = m.source_id
WHERE em.event_id = ?
ORDER BY em.occurred_at ASC, m.id ASC`, interestID, eventID)
	if err != nil {
		return nil, fmt.Errorf("list 48h members for event %d: %w", eventID, err)
	}
	defer rows.Close()

	const window = time.Duration(domain.HeatWindowHours) * time.Hour
	var out []HeatEventMember
	for rows.Next() {
		var (
			m            domain.Material
			tierInt      int
			pubStr       string
			colStr       string
			occStr       string
			reviewedInt  int
			relStr       string
			inInterest   int
		)
		if err := rows.Scan(
			&m.ID, &m.SourceID, &m.SourceName, &tierInt,
			&m.Title, &m.URL, &m.CanonicalURL, &m.ContentFingerprint, &m.Body,
			&pubStr, &colStr,
			&occStr, &reviewedInt, &relStr, &inInterest,
		); err != nil {
			return nil, err
		}
		occ := parseTimestamp(occStr)
		if occ.IsZero() {
			continue
		}
		age := now.Sub(occ)
		if age < 0 || age >= window {
			continue
		}
		m.SourceTier = domain.SourceTier(tierInt)
		m.PublishedAt = parseTimestamp(pubStr)
		m.CollectedAt = parseTimestamp(colStr)
		out = append(out, HeatEventMember{
			Material:   m,
			OccurredAt: occ,
			Reviewed:   reviewedInt != 0,
			Relation:   domain.EventRelation(relStr),
			InInterest: inInterest != 0,
		})
	}
	return out, rows.Err()
}

// ApplyHeatEventMemberReview transactionally applies the event_group member review verdict:
// - Marks roundupIDs as ROUNDUP (event_id = NULL, reviewed = 1).
// - Detaches each removeID into its own standalone global 事件 (reviewed = 1).
// - Marks kept members reviewed = 1, updates event title/summary/centroid/timestamps, and refreshes heat.
func (s *Store) ApplyHeatEventMemberReview(
	ctx context.Context,
	eventID int64,
	keepIDs, removeIDs, roundupIDs []int64,
	eventTitle, eventSummary, reason string,
	now time.Time,
) error {
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin member review tx: %w", err)
	}
	defer tx.Rollback()

	for _, matID := range roundupIDs {
		if _, err := tx.ExecContext(ctx, `
UPDATE event_materials
SET event_id = NULL, relation = 'ROUNDUP', reviewed = 1, reason = ?
WHERE material_id = ? AND event_id = ?`,
			reviewReasonOrDefault(reason, "归组模型复核：多事件综合稿，移出单事件"), matID, eventID,
		); err != nil {
			return fmt.Errorf("mark roundup member %d: %w", matID, err)
		}
	}

	for _, matID := range removeIDs {
		if err := detachMemberToStandaloneEventTx(ctx, tx, eventID, matID, reviewReasonOrDefault(reason, "归组模型复核：误合并资料，拆分为独立事件"), now); err != nil {
			return err
		}
	}

	for _, matID := range keepIDs {
		if _, err := tx.ExecContext(ctx, `
UPDATE event_materials
SET reviewed = 1
WHERE material_id = ? AND event_id = ?`, matID, eventID); err != nil {
			return fmt.Errorf("mark kept member %d reviewed: %w", matID, err)
		}
	}

	// Recompute seed_material_id, first_seen_at, last_activity_at, and centroid for eventID.
	var (
		seedID   sql.NullInt64
		firstStr string
		lastStr  string
	)
	if err := tx.QueryRowContext(ctx, `
SELECT
  (SELECT material_id FROM event_materials WHERE event_id = ? ORDER BY occurred_at ASC, material_id ASC LIMIT 1),
  COALESCE(MIN(occurred_at), ''),
  COALESCE(MAX(occurred_at), '')
FROM event_materials
WHERE event_id = ?`, eventID, eventID).Scan(&seedID, &firstStr, &lastStr); err != nil {
		return fmt.Errorf("recompute event %d bounds: %w", eventID, err)
	}

	// Recompute centroid embedding from remaining members (preferring the most recent embedding model).
	var (
		embModel string
		embBlob  []byte
		embDims  int
		embCount int
	)
	embRows, err := tx.QueryContext(ctx, `
SELECT me.model, me.vector
FROM event_materials em
JOIN material_embeddings me ON me.material_id = em.material_id
WHERE em.event_id = ?
ORDER BY em.occurred_at DESC, em.material_id DESC`, eventID)
	if err != nil {
		return fmt.Errorf("load kept embeddings for event %d: %w", eventID, err)
	}
	var vecs [][]float32
	for embRows.Next() {
		var (
			m    string
			blob []byte
		)
		if err := embRows.Scan(&m, &blob); err != nil {
			embRows.Close()
			return err
		}
		if m == "" || len(blob) == 0 {
			continue
		}
		if embModel == "" {
			embModel = m
		}
		if m != embModel {
			continue
		}
		if v, decErr := vector.DecodeFloat32s(blob); decErr == nil && len(v) > 0 {
			vecs = append(vecs, v)
		}
	}
	embRows.Close()
	if len(vecs) > 0 {
		if centroid := vector.AverageVectors(vecs); len(centroid) > 0 {
			embBlob = vector.EncodeFloat32s(centroid)
			embDims = len(centroid)
			embCount = len(vecs)
		}
	} else {
		embModel = ""
	}

	var curTitle, curSummary, curFirst, curLast string
	var curSeed sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
SELECT title, summary, seed_material_id, first_seen_at, last_activity_at
FROM events WHERE id = ?`, eventID).Scan(&curTitle, &curSummary, &curSeed, &curFirst, &curLast); err != nil {
		return fmt.Errorf("load event %d for review update: %w", eventID, err)
	}

	nextTitle := curTitle
	if t := strings.TrimSpace(eventTitle); t != "" {
		nextTitle = t
	}
	nextSummary := curSummary
	if s := strings.TrimSpace(eventSummary); s != "" {
		nextSummary = s
	}
	nextSeed := curSeed
	if curSeed.Valid {
		// Check if curSeed is still in eventID; if detached/roundup, replace with earliest kept member.
		var stillMember int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM event_materials WHERE event_id = ? AND material_id = ?`, eventID, curSeed.Int64).Scan(&stillMember); err != nil {
			return err
		}
		if stillMember == 0 {
			nextSeed = seedID
		}
	} else {
		nextSeed = seedID
	}
	nextFirst := curFirst
	if firstStr != "" {
		nextFirst = firstStr
	}
	nextLast := curLast
	if lastStr != "" {
		nextLast = lastStr
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE events
SET title = ?, summary = ?, seed_material_id = ?,
    embedding_model = ?, embedding_dims = ?, embedding_vector = ?, embedding_count = ?,
    first_seen_at = ?, last_activity_at = ?, updated_at = ?
WHERE id = ?`,
		nextTitle, nextSummary, nextSeed,
		embModel, embDims, embBlob, embCount,
		nextFirst, nextLast, nowTS, eventID,
	); err != nil {
		return fmt.Errorf("update event %d after member review: %w", eventID, err)
	}

	if _, _, err := updateEventHeatTx(ctx, tx, eventID, now, true); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit member review tx: %w", err)
	}
	return nil
}

func detachMemberToStandaloneEventTx(ctx context.Context, tx *sql.Tx, oldEventID, matID int64, reason string, now time.Time) error {
	var (
		title      string
		body       string
		occStr     string
		embModel   sql.NullString
		embDims    sql.NullInt64
		embBlob    []byte
	)
	err := tx.QueryRowContext(ctx, `
SELECT m.title, m.body, em.occurred_at, me.model, me.dims, me.vector
FROM event_materials em
JOIN materials m ON m.id = em.material_id
LEFT JOIN material_embeddings me ON me.material_id = m.id
WHERE em.material_id = ? AND em.event_id = ?`, matID, oldEventID).Scan(&title, &body, &occStr, &embModel, &embDims, &embBlob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load detached member %d: %w", matID, err)
	}

	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	modelStr := ""
	dims := 0
	embCount := 0
	if embModel.Valid && embModel.String != "" && len(embBlob) > 0 {
		modelStr = embModel.String
		dims = int(embDims.Int64)
		embCount = 1
	} else {
		embBlob = nil
	}

	res, err := tx.ExecContext(ctx, `
INSERT INTO events (
	title, summary, seed_material_id,
	embedding_model, embedding_dims, embedding_vector, embedding_count,
	heat, unique_sources, first_seen_at, last_activity_at, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?, ?)`,
		strings.TrimSpace(title), excerptText(body, 160), matID,
		modelStr, dims, embBlob, embCount,
		occStr, occStr, nowTS, nowTS,
	)
	if err != nil {
		return fmt.Errorf("create detached standalone event for material %d: %w", matID, err)
	}
	newEventID, err := res.LastInsertId()
	if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE event_materials
SET event_id = ?, relation = 'INITIAL', reviewed = 1, reason = ?
WHERE material_id = ?`, newEventID, reason, matID); err != nil {
		return fmt.Errorf("rebind detached member %d to event %d: %w", matID, newEventID, err)
	}

	if _, _, err := updateEventHeatTx(ctx, tx, newEventID, now, true); err != nil {
		return err
	}
	return nil
}

func reviewReasonOrDefault(reason, fallback string) string {
	if s := strings.TrimSpace(reason); s != "" {
		return s
	}
	return fallback
}

// MarkHeatEventQualified marks eventID as a "达标热门事件" (ADR-0006 retention flag), records its
// per-interest qualification with the chosen 代表资料, and ensures a pending material_selections row exists.
func (s *Store) MarkHeatEventQualified(
	ctx context.Context,
	eventID, interestID, repMaterialID int64,
	uniqueSources int,
	now time.Time,
) (HeatQualification, error) {
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return HeatQualification{}, fmt.Errorf("begin mark heat qualified: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
UPDATE events
SET qualified_hot = 1,
    qualified_hot_at = CASE WHEN qualified_hot_at = '' THEN ? ELSE qualified_hot_at END,
    updated_at = ?
WHERE id = ?`, ts, ts, eventID); err != nil {
		return HeatQualification{}, fmt.Errorf("mark event %d qualified_hot: %w", eventID, err)
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO event_heat_qualifications (
	event_id, interest_id, representative_material_id, unique_source_count,
	qualified_at, cross_domain_checked, cross_domain_checked_at, updated_at
) VALUES (?, ?, ?, ?, ?, 0, '', ?)
ON CONFLICT(event_id, interest_id) DO UPDATE SET
	unique_source_count = excluded.unique_source_count,
	updated_at = excluded.updated_at`,
		eventID, interestID, repMaterialID, uniqueSources, ts, ts,
	); err != nil {
		return HeatQualification{}, fmt.Errorf("upsert heat qualification (%d,%d): %w", eventID, interestID, err)
	}

	if _, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO material_selections (
	material_id, interest_id, status, created_at, updated_at
) VALUES (?, ?, 'pending', ?, ?)`,
		repMaterialID, interestID, ts, ts,
	); err != nil {
		return HeatQualification{}, fmt.Errorf("init heat selection (%d,%d): %w", repMaterialID, interestID, err)
	}

	if err := tx.Commit(); err != nil {
		return HeatQualification{}, fmt.Errorf("commit mark heat qualified: %w", err)
	}

	return HeatQualification{
		EventID:                  eventID,
		InterestID:               interestID,
		RepresentativeMaterialID: repMaterialID,
		UniqueSourceCount:        uniqueSources,
		QualifiedAt:              now.In(clock.ShanghaiLocation),
	}, nil
}

// PendingCrossDomainSelection pairs a pending/scored cross-domain material_selections row
// with its 代表资料, target 逐条评分 关注领域, and optional global event ID for safe resume.
type PendingCrossDomainSelection struct {
	Selection domain.MaterialSelection
	Material  domain.Material
	Interest  domain.Interest
	EventID   int64
}

// ListCrossDomainTargetInterests returns all enabled 逐条评分 关注领域 eligible for cross-domain
// prescreening from a qualified 热度驱动 事件's 代表资料.
// It enforces:
// 1. Visibility boundary: private-only 代表资料 only targets private 逐条评分 关注领域 (zero guest leak).
// 2. Deduplication: skips interests already checked for this event, already prescreened for repMaterialID,
//    or already having an active 精选 for this event.
func (s *Store) ListCrossDomainTargetInterests(ctx context.Context, eventID, repMaterialID int64) ([]domain.Interest, error) {
	pubVisible, err := s.isMaterialPubliclyVisible(ctx, repMaterialID)
	if err != nil {
		return nil, err
	}

	query := `
SELECT ` + interestSelectColumns + `
FROM interests i
WHERE i.enabled = 1
  AND i.selection_mode = 'per_item'`
	if !pubVisible {
		query += `
  AND i.visibility = 'private'`
	}
	query += `
  AND NOT EXISTS (
    SELECT 1 FROM event_cross_domain_checks cdc
    WHERE cdc.event_id = ? AND cdc.target_interest_id = i.id
  )
  AND NOT EXISTS (
    SELECT 1 FROM material_prescreens p
    WHERE p.material_id = ? AND p.interest_id = i.id
  )
  AND NOT EXISTS (
    SELECT 1
    FROM event_materials em
    JOIN material_selections sel ON sel.material_id = em.material_id
    WHERE em.event_id = ?
      AND sel.interest_id = i.id
      AND sel.selected = 1
      AND sel.status = 'selected'
  )
ORDER BY i.id ASC`

	rows, err := s.db.QueryContext(ctx, query, eventID, repMaterialID, eventID)
	if err != nil {
		return nil, fmt.Errorf("list cross-domain targets for event %d: %w", eventID, err)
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

// SaveCrossDomainCheckResults atomically persists cross-domain 预筛 verdicts, initializes pending
// selections for PASS verdicts, records event-level cross-domain checks, and marks the heat qualification checked.
func (s *Store) SaveCrossDomainCheckResults(
	ctx context.Context,
	eventID, heatInterestID, repMaterialID int64,
	records []domain.PrescreenRecord,
	now time.Time,
) error {
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin save cross-domain checks: %w", err)
	}
	defer tx.Rollback()

	for _, rec := range records {
		if !rec.Verdict.Valid() {
			return fmt.Errorf("invalid prescreen verdict %q", rec.Verdict)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO material_prescreens (material_id, interest_id, verdict, reason, created_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(material_id, interest_id) DO UPDATE SET
	verdict = excluded.verdict,
	reason = excluded.reason`,
			repMaterialID, rec.InterestID, string(rec.Verdict), rec.Reason, ts,
		); err != nil {
			return fmt.Errorf("upsert cross-domain prescreen (%d,%d): %w", repMaterialID, rec.InterestID, err)
		}

		if rec.Verdict == domain.PrescreenPass {
			if _, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO material_selections (
	material_id, interest_id, status, created_at, updated_at
) VALUES (?, ?, 'pending', ?, ?)`,
				repMaterialID, rec.InterestID, ts, ts,
			); err != nil {
				return fmt.Errorf("init cross-domain selection (%d,%d): %w", repMaterialID, rec.InterestID, err)
			}
		}

		if _, err := tx.ExecContext(ctx, `
INSERT INTO event_cross_domain_checks (
	event_id, target_interest_id, source_material_id, verdict, checked_at
) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(event_id, target_interest_id) DO UPDATE SET
	source_material_id = excluded.source_material_id,
	verdict = excluded.verdict,
	checked_at = excluded.checked_at`,
			eventID, rec.InterestID, repMaterialID, string(rec.Verdict), ts,
		); err != nil {
			return fmt.Errorf("record cross-domain check (%d,%d): %w", eventID, rec.InterestID, err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE event_heat_qualifications
SET cross_domain_checked = 1, cross_domain_checked_at = ?, updated_at = ?
WHERE event_id = ? AND interest_id = ?`,
		ts, ts, eventID, heatInterestID,
	); err != nil {
		return fmt.Errorf("mark heat qualification cross-domain checked (%d,%d): %w", eventID, heatInterestID, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit cross-domain checks: %w", err)
	}
	return nil
}

// MarkHeatCrossDomainChecked marks a heat qualification as cross-domain checked when no targets required prescreening.
func (s *Store) MarkHeatCrossDomainChecked(ctx context.Context, eventID, heatInterestID int64, now time.Time) error {
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
UPDATE event_heat_qualifications
SET cross_domain_checked = 1, cross_domain_checked_at = ?, updated_at = ?
WHERE event_id = ? AND interest_id = ?`,
		ts, ts, eventID, heatInterestID,
	)
	if err != nil {
		return fmt.Errorf("mark cross-domain checked (%d,%d): %w", eventID, heatInterestID, err)
	}
	return nil
}

// ListPendingCrossDomainSelections returns bounded batches of pending/scored 逐条评分 selections
// created via cross-domain discovery (where the material's source is not directly mounted to that interest)
// so interrupted scoring/writing resumes cleanly after 预算熔断 recovery or transient errors.
func (s *Store) ListPendingCrossDomainSelections(ctx context.Context, afterSelID int64, limit int) ([]PendingCrossDomainSelection, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT `+selectionSelectColumns+`,
       COALESCE(em.event_id, 0)
FROM material_selections sel
JOIN interests i ON i.id = sel.interest_id
JOIN materials m ON m.id = sel.material_id
LEFT JOIN event_materials em ON em.material_id = sel.material_id
WHERE sel.id > ?
  AND sel.status IN ('pending', 'scored')
  AND i.enabled = 1
  AND i.selection_mode = 'per_item'
  AND NOT EXISTS (
    SELECT 1 FROM source_interests si
    WHERE si.source_id = m.source_id AND si.interest_id = sel.interest_id
  )
ORDER BY sel.id ASC
LIMIT ?`, afterSelID, limit)
	if err != nil {
		return nil, fmt.Errorf("list pending cross-domain selections: %w", err)
	}
	defer rows.Close()

	type rawItem struct {
		sel     domain.MaterialSelection
		eventID int64
	}
	var raw []rawItem
	for rows.Next() {
		var (
			rec         domain.MaterialSelection
			score1      sql.NullInt64
			score2      sql.NullInt64
			selectedInt int
			statusStr   string
			createdStr  string
			updatedStr  string
			eventID     int64
		)
		if err := rows.Scan(
			&rec.ID, &rec.MaterialID, &rec.InterestID, &rec.InterestName, &rec.InterestSlug,
			&score1, &rec.Score1Reason, &score2, &rec.Score2Reason,
			&rec.AverageScore, &rec.ThresholdApplied, &selectedInt,
			&rec.ZhTitle, &rec.ZhSummary, &rec.SelectionReason, &rec.LastError, &statusStr,
			&createdStr, &updatedStr, &eventID,
		); err != nil {
			return nil, err
		}
		if score1.Valid {
			v := int(score1.Int64)
			rec.Score1 = &v
		}
		if score2.Valid {
			v := int(score2.Int64)
			rec.Score2 = &v
		}
		rec.Selected = selectedInt != 0
		rec.Status = domain.SelectionStatus(statusStr)
		rec.CreatedAt = parseTimestamp(createdStr)
		rec.UpdatedAt = parseTimestamp(updatedStr)
		raw = append(raw, rawItem{sel: rec, eventID: eventID})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]PendingCrossDomainSelection, 0, len(raw))
	for _, r := range raw {
		mat, err := s.GetMaterial(ctx, r.sel.MaterialID)
		if err != nil {
			return nil, err
		}
		it, err := s.GetInterest(ctx, r.sel.InterestID)
		if err != nil {
			return nil, err
		}
		out = append(out, PendingCrossDomainSelection{
			Selection: r.sel,
			Material:  mat,
			Interest:  it,
			EventID:   r.eventID,
		})
	}
	return out, nil
}

func (s *Store) lookupPublicHeatQualification(ctx context.Context, eventID int64) (bool, *time.Time, error) {
	var qualTS sql.NullString
	err := s.db.QueryRowContext(ctx, `
SELECT MIN(q.qualified_at)
FROM event_heat_qualifications q
JOIN interests i ON i.id = q.interest_id
WHERE q.event_id = ?
  AND i.enabled = 1
  AND i.visibility = 'public'`, eventID).Scan(&qualTS)
	if errors.Is(err, sql.ErrNoRows) || !qualTS.Valid || qualTS.String == "" {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("lookup public heat qualification for event %d: %w", eventID, err)
	}
	t := parseTimestamp(qualTS.String)
	if t.IsZero() {
		return true, nil, nil
	}
	return true, &t, nil
}

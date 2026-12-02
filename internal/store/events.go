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

// SaveMaterialEmbedding persists a float32 embedding vector for a 资料 in SQLite.
func (s *Store) SaveMaterialEmbedding(ctx context.Context, materialID int64, model string, vec []float32, now time.Time) error {
	if len(vec) == 0 {
		return errors.New("embedding vector is empty")
	}
	blob := vector.EncodeFloat32s(vec)
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	_, err := s.db.ExecContext(ctx, `
INSERT INTO material_embeddings (material_id, model, dims, vector, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(material_id) DO UPDATE SET
	model = excluded.model,
	dims = excluded.dims,
	vector = excluded.vector,
	updated_at = excluded.updated_at`,
		materialID, model, len(vec), blob, ts,
	)
	if err != nil {
		return fmt.Errorf("save material embedding %d: %w", materialID, err)
	}
	return nil
}

// GetMaterialEmbedding loads the persisted model name and float32 vector for a 资料.
// Returns (nil, "", nil) when no embedding has been saved.
func (s *Store) GetMaterialEmbedding(ctx context.Context, materialID int64) ([]float32, string, error) {
	var (
		model string
		blob  []byte
	)
	err := s.db.QueryRowContext(ctx, `
SELECT model, vector FROM material_embeddings WHERE material_id = ?`, materialID).Scan(&model, &blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("get material embedding %d: %w", materialID, err)
	}
	vec, err := vector.DecodeFloat32s(blob)
	if err != nil {
		return nil, "", fmt.Errorf("decode material embedding %d: %w", materialID, err)
	}
	return vec, model, nil
}

// GetMaterialEmbeddingInfo returns metadata (without raw floats) for diagnostics.
func (s *Store) GetMaterialEmbeddingInfo(ctx context.Context, materialID int64) (*domain.MaterialEmbeddingInfo, error) {
	var (
		info       domain.MaterialEmbeddingInfo
		updatedStr string
	)
	err := s.db.QueryRowContext(ctx, `
SELECT material_id, model, dims, updated_at FROM material_embeddings WHERE material_id = ?`, materialID).Scan(
		&info.MaterialID, &info.Model, &info.Dims, &updatedStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get material embedding info %d: %w", materialID, err)
	}
	info.UpdatedAt = parseTimestamp(updatedStr)
	return &info, nil
}

// ListMaterialsSince returns all 资料 collected at or after cutoff (for 14-day embedding recompute).
func (s *Store) ListMaterialsSince(ctx context.Context, cutoff time.Time) ([]domain.Material, error) {
	cutoffTS := cutoff.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	rows, err := s.db.QueryContext(ctx, `
SELECT `+materialSelectColumns+`
FROM materials m
JOIN sources src ON src.id = m.source_id
WHERE m.collected_at >= ?
ORDER BY m.id ASC`, cutoffTS)
	if err != nil {
		return nil, fmt.Errorf("list materials since %s: %w", cutoffTS, err)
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
	return out, rows.Err()
}

// RefreshEventCentroidsSince recomputes centroid embedding vectors for active global 事件
// whose last_activity_at >= cutoff using the latest embeddings for model.
func (s *Store) RefreshEventCentroidsSince(ctx context.Context, cutoff time.Time, model string, now time.Time) (int, error) {
	cutoffTS := cutoff.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	rows, err := s.db.QueryContext(ctx, `
SELECT id FROM events WHERE last_activity_at >= ? ORDER BY id ASC`, cutoffTS)
	if err != nil {
		return 0, fmt.Errorf("list events for centroid refresh: %w", err)
	}
	defer rows.Close()

	var eventIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		eventIDs = append(eventIDs, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	refreshed := 0
	for _, eid := range eventIDs {
		vecRows, err := s.db.QueryContext(ctx, `
SELECT me.vector
FROM event_materials em
JOIN material_embeddings me ON me.material_id = em.material_id
WHERE em.event_id = ? AND me.model = ?`, eid, model)
		if err != nil {
			return refreshed, fmt.Errorf("load member embeddings for event %d: %w", eid, err)
		}
		var vecs [][]float32
		for vecRows.Next() {
			var blob []byte
			if err := vecRows.Scan(&blob); err != nil {
				vecRows.Close()
				return refreshed, err
			}
			v, decErr := vector.DecodeFloat32s(blob)
			if decErr == nil && len(v) > 0 {
				vecs = append(vecs, v)
			}
		}
		vecRows.Close()
		if len(vecs) == 0 {
			continue
		}
		centroid := vector.AverageVectors(vecs)
		if len(centroid) == 0 {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `
UPDATE events
SET embedding_model = ?, embedding_dims = ?, embedding_vector = ?, embedding_count = ?, updated_at = ?
WHERE id = ?`, model, len(centroid), vector.EncodeFloat32s(centroid), len(vecs), ts, eid); err != nil {
			return refreshed, fmt.Errorf("update event %d centroid: %w", eid, err)
		}
		refreshed++
	}
	return refreshed, nil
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

// CreateEventWithMaterial creates a new global 事件 seeded by mat and records its initial heat snapshot.
func (s *Store) CreateEventWithMaterial(
	ctx context.Context,
	mat domain.Material,
	title, summary string,
	embModel string,
	embVec []float32,
	recallMode domain.RecallMode,
	reviewed bool,
	reason string,
	now time.Time,
) (domain.MaterialEventGrouping, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		title = strings.TrimSpace(mat.Title)
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		summary = excerptText(mat.Body, 160)
	}
	occurredAt := mat.CollectedAt
	if occurredAt.IsZero() {
		occurredAt = now
	}
	occTS := occurredAt.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	var embBlob []byte
	var embDims, embCount int
	if len(embVec) > 0 && embModel != "" {
		embBlob = vector.EncodeFloat32s(embVec)
		embDims = len(embVec)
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
		title, summary, mat.ID,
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
		mat.ID, eventID, string(domain.EventRelationInitial), string(recallMode), boolToInt(reviewed), reason, occTS, nowTS,
	); err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("insert initial event_material: %w", err)
	}

	if _, _, err := updateEventHeatTx(ctx, tx, eventID, now, true); err != nil {
		return domain.MaterialEventGrouping{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("commit create event: %w", err)
	}

	return domain.MaterialEventGrouping{
		MaterialID: mat.ID,
		EventID:    &eventID,
		EventTitle: title,
		Relation:   domain.EventRelationInitial,
		RecallMode: recallMode,
		Reviewed:   reviewed,
		Reason:     reason,
		OccurredAt: occurredAt.In(clock.ShanghaiLocation),
		CreatedAt:  now.In(clock.ShanghaiLocation),
	}, nil
}

// AttachMaterialToEvent attaches mat to an existing global 事件 as SAME_OCCURRENCE or SAME_STORY,
// updates centroid embedding, last_activity_at, and records the updated heat snapshot.
func (s *Store) AttachMaterialToEvent(
	ctx context.Context,
	eventID int64,
	mat domain.Material,
	relation domain.EventRelation,
	embModel string,
	embVec []float32,
	recallMode domain.RecallMode,
	reviewed bool,
	reason string,
	now time.Time,
) (domain.MaterialEventGrouping, error) {
	if relation != domain.EventRelationSameOccurrence && relation != domain.EventRelationSameStory {
		return domain.MaterialEventGrouping{}, fmt.Errorf("invalid attach relation %q", relation)
	}
	occurredAt := mat.CollectedAt
	if occurredAt.IsZero() {
		occurredAt = now
	}
	occTS := occurredAt.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("begin attach material: %w", err)
	}
	defer tx.Rollback()

	var (
		evTitle      string
		curModel     string
		curBlob      []byte
		curCount     int
		curLastStr   string
	)
	if err := tx.QueryRowContext(ctx, `
SELECT title, embedding_model, embedding_vector, embedding_count, last_activity_at
FROM events WHERE id = ?`, eventID).Scan(&evTitle, &curModel, &curBlob, &curCount, &curLastStr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.MaterialEventGrouping{}, ErrNotFound
		}
		return domain.MaterialEventGrouping{}, fmt.Errorf("load event %d: %w", eventID, err)
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO event_materials (
	material_id, event_id, relation, recall_mode, reviewed, reason, occurred_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		mat.ID, eventID, string(relation), string(recallMode), boolToInt(reviewed), reason, occTS, nowTS,
	); err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("insert event_material (%d,%d): %w", eventID, mat.ID, err)
	}

	nextLast := curLastStr
	if occurredAt.After(parseTimestamp(curLastStr)) {
		nextLast = occTS
	}

	// Update running centroid vector when model matches or event had no embedding yet.
	nextModel := curModel
	nextBlob := curBlob
	nextDims := len(curBlob) / 4
	nextCount := curCount
	if len(embVec) > 0 && embModel != "" {
		if curModel == "" || len(curBlob) == 0 || curModel != embModel {
			nextModel = embModel
			nextBlob = vector.EncodeFloat32s(embVec)
			nextDims = len(embVec)
			nextCount = 1
		} else if existingVec, decErr := vector.DecodeFloat32s(curBlob); decErr == nil && len(existingVec) == len(embVec) {
			updated := vector.RunningMean(existingVec, curCount, embVec)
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
		nextModel, nextDims, nextBlob, nextCount, nextLast, nowTS, eventID,
	); err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("update event %d metadata: %w", eventID, err)
	}

	if _, _, err := updateEventHeatTx(ctx, tx, eventID, now, true); err != nil {
		return domain.MaterialEventGrouping{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("commit attach material: %w", err)
	}

	return domain.MaterialEventGrouping{
		MaterialID: mat.ID,
		EventID:    &eventID,
		EventTitle: evTitle,
		Relation:   relation,
		RecallMode: recallMode,
		Reviewed:   reviewed,
		Reason:     reason,
		OccurredAt: occurredAt.In(clock.ShanghaiLocation),
		CreatedAt:  now.In(clock.ShanghaiLocation),
	}, nil
}

// RecordRoundupMaterial marks a 资料 as a multi-event ROUNDUP (event_id = NULL) so it never merges
// into any single 事件 and will not be re-billed on future pipeline passes.
func (s *Store) RecordRoundupMaterial(
	ctx context.Context,
	mat domain.Material,
	recallMode domain.RecallMode,
	reviewed bool,
	reason string,
	now time.Time,
) (domain.MaterialEventGrouping, error) {
	occurredAt := mat.CollectedAt
	if occurredAt.IsZero() {
		occurredAt = now
	}
	occTS := occurredAt.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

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
		mat.ID, string(domain.EventRelationRoundup), string(recallMode), boolToInt(reviewed), reason, occTS, nowTS,
	)
	if err != nil {
		return domain.MaterialEventGrouping{}, fmt.Errorf("record roundup material %d: %w", mat.ID, err)
	}
	return domain.MaterialEventGrouping{
		MaterialID: mat.ID,
		EventID:    nil,
		Relation:   domain.EventRelationRoundup,
		RecallMode: recallMode,
		Reviewed:   reviewed,
		Reason:     reason,
		OccurredAt: occurredAt.In(clock.ShanghaiLocation),
		CreatedAt:  now.In(clock.ShanghaiLocation),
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

// computeEventHeatAt calculates the global 48-hour deduplicated independent 信源 热度
// with a 24-hour half-life as of now.
func computeEventHeatAt(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, eventID int64, now time.Time) (float64, int, error) {
	rows, err := q.QueryContext(ctx, `
SELECT m.source_id, em.occurred_at
FROM event_materials em
JOIN materials m ON m.id = em.material_id
WHERE em.event_id = ?`, eventID)
	if err != nil {
		return 0, 0, fmt.Errorf("query event %d sources for heat: %w", eventID, err)
	}
	defer rows.Close()

	const window = time.Duration(domain.HeatWindowHours) * time.Hour
	latestBySource := make(map[int64]time.Time)
	for rows.Next() {
		var (
			srcID  int64
			occStr string
		)
		if err := rows.Scan(&srcID, &occStr); err != nil {
			return 0, 0, err
		}
		occ := parseTimestamp(occStr)
		if occ.IsZero() {
			continue
		}
		age := now.Sub(occ)
		if age >= window {
			continue
		}
		if prev, ok := latestBySource[srcID]; !ok || occ.After(prev) {
			latestBySource[srcID] = occ
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	var heat float64
	for _, occ := range latestBySource {
		ageHours := now.Sub(occ).Hours()
		if ageHours < 0 {
			ageHours = 0
		}
		heat += math.Pow(2, -ageHours/domain.HeatHalfLifeHours)
	}
	return heat, len(latestBySource), nil
}

func updateEventHeatTx(ctx context.Context, tx *sql.Tx, eventID int64, now time.Time, recordSnapshot bool) (float64, int, error) {
	heat, uniqueSources, err := computeEventHeatAt(ctx, tx, eventID, now)
	if err != nil {
		return 0, 0, err
	}
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
UPDATE events SET heat = ?, unique_sources = ?, updated_at = ? WHERE id = ?`,
		heat, uniqueSources, nowTS, eventID,
	); err != nil {
		return 0, 0, fmt.Errorf("update event %d heat: %w", eventID, err)
	}
	if recordSnapshot {
		if _, err := recordHeatSnapshotTx(ctx, tx, eventID, heat, uniqueSources, now); err != nil {
			return 0, 0, err
		}
	}
	return heat, uniqueSources, nil
}

func recordHeatSnapshotTx(ctx context.Context, tx *sql.Tx, eventID int64, heat float64, uniqueSources int, now time.Time) (bool, error) {
	var (
		lastHeat   float64
		lastUnique int
		lastRecStr string
	)
	err := tx.QueryRowContext(ctx, `
SELECT heat, unique_source_count, recorded_at
FROM event_heat_snapshots
WHERE event_id = ?
ORDER BY recorded_at DESC, id DESC
LIMIT 1`, eventID).Scan(&lastHeat, &lastUnique, &lastRecStr)
	if err == nil {
		lastTime := parseTimestamp(lastRecStr)
		if now.Sub(lastTime) < 5*time.Minute && math.Abs(lastHeat-heat) < 0.01 && lastUnique == uniqueSources {
			return false, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read last heat snapshot for event %d: %w", eventID, err)
	}

	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
INSERT INTO event_heat_snapshots (event_id, heat, unique_source_count, recorded_at)
VALUES (?, ?, ?, ?)`, eventID, heat, uniqueSources, nowTS); err != nil {
		return false, fmt.Errorf("insert heat snapshot for event %d: %w", eventID, err)
	}
	return true, nil
}

func excerptText(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	runes := []rune(s)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return s
}

// RefreshHeatSnapshots recalculates 48-hour decayed 热度 for all recently active global 事件,
// records point-in-time snapshots for 6-hour trend comparisons, and prunes snapshots older than 14 days.
func (s *Store) RefreshHeatSnapshots(ctx context.Context, now time.Time) (domain.HeatRefreshSummary, error) {
	cutoff := now.Add(-time.Duration(domain.EventRecallWindowDays) * 24 * time.Hour)
	cutoffTS := cutoff.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.HeatRefreshSummary{}, fmt.Errorf("begin refresh heat snapshots: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
SELECT id FROM events
WHERE last_activity_at >= ? OR heat > 0
ORDER BY id ASC`, cutoffTS)
	if err != nil {
		return domain.HeatRefreshSummary{}, fmt.Errorf("list events for heat refresh: %w", err)
	}
	var eventIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return domain.HeatRefreshSummary{}, err
		}
		eventIDs = append(eventIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return domain.HeatRefreshSummary{}, err
	}

	var summary domain.HeatRefreshSummary
	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	for _, eid := range eventIDs {
		heat, uniqueSources, err := computeEventHeatAt(ctx, tx, eid, now)
		if err != nil {
			return summary, err
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE events SET heat = ?, unique_sources = ?, updated_at = ? WHERE id = ?`,
			heat, uniqueSources, nowTS, eid,
		); err != nil {
			return summary, fmt.Errorf("update event %d heat: %w", eid, err)
		}
		recorded, err := recordHeatSnapshotTx(ctx, tx, eid, heat, uniqueSources, now)
		if err != nil {
			return summary, err
		}
		summary.EvaluatedEvents++
		if recorded {
			summary.SnapshotsRecorded++
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM event_heat_snapshots WHERE recorded_at < ?`, cutoffTS); err != nil {
		return summary, fmt.Errorf("prune old heat snapshots: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return summary, fmt.Errorf("commit heat snapshots: %w", err)
	}
	return summary, nil
}

// ListHotEvents returns the global 热点事件榜 ranked by live 48-hour decayed 热度 as of now.
// When ownerView is false (访客), SQL strictly excludes any 事件 that lacks at least one
// attached 资料 mounted to an enabled public 关注领域.
func (s *Store) ListHotEvents(ctx context.Context, ownerView bool, now time.Time, limit int) ([]domain.HotEvent, error) {
	if limit <= 0 {
		limit = 20
	}
	windowCutoff := now.Add(-time.Duration(domain.HeatWindowHours) * time.Hour)
	cutoffTS := windowCutoff.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	query := `
SELECT e.id, e.title, e.summary, e.seed_material_id, e.first_seen_at, e.last_activity_at
FROM events e
WHERE e.last_activity_at >= ?`
	if !ownerView {
		query += `
  AND EXISTS (
    SELECT 1
    FROM event_materials em
    JOIN materials m ON m.id = em.material_id
    JOIN source_interests si ON si.source_id = m.source_id
    JOIN interests i ON i.id = si.interest_id
    WHERE em.event_id = e.id
      AND i.enabled = 1
      AND i.visibility = 'public'
  )`
	}
	query += ` ORDER BY e.last_activity_at DESC, e.id DESC`

	rows, err := s.db.QueryContext(ctx, query, cutoffTS)
	if err != nil {
		return nil, fmt.Errorf("list hot events: %w", err)
	}
	defer rows.Close()

	type rawEvent struct {
		id          int64
		title       string
		summary     string
		seedMatID   sql.NullInt64
		firstSeenAt time.Time
		lastActAt   time.Time
	}
	var candidates []rawEvent
	for rows.Next() {
		var (
			r       rawEvent
			firstTS string
			lastTS  string
		)
		if err := rows.Scan(&r.id, &r.title, &r.summary, &r.seedMatID, &firstTS, &lastTS); err != nil {
			return nil, err
		}
		r.firstSeenAt = parseTimestamp(firstTS)
		r.lastActAt = parseTimestamp(lastTS)
		candidates = append(candidates, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]domain.HotEvent, 0, len(candidates))
	for _, r := range candidates {
		ev, err := s.buildHotEvent(ctx, r.id, r.title, r.summary, r.seedMatID, r.firstSeenAt, r.lastActAt, ownerView, now)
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
// and report/progression timeline ordered either "desc" (最新在前) or "asc" (最早在前).
// Returns ErrNotFound when the event does not exist or is invisible to 访客.
func (s *Store) GetEventDetail(ctx context.Context, eventID int64, ownerView bool, order string, now time.Time) (domain.EventDetail, error) {
	if order != "asc" {
		order = "desc"
	}

	query := `
SELECT e.id, e.title, e.summary, e.seed_material_id, e.first_seen_at, e.last_activity_at
FROM events e
WHERE e.id = ?`
	if !ownerView {
		query += `
  AND EXISTS (
    SELECT 1
    FROM event_materials em
    JOIN materials m ON m.id = em.material_id
    JOIN source_interests si ON si.source_id = m.source_id
    JOIN interests i ON i.id = si.interest_id
    WHERE em.event_id = e.id
      AND i.enabled = 1
      AND i.visibility = 'public'
  )`
	}

	var (
		id        int64
		title     string
		summary   string
		seedMatID sql.NullInt64
		firstTS   string
		lastTS    string
	)
	err := s.db.QueryRowContext(ctx, query, eventID).Scan(&id, &title, &summary, &seedMatID, &firstTS, &lastTS)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.EventDetail{}, ErrNotFound
	}
	if err != nil {
		return domain.EventDetail{}, fmt.Errorf("get event %d: %w", eventID, err)
	}

	hot, err := s.buildHotEvent(ctx, id, title, summary, seedMatID, parseTimestamp(firstTS), parseTimestamp(lastTS), ownerView, now)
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

func (s *Store) buildHotEvent(
	ctx context.Context,
	eventID int64,
	title, summary string,
	seedMatID sql.NullInt64,
	firstSeenAt, lastActAt time.Time,
	ownerView bool,
	now time.Time,
) (domain.HotEvent, error) {
	heat, uniqueSources, err := computeEventHeatAt(ctx, s.db, eventID, now)
	if err != nil {
		return domain.HotEvent{}, err
	}

	prevHeat, hasBaseline, err := s.lookupHeatBaseline6h(ctx, eventID, now)
	if err != nil {
		return domain.HotEvent{}, err
	}

	trend := domain.HeatTrendSteady
	if heat > 0 {
		compareWindow := time.Duration(domain.HeatCompareHours) * time.Hour
		if !hasBaseline && now.Sub(firstSeenAt) < compareWindow {
			trend = domain.HeatTrendNew
		} else if heat > prevHeat+0.05 {
			trend = domain.HeatTrendRising
		}
	}

	visibleReports, followUps, err := s.countVisibleEventReports(ctx, eventID, ownerView)
	if err != nil {
		return domain.HotEvent{}, err
	}

	// Prevent private seed text from leaking into mixed events when viewed by 访客.
	if !ownerView && seedMatID.Valid {
		pubSeed, err := s.isMaterialPubliclyVisible(ctx, seedMatID.Int64)
		if err != nil {
			return domain.HotEvent{}, err
		}
		if !pubSeed {
			pubTitle, pubSummary, err := s.lookupPublicFallbackEventText(ctx, eventID)
			if err != nil {
				return domain.HotEvent{}, err
			}
			if pubTitle != "" {
				title = pubTitle
			}
			if pubSummary != "" {
				summary = pubSummary
			}
		}
	}

	return domain.HotEvent{
		ID:                 eventID,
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
		FirstSeenAt:        firstSeenAt,
		LastActivityAt:     lastActAt,
	}, nil
}

func (s *Store) lookupHeatBaseline6h(ctx context.Context, eventID int64, now time.Time) (float64, bool, error) {
	target := now.Add(-time.Duration(domain.HeatCompareHours) * time.Hour)
	targetTS := target.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	var prev float64
	err := s.db.QueryRowContext(ctx, `
SELECT heat
FROM event_heat_snapshots
WHERE event_id = ? AND recorded_at <= ?
ORDER BY recorded_at DESC, id DESC
LIMIT 1`, eventID, targetTS).Scan(&prev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("lookup 6h heat baseline for event %d: %w", eventID, err)
	}
	return prev, true, nil
}

func (s *Store) countVisibleEventReports(ctx context.Context, eventID int64, ownerView bool) (total, followUps int, err error) {
	query := `
SELECT COUNT(1), COALESCE(SUM(CASE WHEN em.relation = 'SAME_STORY' THEN 1 ELSE 0 END), 0)
FROM event_materials em
JOIN materials m ON m.id = em.material_id
WHERE em.event_id = ?`
	if !ownerView {
		query += `
  AND EXISTS (
    SELECT 1
    FROM source_interests si
    JOIN interests i ON i.id = si.interest_id
    WHERE si.source_id = m.source_id
      AND i.enabled = 1
      AND i.visibility = 'public'
  )`
	}
	if err := s.db.QueryRowContext(ctx, query, eventID).Scan(&total, &followUps); err != nil {
		return 0, 0, fmt.Errorf("count visible reports for event %d: %w", eventID, err)
	}
	return total, followUps, nil
}

func (s *Store) isMaterialPubliclyVisible(ctx context.Context, materialID int64) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(1)
FROM materials m
JOIN source_interests si ON si.source_id = m.source_id
JOIN interests i ON i.id = si.interest_id
WHERE m.id = ?
  AND i.enabled = 1
  AND i.visibility = 'public'`, materialID).Scan(&exists)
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
  AND EXISTS (
    SELECT 1
    FROM source_interests si
    JOIN interests i ON i.id = si.interest_id
    WHERE si.source_id = m.source_id
      AND i.enabled = 1
      AND i.visibility = 'public'
  )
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

func (s *Store) listEventTimelineItems(ctx context.Context, eventID int64, ownerView bool, order string) ([]domain.EventTimelineItem, error) {
	query := `
SELECT m.id, m.title, m.url, m.body, m.source_id, src.name, src.tier,
       em.relation, em.reason, m.published_at, em.occurred_at
FROM event_materials em
JOIN materials m ON m.id = em.material_id
JOIN sources src ON src.id = m.source_id
WHERE em.event_id = ?`
	if !ownerView {
		query += `
  AND EXISTS (
    SELECT 1
    FROM source_interests si
    JOIN interests i ON i.id = si.interest_id
    WHERE si.source_id = m.source_id
      AND i.enabled = 1
      AND i.visibility = 'public'
  )`
	}
	if order == "asc" {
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



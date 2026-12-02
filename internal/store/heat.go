package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

type queryable interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// computeEventHeatAt calculates the 48-hour deduplicated independent 信源 热度
// with a 24-hour half-life as of now. When ownerView is false (访客), private-only
// sources are strictly excluded so private reports never affect guest visibility or counts.
func computeEventHeatAt(ctx context.Context, q queryable, eventID int64, ownerView bool, now time.Time) (float64, int, error) {
	query := `
SELECT m.source_id, em.occurred_at
FROM event_materials em
JOIN materials m ON m.id = em.material_id
WHERE em.event_id = ?`
	if !ownerView {
		query += ` AND ` + publicMaterialExistsSQL
	}

	rows, err := q.QueryContext(ctx, query, eventID)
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
		if age < 0 || age >= window {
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
		heat += math.Pow(2, -ageHours/domain.HeatHalfLifeHours)
	}
	return heat, len(latestBySource), nil
}

func updateEventHeatTx(ctx context.Context, tx *sql.Tx, eventID int64, now time.Time, recordSnapshot bool) (float64, int, error) {
	heat, uniqueSources, err := computeEventHeatAt(ctx, tx, eventID, true, now)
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
		heat, uniqueSources, err := computeEventHeatAt(ctx, tx, eid, true, now)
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

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// EmbeddingMaterialInput is a bounded projection of a 资料 for cursor-batched embedding recomputation (ADR-0003).
type EmbeddingMaterialInput struct {
	ID          int64
	Title       string
	BodyExcerpt string
}

// ListMaterialsSinceBatch returns a bounded cursor batch (id > afterID) of 资料 collected at or after cutoff,
// truncating body text in SQL to bound heap usage during 14-day embedding recomputation (ADR-0003).
func (s *Store) ListMaterialsSinceBatch(ctx context.Context, cutoff time.Time, afterID int64, limit int) ([]EmbeddingMaterialInput, error) {
	if limit <= 0 {
		limit = 100
	}
	cutoffTS := cutoff.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	rows, err := s.db.QueryContext(ctx, `
SELECT id, title, substr(body, 1, 4000)
FROM materials
WHERE collected_at >= ? AND id > ?
ORDER BY id ASC
LIMIT ?`, cutoffTS, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("list materials batch since %s: %w", cutoffTS, err)
	}
	defer rows.Close()

	out := make([]EmbeddingMaterialInput, 0, limit)
	for rows.Next() {
		var m EmbeddingMaterialInput
		if err := rows.Scan(&m.ID, &m.Title, &m.BodyExcerpt); err != nil {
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

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/huiyeo/yao-hot/internal/domain"
)

// ListMaterialDiagnostics returns recent 资料 along with their 预筛 verdicts,
// dual-blind scoring records, selection outcomes, and paid model usage ledger.
func (s *Store) ListMaterialDiagnostics(ctx context.Context, limit int) ([]domain.MaterialDiagnostic, error) {
	materials, err := s.ListMaterials(ctx, true, limit)
	if err != nil {
		return nil, err
	}
	out := make([]domain.MaterialDiagnostic, 0, len(materials))
	for _, mat := range materials {
		diag, err := s.buildMaterialDiagnostic(ctx, mat)
		if err != nil {
			return nil, err
		}
		out = append(out, diag)
	}
	return out, nil
}

// GetMaterialDiagnostic loads full diagnostics for a single 资料 by ID.
func (s *Store) GetMaterialDiagnostic(ctx context.Context, materialID int64) (domain.MaterialDiagnostic, error) {
	mat, err := s.GetMaterial(ctx, materialID)
	if err != nil {
		return domain.MaterialDiagnostic{}, err
	}
	return s.buildMaterialDiagnostic(ctx, mat)
}

// GetMaterial loads a single 资料 with its mounted 关注领域 (owner scope).
func (s *Store) GetMaterial(ctx context.Context, id int64) (domain.Material, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT m.id, m.source_id, src.name, src.tier,
       m.title, m.url, COALESCE(m.canonical_url, ''), m.content_fingerprint,
       m.body, m.published_at, m.collected_at
FROM materials m
JOIN sources src ON src.id = m.source_id
WHERE m.id = ?`, id)

	var (
		m       domain.Material
		tierInt int
		pubText string
		colText string
	)
	err := row.Scan(
		&m.ID, &m.SourceID, &m.SourceName, &tierInt,
		&m.Title, &m.URL, &m.CanonicalURL, &m.ContentFingerprint,
		&m.Body, &pubText, &colText,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Material{}, ErrNotFound
	}
	if err != nil {
		return domain.Material{}, fmt.Errorf("get material %d: %w", id, err)
	}
	m.SourceTier = domain.SourceTier(tierInt)
	m.PublishedAt = parseTimestamp(pubText)
	m.CollectedAt = parseTimestamp(colText)

	interestMap, err := s.listInterestsBySource(ctx, true)
	if err != nil {
		return domain.Material{}, err
	}
	m.Interests = interestMap[m.SourceID]
	return m, nil
}

func (s *Store) buildMaterialDiagnostic(ctx context.Context, mat domain.Material) (domain.MaterialDiagnostic, error) {
	prescreens, err := s.ListPrescreensForMaterial(ctx, mat.ID)
	if err != nil {
		return domain.MaterialDiagnostic{}, err
	}
	selections, err := s.ListSelectionsForMaterial(ctx, mat.ID)
	if err != nil {
		return domain.MaterialDiagnostic{}, err
	}
	logs, err := s.ListUsageLogsForMaterial(ctx, mat.ID)
	if err != nil {
		return domain.MaterialDiagnostic{}, err
	}

	var totalCost float64
	var totalIn, totalOut int64
	for _, l := range logs {
		totalCost += l.CostUSD
		totalIn += l.InputTokens
		totalOut += l.OutputTokens
	}
	return domain.MaterialDiagnostic{
		Material:       mat,
		Prescreens:     prescreens,
		Selections:     selections,
		UsageLogs:      logs,
		TotalCostUSD:   totalCost,
		TotalInputTok:  totalIn,
		TotalOutputTok: totalOut,
	}, nil
}

// ListPrescreensForMaterial returns all persisted 预筛 records for one 资料.
func (s *Store) ListPrescreensForMaterial(ctx context.Context, materialID int64) ([]domain.PrescreenRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT p.material_id, p.interest_id, i.name, i.slug, p.verdict, p.reason, p.created_at
FROM material_prescreens p
JOIN interests i ON i.id = p.interest_id
WHERE p.material_id = ?
ORDER BY p.interest_id ASC`, materialID)
	if err != nil {
		return nil, fmt.Errorf("list prescreens for material %d: %w", materialID, err)
	}
	defer rows.Close()

	out := []domain.PrescreenRecord{}
	for rows.Next() {
		var (
			rec        domain.PrescreenRecord
			verdictStr string
			createdStr string
		)
		if err := rows.Scan(
			&rec.MaterialID, &rec.InterestID, &rec.InterestName, &rec.InterestSlug,
			&verdictStr, &rec.Reason, &createdStr,
		); err != nil {
			return nil, err
		}
		rec.Verdict = domain.PrescreenVerdict(verdictStr)
		rec.CreatedAt = parseTimestamp(createdStr)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ListSelectionsForMaterial returns all scoring/selection records for one 资料.
func (s *Store) ListSelectionsForMaterial(ctx context.Context, materialID int64) ([]domain.MaterialSelection, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT sel.id, sel.material_id, sel.interest_id, i.name, i.slug,
       sel.score1, sel.score1_reason, sel.score2, sel.score2_reason,
       sel.average_score, sel.threshold_applied, sel.selected,
       sel.zh_title, sel.zh_summary, sel.selection_reason, sel.status,
       sel.created_at, sel.updated_at
FROM material_selections sel
JOIN interests i ON i.id = sel.interest_id
WHERE sel.material_id = ?
ORDER BY sel.interest_id ASC`, materialID)
	if err != nil {
		return nil, fmt.Errorf("list selections for material %d: %w", materialID, err)
	}
	defer rows.Close()

	out := []domain.MaterialSelection{}
	for rows.Next() {
		rec, err := scanMaterialSelection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ListUsageLogsForMaterial returns all paid model calls billed to one 资料.
func (s *Store) ListUsageLogsForMaterial(ctx context.Context, materialID int64) ([]domain.ModelUsageLog, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT u.id, u.material_id, u.interest_id, COALESCE(i.name, ''),
       u.step, u.attempt, u.model, u.input_tokens, u.output_tokens, u.cost_usd, u.month, u.created_at
FROM model_usage_logs u
LEFT JOIN interests i ON i.id = u.interest_id
WHERE u.material_id = ?
ORDER BY u.id ASC`, materialID)
	if err != nil {
		return nil, fmt.Errorf("list usage logs for material %d: %w", materialID, err)
	}
	defer rows.Close()

	out := []domain.ModelUsageLog{}
	for rows.Next() {
		var (
			rec        domain.ModelUsageLog
			matID      sql.NullInt64
			intID      sql.NullInt64
			stepStr    string
			createdStr string
		)
		if err := rows.Scan(
			&rec.ID, &matID, &intID, &rec.InterestName,
			&stepStr, &rec.Attempt, &rec.Model, &rec.InputTokens, &rec.OutputTokens, &rec.CostUSD, &rec.Month, &createdStr,
		); err != nil {
			return nil, err
		}
		if matID.Valid {
			v := matID.Int64
			rec.MaterialID = &v
		}
		if intID.Valid {
			v := intID.Int64
			rec.InterestID = &v
		}
		rec.Step = domain.ModelStep(stepStr)
		rec.CreatedAt = parseTimestamp(createdStr)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func scanMaterialSelection(row scannable) (domain.MaterialSelection, error) {
	var (
		rec         domain.MaterialSelection
		score1      sql.NullInt64
		score2      sql.NullInt64
		selectedInt int
		statusStr   string
		createdStr  string
		updatedStr  string
	)
	if err := row.Scan(
		&rec.ID, &rec.MaterialID, &rec.InterestID, &rec.InterestName, &rec.InterestSlug,
		&score1, &rec.Score1Reason, &score2, &rec.Score2Reason,
		&rec.AverageScore, &rec.ThresholdApplied, &selectedInt,
		&rec.ZhTitle, &rec.ZhSummary, &rec.SelectionReason, &statusStr,
		&createdStr, &updatedStr,
	); err != nil {
		return domain.MaterialSelection{}, err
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
	return rec, nil
}

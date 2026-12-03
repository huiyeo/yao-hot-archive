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
SELECT `+materialSelectColumns+`
FROM materials m
JOIN sources src ON src.id = m.source_id
WHERE m.id = ?`, id)

	m, err := scanMaterial(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Material{}, ErrNotFound
	}
	if err != nil {
		return domain.Material{}, fmt.Errorf("get material %d: %w", id, err)
	}

	interestMap, err := s.listInterestsBySource(ctx, true)
	if err != nil {
		return domain.Material{}, err
	}
	m.Interests = interestMap[m.SourceID]
	return m, nil
}

func (s *Store) buildMaterialDiagnostic(ctx context.Context, mat domain.Material) (domain.MaterialDiagnostic, error) {
	embInfo, err := s.GetMaterialEmbeddingInfo(ctx, mat.ID)
	if err != nil {
		return domain.MaterialDiagnostic{}, err
	}
	grouping, err := s.GetMaterialEventGrouping(ctx, mat.ID)
	if err != nil {
		return domain.MaterialDiagnostic{}, err
	}
	prescreens, err := s.ListPrescreensForMaterial(ctx, mat.ID)
	if err != nil {
		return domain.MaterialDiagnostic{}, err
	}
	selections, err := s.ListSelectionsForMaterial(ctx, mat.ID)
	if err != nil {
		return domain.MaterialDiagnostic{}, err
	}
	correctionLogs, err := s.ListCorrectionLogsForMaterial(ctx, mat.ID)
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
		Embedding:      embInfo,
		EventGrouping:  grouping,
		Prescreens:     prescreens,
		Selections:     selections,
		CorrectionLogs: correctionLogs,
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

const selectionSelectColumns = `
sel.id, sel.material_id, sel.interest_id, i.name, i.slug,
sel.score1, sel.score1_reason, sel.score2, sel.score2_reason,
sel.average_score, sel.threshold_applied, sel.selected,
sel.zh_title, sel.zh_summary, sel.selection_reason, sel.last_error, sel.status,
sel.manual_locked, sel.manual_decision, sel.manual_score, sel.manual_note, sel.manual_updated_at,
sel.created_at, sel.updated_at`

// ListSelectionsForMaterial returns all scoring/selection records for one 资料.
func (s *Store) ListSelectionsForMaterial(ctx context.Context, materialID int64) ([]domain.MaterialSelection, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+selectionSelectColumns+`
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

type selectionScanState struct {
	rec              domain.MaterialSelection
	score1           sql.NullInt64
	score2           sql.NullInt64
	selectedInt      int
	statusStr        string
	manualLockedInt  int
	manualDecStr     string
	manualScore      sql.NullFloat64
	manualUpdatedStr string
	createdStr       string
	updatedStr       string
}

func (s *selectionScanState) dests() []any {
	return []any{
		&s.rec.ID, &s.rec.MaterialID, &s.rec.InterestID, &s.rec.InterestName, &s.rec.InterestSlug,
		&s.score1, &s.rec.Score1Reason, &s.score2, &s.rec.Score2Reason,
		&s.rec.AverageScore, &s.rec.ThresholdApplied, &s.selectedInt,
		&s.rec.ZhTitle, &s.rec.ZhSummary, &s.rec.SelectionReason, &s.rec.LastError, &s.statusStr,
		&s.manualLockedInt, &s.manualDecStr, &s.manualScore, &s.rec.ManualNote, &s.manualUpdatedStr,
		&s.createdStr, &s.updatedStr,
	}
}

func (s *selectionScanState) build() domain.MaterialSelection {
	if s.score1.Valid {
		v := int(s.score1.Int64)
		s.rec.Score1 = &v
	}
	if s.score2.Valid {
		v := int(s.score2.Int64)
		s.rec.Score2 = &v
	}
	s.rec.Selected = s.selectedInt != 0
	s.rec.Status = domain.SelectionStatus(s.statusStr)
	s.rec.ManualLocked = s.manualLockedInt != 0
	s.rec.ManualDecision = domain.ManualSelectionAction(s.manualDecStr)
	if s.manualScore.Valid {
		v := s.manualScore.Float64
		s.rec.ManualScore = &v
	}
	if s.manualUpdatedStr != "" {
		if t := parseTimestamp(s.manualUpdatedStr); !t.IsZero() {
			s.rec.ManualUpdatedAt = &t
		}
	}
	s.rec.CreatedAt = parseTimestamp(s.createdStr)
	s.rec.UpdatedAt = parseTimestamp(s.updatedStr)
	return s.rec
}

func scanMaterialSelection(row scannable) (domain.MaterialSelection, error) {
	var st selectionScanState
	if err := row.Scan(st.dests()...); err != nil {
		return domain.MaterialSelection{}, err
	}
	return st.build(), nil
}

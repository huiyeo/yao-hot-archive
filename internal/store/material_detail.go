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
)

// GetMaterialDetail returns the visibility-filtered detail view for a single 资料.
// For 访客 (ownerView == false), materials that do not satisfy publicMaterialExistsSQL
// return ErrNotFound so private-only materials are strictly hidden.
func (s *Store) GetMaterialDetail(ctx context.Context, materialID int64, ownerView bool) (domain.MaterialDetail, error) {
	query := `
SELECT ` + materialSelectColumns + `
FROM materials m
JOIN sources src ON src.id = m.source_id
WHERE m.id = ?`
	if !ownerView {
		query += ` AND ` + publicMaterialExistsSQL
	}

	mat, err := scanMaterial(s.db.QueryRowContext(ctx, query, materialID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MaterialDetail{}, ErrNotFound
	}
	if err != nil {
		return domain.MaterialDetail{}, fmt.Errorf("get material detail %d: %w", materialID, err)
	}

	interests, err := s.listVisibleInterestsForMaterial(ctx, mat.ID, mat.SourceID, ownerView)
	if err != nil {
		return domain.MaterialDetail{}, err
	}
	mat.Interests = interests

	selections, err := s.listVisibleSelectionsForMaterial(ctx, mat.ID, ownerView)
	if err != nil {
		return domain.MaterialDetail{}, err
	}

	eventLink, err := s.getVisibleEventLinkForMaterial(ctx, mat.ID, ownerView)
	if err != nil {
		return domain.MaterialDetail{}, err
	}

	displayTitle := mat.Title
	for _, sel := range selections {
		if strings.TrimSpace(sel.ZhTitle) != "" {
			displayTitle = strings.TrimSpace(sel.ZhTitle)
			break
		}
	}

	eligible := len(selections) > 0 || (eventLink != nil && eventLink.QualifiedHot)

	translation, err := s.GetMaterialTranslation(ctx, mat.ID)
	if err != nil {
		return domain.MaterialDetail{}, err
	}

	return domain.MaterialDetail{
		Material:            mat,
		DisplayTitle:        displayTitle,
		Selections:          selections,
		Event:               eventLink,
		Translation:         translation,
		TranslationEligible: eligible,
	}, nil
}

// GetMaterialTranslation returns the persisted on-demand Chinese full-text translation if cached.
func (s *Store) GetMaterialTranslation(ctx context.Context, materialID int64) (*domain.MaterialTranslation, error) {
	var (
		tr         domain.MaterialTranslation
		updatedStr string
	)
	err := s.db.QueryRowContext(ctx, `
SELECT material_id, translated_body, model, updated_at
FROM material_translations
WHERE material_id = ?`, materialID).Scan(&tr.MaterialID, &tr.TranslatedBody, &tr.Model, &updatedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get material translation %d: %w", materialID, err)
	}
	tr.Cached = true
	tr.TranslatedAt = parseTimestamp(updatedStr)
	return &tr, nil
}

// SaveMaterialTranslation persists an on-demand Chinese full-text translation for a 资料.
func (s *Store) SaveMaterialTranslation(ctx context.Context, materialID int64, translatedBody, model string, now time.Time) (domain.MaterialTranslation, error) {
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO material_translations (material_id, translated_body, model, created_at, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(material_id) DO UPDATE SET
	translated_body = excluded.translated_body,
	model = excluded.model,
	updated_at = excluded.updated_at`,
		materialID, translatedBody, model, ts, ts,
	)
	if err != nil {
		return domain.MaterialTranslation{}, fmt.Errorf("save material translation %d: %w", materialID, err)
	}
	return domain.MaterialTranslation{
		MaterialID:     materialID,
		TranslatedBody: translatedBody,
		Model:          model,
		Cached:         false,
		TranslatedAt:   now.In(clock.ShanghaiLocation),
	}, nil
}

func (s *Store) listVisibleInterestsForMaterial(ctx context.Context, materialID, sourceID int64, ownerView bool) ([]domain.InterestSummary, error) {
	query := `
SELECT DISTINCT i.id, i.name, i.slug, i.visibility
FROM interests i
WHERE (
	EXISTS (
		SELECT 1 FROM source_interests si
		WHERE si.source_id = ? AND si.interest_id = i.id
	)
	OR EXISTS (
		SELECT 1 FROM material_selections sel
		WHERE sel.material_id = ? AND sel.interest_id = i.id
		  AND sel.selected = 1 AND sel.status = 'selected'
	)
)`
	if !ownerView {
		query += ` AND i.enabled = 1 AND i.visibility = 'public'`
	}
	query += ` ORDER BY i.id ASC`

	rows, err := s.db.QueryContext(ctx, query, sourceID, materialID)
	if err != nil {
		return nil, fmt.Errorf("list visible interests for material %d: %w", materialID, err)
	}
	defer rows.Close()

	out := []domain.InterestSummary{}
	for rows.Next() {
		var (
			it     domain.InterestSummary
			visStr string
		)
		if err := rows.Scan(&it.ID, &it.Name, &it.Slug, &visStr); err != nil {
			return nil, err
		}
		it.Visibility = domain.Visibility(visStr)
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) listVisibleSelectionsForMaterial(ctx context.Context, materialID int64, ownerView bool) ([]domain.MaterialDetailSelection, error) {
	query := `
SELECT sel.id, i.id, i.name, i.slug, i.visibility,
       sel.zh_title, sel.zh_summary, sel.selection_reason, sel.average_score, sel.updated_at
FROM material_selections sel
JOIN interests i ON i.id = sel.interest_id
WHERE sel.material_id = ?
  AND sel.selected = 1
  AND sel.status = 'selected'`
	if !ownerView {
		query += `
  AND i.enabled = 1
  AND i.visibility = 'public'`
	}
	query += ` ORDER BY sel.average_score DESC, i.id ASC`

	rows, err := s.db.QueryContext(ctx, query, materialID)
	if err != nil {
		return nil, fmt.Errorf("list visible selections for material %d: %w", materialID, err)
	}
	defer rows.Close()

	out := []domain.MaterialDetailSelection{}
	for rows.Next() {
		var (
			item        domain.MaterialDetailSelection
			visStr      string
			selectedStr string
		)
		if err := rows.Scan(
			&item.SelectionID, &item.InterestID, &item.InterestName, &item.InterestSlug, &visStr,
			&item.ZhTitle, &item.ZhSummary, &item.SelectionReason, &item.AverageScore, &selectedStr,
		); err != nil {
			return nil, err
		}
		item.InterestVis = domain.Visibility(visStr)
		item.SelectedAt = parseTimestamp(selectedStr)
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) getVisibleEventLinkForMaterial(ctx context.Context, materialID int64, ownerView bool) (*domain.MaterialEventLink, error) {
	var (
		eventID      sql.NullInt64
		eventTitle   sql.NullString
		seedMatID    sql.NullInt64
		relStr       string
		qualifiedInt sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx, `
SELECT em.event_id, e.title, e.seed_material_id, em.relation, e.qualified_hot
FROM event_materials em
JOIN events e ON e.id = em.event_id
WHERE em.material_id = ?`, materialID).Scan(&eventID, &eventTitle, &seedMatID, &relStr, &qualifiedInt)
	if errors.Is(err, sql.ErrNoRows) || !eventID.Valid {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get event link for material %d: %w", materialID, err)
	}

	title := eventTitle.String
	if !ownerView {
		safeTitle, _, err := s.sanitizeEventTextForGuest(ctx, eventID.Int64, seedMatID, title, "", false)
		if err != nil {
			return nil, err
		}
		title = safeTitle
	}

	return &domain.MaterialEventLink{
		EventID:      eventID.Int64,
		Title:        title,
		Relation:     domain.EventRelation(relStr),
		QualifiedHot: qualifiedInt.Valid && qualifiedInt.Int64 != 0,
	}, nil
}

package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/huiyeo/yao-hot/internal/domain"
)

// ListSelectedCardsByInterest returns promoted 精选 cards for a single 关注领域 without cross-interest deduplication.
// SQL enforces visibility='public' and enabled=1 when ownerView is false (访客).
func (s *Store) ListSelectedCardsByInterest(ctx context.Context, interestID int64, ownerView bool, limit int) ([]domain.SelectedCard, error) {
	if limit <= 0 {
		limit = 50
	}

	query := `
SELECT sel.id, sel.material_id, i.id, i.name, i.slug, i.visibility,
       sel.zh_title, m.title, sel.zh_summary, sel.selection_reason, sel.average_score,
       src.name, src.tier, m.url, m.published_at, sel.updated_at,
       em.event_id, e.title, e.seed_material_id, em.relation
FROM material_selections sel
JOIN materials m ON m.id = sel.material_id
JOIN sources src ON src.id = m.source_id
JOIN interests i ON i.id = sel.interest_id
LEFT JOIN event_materials em ON em.material_id = sel.material_id
LEFT JOIN events e ON e.id = em.event_id
WHERE sel.interest_id = ?
  AND sel.selected = 1
  AND sel.status = 'selected'`
	if !ownerView {
		query += `
  AND i.enabled = 1
  AND i.visibility = 'public'`
	}
	query += `
ORDER BY m.published_at DESC, sel.id DESC
LIMIT ?`

	rows, err := s.db.QueryContext(ctx, query, interestID, limit)
	if err != nil {
		return nil, fmt.Errorf("list selected cards for interest %d: %w", interestID, err)
	}
	defer rows.Close()

	out := []domain.SelectedCard{}
	eventSeedMap := make(map[int64]sql.NullInt64)
	for rows.Next() {
		var (
			card        domain.SelectedCard
			visStr      string
			tierInt     int
			pubText     string
			selectedStr string
			eventID     sql.NullInt64
			eventTitle  sql.NullString
			eventSeedID sql.NullInt64
			eventRel    sql.NullString
		)
		if err := rows.Scan(
			&card.SelectionID, &card.MaterialID, &card.InterestID, &card.InterestName, &card.InterestSlug, &visStr,
			&card.ZhTitle, &card.OriginalTitle, &card.ZhSummary, &card.SelectionReason, &card.AverageScore,
			&card.SourceName, &tierInt, &card.URL, &pubText, &selectedStr,
			&eventID, &eventTitle, &eventSeedID, &eventRel,
		); err != nil {
			return nil, err
		}
		card.InterestVis = domain.Visibility(visStr)
		card.SourceTier = domain.SourceTier(tierInt)
		card.PublishedAt = parseTimestamp(pubText)
		card.SelectedAt = parseTimestamp(selectedStr)
		if eventID.Valid {
			card.EventID = eventID.Int64
			eventSeedMap[card.EventID] = eventSeedID
		}
		if eventTitle.Valid {
			card.EventTitle = eventTitle.String
		}
		if eventRel.Valid {
			card.EventRelation = domain.EventRelation(eventRel.String)
			card.IsFollowUp = card.EventRelation == domain.EventRelationSameStory
		}
		out = append(out, card)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(eventSeedMap) > 0 {
		previewMap := make(map[int64][]domain.EventTimelinePreview, len(eventSeedMap))
		safeTitleMap := make(map[int64]string)
		for eid, seedID := range eventSeedMap {
			previews, err := s.listEventTimelinePreviews(ctx, eid, ownerView, 5)
			if err != nil {
				return nil, err
			}
			previewMap[eid] = previews

			if !ownerView && seedID.Valid {
				pubSeed, err := s.isMaterialPubliclyVisible(ctx, seedID.Int64)
				if err != nil {
					return nil, err
				}
				if !pubSeed {
					if pubTitle, _, err := s.lookupPublicFallbackEventText(ctx, eid); err == nil && pubTitle != "" {
						safeTitleMap[eid] = pubTitle
					}
				}
			}
		}
		for i := range out {
			if out[i].EventID > 0 {
				out[i].EventReports = previewMap[out[i].EventID]
				if safeTitle, ok := safeTitleMap[out[i].EventID]; ok {
					out[i].EventTitle = safeTitle
				}
			}
		}
	}
	return out, nil
}

func (s *Store) listEventTimelinePreviews(ctx context.Context, eventID int64, ownerView bool, limit int) ([]domain.EventTimelinePreview, error) {
	query := `
SELECT m.id, m.title, m.url, src.name, em.relation, em.occurred_at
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
	query += `
ORDER BY em.occurred_at DESC, m.id DESC
LIMIT ?`

	rows, err := s.db.QueryContext(ctx, query, eventID, limit)
	if err != nil {
		return nil, fmt.Errorf("list event %d timeline previews: %w", eventID, err)
	}
	defer rows.Close()

	out := []domain.EventTimelinePreview{}
	for rows.Next() {
		var (
			p      domain.EventTimelinePreview
			relStr string
			occStr string
		)
		if err := rows.Scan(&p.MaterialID, &p.Title, &p.URL, &p.SourceName, &relStr, &occStr); err != nil {
			return nil, err
		}
		p.Relation = domain.EventRelation(relStr)
		p.OccurredAt = parseTimestamp(occStr)
		out = append(out, p)
	}
	return out, rows.Err()
}

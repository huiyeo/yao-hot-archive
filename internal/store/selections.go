package store

import (
	"context"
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
       src.name, src.tier, m.url, m.published_at, sel.updated_at
FROM material_selections sel
JOIN materials m ON m.id = sel.material_id
JOIN sources src ON src.id = m.source_id
JOIN interests i ON i.id = sel.interest_id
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
	for rows.Next() {
		var (
			card        domain.SelectedCard
			visStr      string
			tierInt     int
			pubText     string
			selectedStr string
		)
		if err := rows.Scan(
			&card.SelectionID, &card.MaterialID, &card.InterestID, &card.InterestName, &card.InterestSlug, &visStr,
			&card.ZhTitle, &card.OriginalTitle, &card.ZhSummary, &card.SelectionReason, &card.AverageScore,
			&card.SourceName, &tierInt, &card.URL, &pubText, &selectedStr,
		); err != nil {
			return nil, err
		}
		card.InterestVis = domain.Visibility(visStr)
		card.SourceTier = domain.SourceTier(tierInt)
		card.PublishedAt = parseTimestamp(pubText)
		card.SelectedAt = parseTimestamp(selectedStr)
		out = append(out, card)
	}
	return out, rows.Err()
}

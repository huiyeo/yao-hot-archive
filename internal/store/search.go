package store

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/huiyeo/yao-hot/internal/domain"
)

// isCJKLike reports whether r is a CJK ideograph, Hiragana, Katakana, or Hangul rune
// that should be space-delimited for SQLite FTS5 unicode61 indexing.
func isCJKLike(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

// tokenizeForFTS inserts spaces around CJK runes so SQLite FTS5 unicode61 indexes
// individual Chinese characters cleanly while keeping Latin/alphanumeric words intact.
func tokenizeForFTS(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s) + len(s)/2)
	prevSpace := true
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if isCJKLike(r) {
			if !prevSpace {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			b.WriteByte(' ')
			prevSpace = true
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}

// buildFTS5MatchQuery converts a user search string into a safe SQLite FTS5 MATCH expression.
// For 访客 (ownerView == false), matching is strictly restricted to public columns
// (title, body, public_zh_title, public_zh_summary) so private-interest Chinese writing never matches.
func buildFTS5MatchQuery(raw string, ownerView bool) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ""
	}
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		tok := tokenizeForFTS(f)
		tok = strings.ReplaceAll(tok, `"`, " ")
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		parts = append(parts, `"`+tok+`"`)
	}
	if len(parts) == 0 {
		return ""
	}
	expr := strings.Join(parts, " ")
	if !ownerView {
		return "{title body public_zh_title public_zh_summary} : (" + expr + ")"
	}
	return expr
}

// SyncMaterialFTS refreshes the FTS5 search document for a single 资料,
// separating public vs private Chinese writing columns to preserve guest zero-leak isolation.
func (s *Store) SyncMaterialFTS(ctx context.Context, materialID int64) error {
	var title, body string
	err := s.db.QueryRowContext(ctx, `SELECT title, body FROM materials WHERE id = ?`, materialID).Scan(&title, &body)
	if err != nil {
		// Material deleted or not found: remove any stale FTS row.
		_, _ = s.db.ExecContext(ctx, `DELETE FROM materials_fts WHERE material_id = ?`, materialID)
		return nil
	}

	rows, err := s.db.QueryContext(ctx, `
SELECT sel.zh_title, sel.zh_summary, i.enabled, i.visibility
FROM material_selections sel
JOIN interests i ON i.id = sel.interest_id
WHERE sel.material_id = ?
  AND sel.selected = 1
  AND sel.status = 'selected'
ORDER BY sel.id ASC`, materialID)
	if err != nil {
		return fmt.Errorf("query selections for fts sync %d: %w", materialID, err)
	}
	defer rows.Close()

	var pubTitles, pubSummaries, privTitles, privSummaries []string
	for rows.Next() {
		var (
			zhTitle   string
			zhSummary string
			enabled   int
			vis       string
		)
		if err := rows.Scan(&zhTitle, &zhSummary, &enabled, &vis); err != nil {
			return err
		}
		isPub := enabled == 1 && vis == string(domain.VisibilityPublic)
		if isPub {
			if t := strings.TrimSpace(zhTitle); t != "" {
				pubTitles = append(pubTitles, t)
			}
			if sm := strings.TrimSpace(zhSummary); sm != "" {
				pubSummaries = append(pubSummaries, sm)
			}
		} else {
			if t := strings.TrimSpace(zhTitle); t != "" {
				privTitles = append(privTitles, t)
			}
			if sm := strings.TrimSpace(zhSummary); sm != "" {
				privSummaries = append(privSummaries, sm)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	if _, err := s.db.ExecContext(ctx, `DELETE FROM materials_fts WHERE material_id = ?`, materialID); err != nil {
		return fmt.Errorf("delete stale fts row %d: %w", materialID, err)
	}
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO materials_fts (
	material_id, title, body, public_zh_title, public_zh_summary, private_zh_title, private_zh_summary
) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		materialID,
		tokenizeForFTS(title),
		tokenizeForFTS(body),
		tokenizeForFTS(strings.Join(pubTitles, " ")),
		tokenizeForFTS(strings.Join(pubSummaries, " ")),
		tokenizeForFTS(strings.Join(privTitles, " ")),
		tokenizeForFTS(strings.Join(privSummaries, " ")),
	); err != nil {
		return fmt.Errorf("insert fts row %d: %w", materialID, err)
	}
	return nil
}

// RebuildMaterialsFTS rebuilds the entire materials_fts index from current materials and selections.
func (s *Store) RebuildMaterialsFTS(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM materials ORDER BY id ASC`)
	if err != nil {
		return fmt.Errorf("list material ids for fts rebuild: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	if _, err := s.db.ExecContext(ctx, `DELETE FROM materials_fts`); err != nil {
		return fmt.Errorf("clear materials_fts: %w", err)
	}
	for _, id := range ids {
		if err := s.SyncMaterialFTS(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ensureMaterialsFTSBackfill(ctx context.Context) error {
	var matCount, ftsCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM materials`).Scan(&matCount); err != nil {
		return err
	}
	if matCount == 0 {
		return nil
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM materials_fts`).Scan(&ftsCount); err != nil {
		return err
	}
	if ftsCount == 0 {
		return s.RebuildMaterialsFTS(ctx)
	}
	return nil
}

// SearchMaterials performs full-text search via SQLite FTS5 across Chinese/original title,
// summary, and body. Guest searches (ownerView == false) strictly enforce public visibility
// both at the FTS5 column level and via publicMaterialExistsSQL.
func (s *Store) SearchMaterials(ctx context.Context, rawQuery string, ownerView bool, limit int) (domain.SearchResponse, error) {
	trimmed := strings.TrimSpace(rawQuery)
	resp := domain.SearchResponse{
		Query: trimmed,
		Items: []domain.SearchResultItem{},
	}
	if trimmed == "" {
		return resp, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	matchExpr := buildFTS5MatchQuery(trimmed, ownerView)
	if matchExpr == "" {
		return resp, nil
	}

	query := `
SELECT m.id, m.source_id, src.name, src.tier, m.title, m.url, m.body, m.published_at
FROM materials_fts f
JOIN materials m ON m.id = f.material_id
JOIN sources src ON src.id = m.source_id
WHERE materials_fts MATCH ?`
	if !ownerView {
		query += ` AND ` + publicMaterialExistsSQL
	}
	query += `
ORDER BY bm25(materials_fts), m.published_at DESC, m.id DESC
LIMIT ?`

	rows, err := s.db.QueryContext(ctx, query, matchExpr, limit)
	if err != nil {
		return domain.SearchResponse{}, fmt.Errorf("fts5 search %q: %w", trimmed, err)
	}
	defer rows.Close()

	type rawHit struct {
		item     domain.SearchResultItem
		sourceID int64
		body     string
	}
	var hits []rawHit
	for rows.Next() {
		var (
			h       rawHit
			tierInt int
			pubStr  string
		)
		if err := rows.Scan(
			&h.item.MaterialID, &h.sourceID, &h.item.SourceName, &tierInt,
			&h.item.OriginalTitle, &h.item.URL, &h.body, &pubStr,
		); err != nil {
			return domain.SearchResponse{}, err
		}
		h.item.SourceTier = domain.SourceTier(tierInt)
		h.item.PublishedAt = parseTimestamp(pubStr)
		h.item.DisplayTitle = h.item.OriginalTitle
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return domain.SearchResponse{}, err
	}

	for _, h := range hits {
		interests, err := s.listVisibleInterestsForMaterial(ctx, h.item.MaterialID, h.sourceID, ownerView)
		if err != nil {
			return domain.SearchResponse{}, err
		}
		h.item.Interests = interests

		selections, err := s.listVisibleSelectionsForMaterial(ctx, h.item.MaterialID, ownerView)
		if err != nil {
			return domain.SearchResponse{}, err
		}
		for _, sel := range selections {
			if h.item.ZhTitle == "" && strings.TrimSpace(sel.ZhTitle) != "" {
				h.item.ZhTitle = strings.TrimSpace(sel.ZhTitle)
				h.item.DisplayTitle = h.item.ZhTitle
			}
			if h.item.ZhSummary == "" && strings.TrimSpace(sel.ZhSummary) != "" {
				h.item.ZhSummary = strings.TrimSpace(sel.ZhSummary)
			}
		}

		if h.item.ZhSummary != "" {
			h.item.Snippet = h.item.ZhSummary
		} else {
			h.item.Snippet = truncateRunes(strings.TrimSpace(h.body), 180)
		}

		evLink, err := s.getVisibleEventLinkForMaterial(ctx, h.item.MaterialID, ownerView)
		if err != nil {
			return domain.SearchResponse{}, err
		}
		if evLink != nil {
			h.item.EventID = evLink.EventID
			h.item.EventTitle = evLink.Title
		}

		resp.Items = append(resp.Items, h.item)
	}
	resp.Total = len(resp.Items)
	return resp, nil
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "…"
}

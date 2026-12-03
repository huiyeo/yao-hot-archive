package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

// ParseDigestDate parses a strict YYYY-MM-DD Beijing calendar date in Asia/Shanghai.
func ParseDigestDate(dateStr string) (time.Time, error) {
	dateStr = strings.TrimSpace(dateStr)
	if len(dateStr) != 10 {
		return time.Time{}, fmt.Errorf("%w: invalid digest date %q (expected YYYY-MM-DD)", ErrInvalidOperation, dateStr)
	}
	t, err := time.ParseInLocation("2006-01-02", dateStr, clock.ShanghaiLocation)
	if err != nil || t.Format("2006-01-02") != dateStr {
		return time.Time{}, fmt.Errorf("%w: invalid digest date %q (expected YYYY-MM-DD)", ErrInvalidOperation, dateStr)
	}
	return t, nil
}

func digestPeriodWindow(date time.Time, triggerMode domain.DigestTriggerMode, now time.Time) (time.Time, time.Time) {
	scheduledEnd := time.Date(date.Year(), date.Month(), date.Day(), 8, 0, 0, 0, clock.ShanghaiLocation)
	periodStart := scheduledEnd.AddDate(0, 0, -1)
	periodEnd := scheduledEnd
	if triggerMode == domain.DigestTriggerManual {
		nowSH := now.In(clock.ShanghaiLocation)
		if nowSH.Format("2006-01-02") == date.Format("2006-01-02") && nowSH.After(scheduledEnd) {
			periodEnd = nowSH
		}
	}
	return periodStart, periodEnd
}

// EnsureDueDailyDigest checks whether it is >= 08:00 Asia/Shanghai and today's 日报
// has not yet been generated. If due, it generates today's 日报 purely by rules (0 LLM calls).
func (s *Store) EnsureDueDailyDigest(ctx context.Context, now time.Time) (bool, error) {
	nowSH := now.In(clock.ShanghaiLocation)
	publishAt := time.Date(nowSH.Year(), nowSH.Month(), nowSH.Day(), 8, 0, 0, 0, clock.ShanghaiLocation)
	if nowSH.Before(publishAt) {
		return false, nil
	}

	today := nowSH.Format("2006-01-02")
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM daily_digests WHERE digest_date = ?`, today).Scan(&exists); err != nil {
		return false, fmt.Errorf("check daily digest %s: %w", today, err)
	}
	if exists > 0 {
		return false, nil
	}

	if _, err := s.GenerateDailyDigest(ctx, today, domain.DigestTriggerScheduled, now); err != nil {
		return false, err
	}
	return true, nil
}

// GenerateDailyDigest builds and persists both 站主 (owner) and 访客 (public) editions
// of the rule-based 日报 for digestDate (YYYY-MM-DD in Asia/Shanghai) without any LLM calls.
func (s *Store) GenerateDailyDigest(ctx context.Context, digestDate string, triggerMode domain.DigestTriggerMode, now time.Time) (domain.DailyDigest, error) {
	dateVal, err := ParseDigestDate(digestDate)
	if err != nil {
		return domain.DailyDigest{}, err
	}
	if triggerMode != domain.DigestTriggerScheduled && triggerMode != domain.DigestTriggerManual {
		triggerMode = domain.DigestTriggerManual
	}

	periodStart, periodEnd := digestPeriodWindow(dateVal, triggerMode, now)
	nowSH := now.In(clock.ShanghaiLocation)
	startTS := periodStart.Format(time.RFC3339Nano)
	endTS := periodEnd.Format(time.RFC3339Nano)
	genTS := nowSH.Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.DailyDigest{}, fmt.Errorf("begin daily digest tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	ownerItems, err := resolveDigestScopeItems(ctx, tx, digestDate, domain.DigestScopeOwner, periodStart, periodEnd)
	if err != nil {
		return domain.DailyDigest{}, err
	}
	publicItems, err := resolveDigestScopeItems(ctx, tx, digestDate, domain.DigestScopePublic, periodStart, periodEnd)
	if err != nil {
		return domain.DailyDigest{}, err
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO daily_digests (digest_date, period_start, period_end, trigger_mode, generated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(digest_date) DO UPDATE SET
	period_start = excluded.period_start,
	period_end   = excluded.period_end,
	trigger_mode = excluded.trigger_mode,
	generated_at = excluded.generated_at`,
		digestDate, startTS, endTS, string(triggerMode), genTS,
	); err != nil {
		return domain.DailyDigest{}, fmt.Errorf("upsert daily_digests %s: %w", digestDate, err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM daily_digest_items WHERE digest_date = ?`, digestDate); err != nil {
		return domain.DailyDigest{}, fmt.Errorf("clear daily_digest_items %s: %w", digestDate, err)
	}

	if err := insertDigestScopeItems(ctx, tx, digestDate, domain.DigestScopeOwner, ownerItems, genTS); err != nil {
		return domain.DailyDigest{}, err
	}
	if err := insertDigestScopeItems(ctx, tx, digestDate, domain.DigestScopePublic, publicItems, genTS); err != nil {
		return domain.DailyDigest{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.DailyDigest{}, fmt.Errorf("commit daily digest %s: %w", digestDate, err)
	}

	return s.GetDailyDigest(ctx, digestDate, true)
}

// RefreshPublicDigests re-projects the scope='public' items for all existing daily_digests
// in chronological order using each digest's original [period_start, period_end] window.
// This ensures that when a winning public interest is switched to private or disabled after 08:00,
// guest views immediately fall back to the next highest-scoring public interest without leaking
// private interests or losing the event.
func (s *Store) RefreshPublicDigests(ctx context.Context, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin refresh public digests tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	type digestMeta struct {
		date        string
		periodStart time.Time
		periodEnd   time.Time
	}
	rows, err := tx.QueryContext(ctx, `
SELECT digest_date, period_start, period_end
FROM daily_digests
ORDER BY digest_date ASC`)
	if err != nil {
		return fmt.Errorf("query daily_digests for public refresh: %w", err)
	}
	var digests []digestMeta
	for rows.Next() {
		var (
			dateStr  string
			startStr string
			endStr   string
		)
		if err := rows.Scan(&dateStr, &startStr, &endStr); err != nil {
			_ = rows.Close()
			return err
		}
		digests = append(digests, digestMeta{
			date:        dateStr,
			periodStart: parseTimestamp(startStr),
			periodEnd:   parseTimestamp(endStr),
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	if len(digests) == 0 {
		return nil
	}

	nowTS := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	for _, dd := range digests {
		if _, err := tx.ExecContext(ctx, `
DELETE FROM daily_digest_items
WHERE digest_date = ? AND scope = ?`, dd.date, string(domain.DigestScopePublic)); err != nil {
			return fmt.Errorf("clear public digest items %s: %w", dd.date, err)
		}
		publicItems, err := resolveDigestScopeItems(ctx, tx, dd.date, domain.DigestScopePublic, dd.periodStart, dd.periodEnd)
		if err != nil {
			return err
		}
		if err := insertDigestScopeItems(ctx, tx, dd.date, domain.DigestScopePublic, publicItems, nowTS); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit refresh public digests: %w", err)
	}
	return nil
}

type digestCandidate struct {
	selectionID     int64
	materialID      int64
	interestID      int64
	eventID         int64
	relation        domain.EventRelation
	score           float64
	zhTitle         string
	zhSummary       string
	selectionReason string
	originalTitle   string
	materialBody    string
	selectedAt      time.Time
}

type digestFollowUp struct {
	materialID int64
	title      string
	at         time.Time
}

type resolvedDigestRow struct {
	interestID         int64
	eventID            int64
	materialID         int64
	selectionID        int64
	score              float64
	zhTitle            string
	zhSummary          string
	selectionReason    string
	isFollowUp         bool
	followUpMaterialID int64
	followUpTitle      string
	rankInInterest     int
}

func resolveDigestScopeItems(
	ctx context.Context,
	tx *sql.Tx,
	digestDate string,
	scope domain.DigestScope,
	periodStart, periodEnd time.Time,
) ([]resolvedDigestRow, error) {
	// 1. Load previously reported events and standalone materials in strictly earlier digests for this scope.
	priorEvents := make(map[int64]bool)
	priorStandalone := make(map[int64]bool)
	priorRows, err := tx.QueryContext(ctx, `
SELECT event_id, material_id
FROM daily_digest_items
WHERE scope = ? AND digest_date < ?`, string(scope), digestDate)
	if err != nil {
		return nil, fmt.Errorf("load prior digest items (%s): %w", scope, err)
	}
	for priorRows.Next() {
		var (
			evID  sql.NullInt64
			matID int64
		)
		if err := priorRows.Scan(&evID, &matID); err != nil {
			_ = priorRows.Close()
			return nil, err
		}
		if evID.Valid && evID.Int64 > 0 {
			priorEvents[evID.Int64] = true
		} else {
			priorStandalone[matID] = true
		}
	}
	if err := priorRows.Err(); err != nil {
		_ = priorRows.Close()
		return nil, err
	}
	_ = priorRows.Close()

	// 2. Load SAME_STORY progressions occurring within [periodStart, periodEnd].
	followUpQuery := `
SELECT em.event_id, em.material_id, m.title, em.created_at, em.manual_updated_at
FROM event_materials em
JOIN materials m ON m.id = em.material_id
WHERE em.event_id IS NOT NULL
  AND em.relation = 'SAME_STORY'`
	if scope == domain.DigestScopePublic {
		followUpQuery += ` AND ` + publicMaterialExistsSQL
	}
	fuRows, err := tx.QueryContext(ctx, followUpQuery)
	if err != nil {
		return nil, fmt.Errorf("load SAME_STORY follow-ups (%s): %w", scope, err)
	}
	followUpByEvent := make(map[int64]digestFollowUp)
	for fuRows.Next() {
		var (
			evID          int64
			matID         int64
			title         string
			createdStr    string
			manualUpdStr  string
		)
		if err := fuRows.Scan(&evID, &matID, &title, &createdStr, &manualUpdStr); err != nil {
			_ = fuRows.Close()
			return nil, err
		}
		ts := parseTimestamp(createdStr)
		inWin := inDigestWindow(ts, periodStart, periodEnd)
		if !inWin && manualUpdStr != "" {
			if mts := parseTimestamp(manualUpdStr); inDigestWindow(mts, periodStart, periodEnd) {
				ts = mts
				inWin = true
			}
		}
		if !inWin {
			continue
		}
		cur, exists := followUpByEvent[evID]
		if !exists || ts.After(cur.at) || (ts.Equal(cur.at) && matID > cur.materialID) {
			followUpByEvent[evID] = digestFollowUp{
				materialID: matID,
				title:      strings.TrimSpace(title),
				at:         ts,
			}
		}
	}
	if err := fuRows.Err(); err != nil {
		_ = fuRows.Close()
		return nil, err
	}
	_ = fuRows.Close()

	// 3. Load active selected material_selections in this scope.
	selQuery := `
SELECT sel.id, sel.material_id, sel.interest_id, sel.average_score,
       sel.zh_title, sel.zh_summary, sel.selection_reason, sel.updated_at,
       m.title, m.body, em.event_id, em.relation
FROM material_selections sel
JOIN interests i ON i.id = sel.interest_id
JOIN materials m ON m.id = sel.material_id
LEFT JOIN event_materials em ON em.material_id = sel.material_id
WHERE sel.selected = 1
  AND sel.status = 'selected'
  AND i.enabled = 1`
	if scope == domain.DigestScopePublic {
		selQuery += ` AND i.visibility = 'public'`
	}
	selRows, err := tx.QueryContext(ctx, selQuery)
	if err != nil {
		return nil, fmt.Errorf("load selected candidates (%s): %w", scope, err)
	}

	type groupKey struct {
		eventID    int64
		materialID int64 // non-zero only when eventID == 0
	}
	inWindowByKey := make(map[groupKey][]digestCandidate)
	allActiveByKey := make(map[groupKey][]digestCandidate)

	for selRows.Next() {
		var (
			c          digestCandidate
			updatedStr string
			evID       sql.NullInt64
			relStr     sql.NullString
		)
		if err := selRows.Scan(
			&c.selectionID, &c.materialID, &c.interestID, &c.score,
			&c.zhTitle, &c.zhSummary, &c.selectionReason, &updatedStr,
			&c.originalTitle, &c.materialBody, &evID, &relStr,
		); err != nil {
			_ = selRows.Close()
			return nil, err
		}
		c.selectedAt = parseTimestamp(updatedStr)
		if evID.Valid && evID.Int64 > 0 {
			c.eventID = evID.Int64
		}
		if relStr.Valid {
			c.relation = domain.EventRelation(relStr.String)
		}
		key := groupKey{eventID: c.eventID}
		if c.eventID == 0 {
			key.materialID = c.materialID
		}
		allActiveByKey[key] = append(allActiveByKey[key], c)
		if inDigestWindow(c.selectedAt, periodStart, periodEnd) {
			inWindowByKey[key] = append(inWindowByKey[key], c)
		}
	}
	if err := selRows.Err(); err != nil {
		_ = selRows.Close()
		return nil, err
	}
	_ = selRows.Close()

	// 4. Collect all candidate keys: new in-window selections + prior events with SAME_STORY follow-up.
	candidateKeys := make(map[groupKey]struct{}, len(inWindowByKey)+len(followUpByEvent))
	for k := range inWindowByKey {
		candidateKeys[k] = struct{}{}
	}
	for evID := range followUpByEvent {
		k := groupKey{eventID: evID}
		if priorEvents[evID] && len(allActiveByKey[k]) > 0 {
			candidateKeys[k] = struct{}{}
		}
	}

	// 5. Pick at most one winning interest column per event (or standalone material).
	winners := make([]resolvedDigestRow, 0, len(candidateKeys))
	for key := range candidateKeys {
		var (
			pool       []digestCandidate
			isFollowUp bool
			fuInfo     digestFollowUp
		)
		if key.eventID > 0 {
			alreadyReported := priorEvents[key.eventID]
			fu, hasFU := followUpByEvent[key.eventID]
			if alreadyReported && !hasFU {
				// Already reported in a previous digest with no SAME_STORY progression: never repeat.
				continue
			}
			if hasFU {
				isFollowUp = true
				fuInfo = fu
			}
			inWin := inWindowByKey[key]
			if alreadyReported && hasFU {
				// Prefer newly selected SAME_STORY candidates in this window, then any in-window selection, then prior active selections.
				for _, c := range inWin {
					if c.relation == domain.EventRelationSameStory {
						pool = append(pool, c)
					}
				}
				if len(pool) == 0 {
					pool = inWin
				}
				if len(pool) == 0 {
					pool = allActiveByKey[key]
				}
			} else {
				pool = inWin
			}
		} else {
			if priorStandalone[key.materialID] {
				continue
			}
			pool = inWindowByKey[key]
		}

		if len(pool) == 0 {
			continue
		}
		winner := pickBestDigestCandidate(pool)
		zhTitle := strings.TrimSpace(winner.zhTitle)
		if zhTitle == "" {
			zhTitle = strings.TrimSpace(winner.originalTitle)
		}
		zhSummary := strings.TrimSpace(winner.zhSummary)
		if zhSummary == "" {
			zhSummary = digestFallbackSummary(winner.materialBody)
		}
		row := resolvedDigestRow{
			interestID:      winner.interestID,
			eventID:         winner.eventID,
			materialID:      winner.materialID,
			selectionID:     winner.selectionID,
			score:           winner.score,
			zhTitle:         zhTitle,
			zhSummary:       zhSummary,
			selectionReason: strings.TrimSpace(winner.selectionReason),
			isFollowUp:      isFollowUp || winner.relation == domain.EventRelationSameStory,
		}
		if fuInfo.materialID > 0 {
			row.followUpMaterialID = fuInfo.materialID
			row.followUpTitle = fuInfo.title
		}
		winners = append(winners, row)
	}

	// 6. Order by interest_id ASC, then score DESC, isFollowUp DESC, selectionID DESC; assign rank_in_interest.
	sort.Slice(winners, func(i, j int) bool {
		if winners[i].interestID != winners[j].interestID {
			return winners[i].interestID < winners[j].interestID
		}
		if winners[i].score != winners[j].score {
			return winners[i].score > winners[j].score
		}
		if winners[i].isFollowUp != winners[j].isFollowUp {
			return winners[i].isFollowUp
		}
		return winners[i].selectionID > winners[j].selectionID
	})

	var lastInterest int64
	rank := 0
	for i := range winners {
		if winners[i].interestID != lastInterest {
			lastInterest = winners[i].interestID
			rank = 1
		} else {
			rank++
		}
		winners[i].rankInInterest = rank
	}
	return winners, nil
}

func pickBestDigestCandidate(pool []digestCandidate) digestCandidate {
	best := pool[0]
	for _, c := range pool[1:] {
		if c.score != best.score {
			if c.score > best.score {
				best = c
			}
			continue
		}
		cFU := c.relation == domain.EventRelationSameStory
		bFU := best.relation == domain.EventRelationSameStory
		if cFU != bFU {
			if cFU {
				best = c
			}
			continue
		}
		if !c.selectedAt.Equal(best.selectedAt) {
			if c.selectedAt.After(best.selectedAt) {
				best = c
			}
			continue
		}
		if c.interestID != best.interestID {
			if c.interestID < best.interestID {
				best = c
			}
			continue
		}
		if c.selectionID < best.selectionID {
			best = c
		}
	}
	return best
}

func inDigestWindow(ts, start, end time.Time) bool {
	if ts.IsZero() {
		return false
	}
	return !ts.Before(start) && !ts.After(end)
}

func digestFallbackSummary(body string) string {
	s := strings.TrimSpace(body)
	if s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) > 160 {
		return strings.TrimSpace(string(runes[:160])) + "…"
	}
	return s
}

func insertDigestScopeItems(
	ctx context.Context,
	tx *sql.Tx,
	digestDate string,
	scope domain.DigestScope,
	items []resolvedDigestRow,
	nowTS string,
) error {
	for _, item := range items {
		var (
			evArg  any
			selArg any
			fuArg  any
		)
		if item.eventID > 0 {
			evArg = item.eventID
		}
		if item.selectionID > 0 {
			selArg = item.selectionID
		}
		if item.followUpMaterialID > 0 {
			fuArg = item.followUpMaterialID
		}
		followUpInt := 0
		if item.isFollowUp {
			followUpInt = 1
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO daily_digest_items (
	digest_date, scope, interest_id, event_id, material_id, selection_id,
	score, zh_title, zh_summary, selection_reason,
	is_follow_up, follow_up_material_id, follow_up_title,
	rank_in_interest, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			digestDate, string(scope), item.interestID, evArg, item.materialID, selArg,
			item.score, item.zhTitle, item.zhSummary, item.selectionReason,
			followUpInt, fuArg, item.followUpTitle,
			item.rankInInterest, nowTS,
		); err != nil {
			return fmt.Errorf("insert daily_digest_item (%s, %s): %w", digestDate, scope, err)
		}
	}
	return nil
}

// GetDailyDigest loads a single viewer-scoped 日报 by Beijing date (YYYY-MM-DD).
// When ownerView is false (访客), only scope='public' items belonging to enabled public interests are returned.
func (s *Store) GetDailyDigest(ctx context.Context, digestDate string, ownerView bool) (domain.DailyDigest, error) {
	if _, err := ParseDigestDate(digestDate); err != nil {
		return domain.DailyDigest{}, err
	}

	var (
		out         domain.DailyDigest
		startStr    string
		endStr      string
		triggerStr  string
		genStr      string
	)
	err := s.db.QueryRowContext(ctx, `
SELECT digest_date, period_start, period_end, trigger_mode, generated_at
FROM daily_digests
WHERE digest_date = ?`, digestDate).Scan(&out.DigestDate, &startStr, &endStr, &triggerStr, &genStr)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DailyDigest{}, ErrNotFound
	}
	if err != nil {
		return domain.DailyDigest{}, fmt.Errorf("get daily digest %s: %w", digestDate, err)
	}

	out.PeriodStart = parseTimestamp(startStr)
	out.PeriodEnd = parseTimestamp(endStr)
	out.TriggerMode = domain.DigestTriggerMode(triggerStr)
	out.GeneratedAt = parseTimestamp(genStr)
	scope := domain.DigestScopePublic
	if ownerView {
		scope = domain.DigestScopeOwner
	}
	out.Scope = scope
	out.Columns = []domain.DailyDigestColumn{}

	query := `
SELECT d.id, d.digest_date, d.interest_id, i.name, i.slug, i.visibility,
       d.event_id, e.title, e.seed_material_id,
       d.material_id, d.selection_id, d.score,
       d.zh_title, m.title, d.zh_summary, d.selection_reason,
       src.name, src.tier, m.url, m.published_at,
       d.is_follow_up, d.follow_up_material_id, d.follow_up_title,
       d.rank_in_interest
FROM daily_digest_items d
JOIN interests i ON i.id = d.interest_id
JOIN materials m ON m.id = d.material_id
JOIN sources src ON src.id = m.source_id
LEFT JOIN events e ON e.id = d.event_id
WHERE d.digest_date = ?
  AND d.scope = ?`
	if !ownerView {
		query += `
  AND i.enabled = 1
  AND i.visibility = 'public'`
	}
	query += `
ORDER BY d.interest_id ASC, d.rank_in_interest ASC, d.id ASC`

	rows, err := s.db.QueryContext(ctx, query, digestDate, string(scope))
	if err != nil {
		return domain.DailyDigest{}, fmt.Errorf("list daily digest items %s: %w", digestDate, err)
	}
	defer rows.Close()

	colIndex := make(map[int64]int)
	eventSeedMap := make(map[int64]sql.NullInt64)

	for rows.Next() {
		var (
			item        domain.DailyDigestItem
			visStr      string
			evID        sql.NullInt64
			evTitle     sql.NullString
			evSeedID    sql.NullInt64
			selID       sql.NullInt64
			tierInt     int
			pubStr      string
			followUpInt int
			fuMatID     sql.NullInt64
		)
		if err := rows.Scan(
			&item.ID, &item.DigestDate, &item.InterestID, &item.InterestName, &item.InterestSlug, &visStr,
			&evID, &evTitle, &evSeedID,
			&item.MaterialID, &selID, &item.Score,
			&item.ZhTitle, &item.OriginalTitle, &item.ZhSummary, &item.SelectionReason,
			&item.SourceName, &tierInt, &item.URL, &pubStr,
			&followUpInt, &fuMatID, &item.FollowUpTitle,
			&item.RankInInterest,
		); err != nil {
			return domain.DailyDigest{}, err
		}
		item.InterestVisibility = domain.Visibility(visStr)
		item.SourceTier = domain.SourceTier(tierInt)
		item.PublishedAt = parseTimestamp(pubStr)
		item.IsFollowUp = followUpInt != 0
		if evID.Valid && evID.Int64 > 0 {
			item.EventID = evID.Int64
			eventSeedMap[item.EventID] = evSeedID
		}
		if evTitle.Valid {
			item.EventTitle = evTitle.String
		}
		if selID.Valid && selID.Int64 > 0 {
			item.SelectionID = selID.Int64
		}
		if fuMatID.Valid && fuMatID.Int64 > 0 {
			item.FollowUpMaterialID = fuMatID.Int64
		}

		idx, exists := colIndex[item.InterestID]
		if !exists {
			idx = len(out.Columns)
			colIndex[item.InterestID] = idx
			out.Columns = append(out.Columns, domain.DailyDigestColumn{
				InterestID:         item.InterestID,
				InterestName:       item.InterestName,
				InterestSlug:       item.InterestSlug,
				InterestVisibility: item.InterestVisibility,
				Items:              []domain.DailyDigestItem{},
			})
		}
		out.Columns[idx].Items = append(out.Columns[idx].Items, item)
		out.TotalItems++
	}
	if err := rows.Err(); err != nil {
		return domain.DailyDigest{}, err
	}

	// Sanitize event titles for guest view so private seed material titles never leak.
	if !ownerView && len(eventSeedMap) > 0 {
		safeTitleMap := make(map[int64]string, len(eventSeedMap))
		for eid, seedID := range eventSeedMap {
			safeTitle, _, err := s.sanitizeEventTextForGuest(ctx, eid, seedID, "", "", false)
			if err != nil {
				return domain.DailyDigest{}, err
			}
			if safeTitle != "" {
				safeTitleMap[eid] = safeTitle
			}
		}
		for ci := range out.Columns {
			for ii := range out.Columns[ci].Items {
				eid := out.Columns[ci].Items[ii].EventID
				if safe, ok := safeTitleMap[eid]; ok {
					out.Columns[ci].Items[ii].EventTitle = safe
				}
			}
		}
	}

	return out, nil
}

// GetLatestDailyDigest returns the most recent generated 日报 for the given viewer scope.
func (s *Store) GetLatestDailyDigest(ctx context.Context, ownerView bool) (domain.DailyDigest, error) {
	var latestDate string
	err := s.db.QueryRowContext(ctx, `
SELECT digest_date
FROM daily_digests
ORDER BY digest_date DESC
LIMIT 1`).Scan(&latestDate)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DailyDigest{}, ErrNotFound
	}
	if err != nil {
		return domain.DailyDigest{}, fmt.Errorf("get latest daily digest date: %w", err)
	}
	return s.GetDailyDigest(ctx, latestDate, ownerView)
}

// ListDailyDigestSummaries returns archive rows ordered by digest_date DESC, with item/column counts
// strictly scoped to owner vs public visibility.
func (s *Store) ListDailyDigestSummaries(ctx context.Context, ownerView bool, limit int) ([]domain.DailyDigestSummary, error) {
	if limit <= 0 {
		limit = 90
	}
	scope := domain.DigestScopePublic
	extraJoin := "AND i.enabled = 1 AND i.visibility = 'public'"
	if ownerView {
		scope = domain.DigestScopeOwner
		extraJoin = ""
	}

	query := fmt.Sprintf(`
SELECT dd.digest_date, dd.trigger_mode, dd.generated_at,
       COUNT(d.id) AS total_items,
       COUNT(DISTINCT d.interest_id) AS column_count
FROM daily_digests dd
LEFT JOIN daily_digest_items d
  ON d.digest_date = dd.digest_date
 AND d.scope = ?
 AND EXISTS (
   SELECT 1 FROM interests i
   WHERE i.id = d.interest_id
   %s
 )
GROUP BY dd.digest_date, dd.trigger_mode, dd.generated_at
ORDER BY dd.digest_date DESC
LIMIT ?`, extraJoin)

	rows, err := s.db.QueryContext(ctx, query, string(scope), limit)
	if err != nil {
		return nil, fmt.Errorf("list daily digest summaries: %w", err)
	}
	defer rows.Close()

	out := []domain.DailyDigestSummary{}
	for rows.Next() {
		var (
			rec        domain.DailyDigestSummary
			triggerStr string
			genStr     string
		)
		if err := rows.Scan(&rec.DigestDate, &triggerStr, &genStr, &rec.TotalItems, &rec.ColumnCount); err != nil {
			return nil, err
		}
		rec.TriggerMode = domain.DigestTriggerMode(triggerStr)
		rec.GeneratedAt = parseTimestamp(genStr)
		out = append(out, rec)
	}
	return out, rows.Err()
}

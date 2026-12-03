package store

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

// InterestRSSToken bundles a 关注领域 with its secret private RSS token for 站主 management.
type InterestRSSToken struct {
	Interest domain.Interest
	RSSToken string
}

func generateRSSToken() (string, error) {
	buf := make([]byte, 24) // 192-bit random secret -> 48 hex chars
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// EnsureRSSTokens guarantees that rss_settings has an owner_digest_token and every 关注领域
// has a non-empty random rss_token (backfilling rows migrated from earlier schemas).
func (s *Store) EnsureRSSTokens(ctx context.Context, now time.Time) error {
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	var existing string
	err := s.db.QueryRowContext(ctx, `SELECT owner_digest_token FROM rss_settings WHERE id = 1`).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		tok, err := generateRSSToken()
		if err != nil {
			return fmt.Errorf("generate owner digest rss token: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, `
INSERT INTO rss_settings (id, owner_digest_token, updated_at) VALUES (1, ?, ?)`, tok, ts); err != nil {
			return fmt.Errorf("insert rss_settings: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("query rss_settings: %w", err)
	} else if strings.TrimSpace(existing) == "" {
		tok, err := generateRSSToken()
		if err != nil {
			return fmt.Errorf("generate owner digest rss token: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE rss_settings SET owner_digest_token = ?, updated_at = ? WHERE id = 1`, tok, ts); err != nil {
			return fmt.Errorf("update empty owner_digest_token: %w", err)
		}
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id FROM interests WHERE rss_token = ''`)
	if err != nil {
		return fmt.Errorf("query interests missing rss_token: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range ids {
		tok, err := generateRSSToken()
		if err != nil {
			return fmt.Errorf("generate interest rss token: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE interests SET rss_token = ? WHERE id = ?`, tok, id); err != nil {
			return fmt.Errorf("backfill rss_token for interest %d: %w", id, err)
		}
	}
	return nil
}

// GetOwnerDigestRSSToken returns the current secret token for the 站主 full daily digest RSS feed.
func (s *Store) GetOwnerDigestRSSToken(ctx context.Context) (string, error) {
	var tok string
	err := s.db.QueryRowContext(ctx, `SELECT owner_digest_token FROM rss_settings WHERE id = 1`).Scan(&tok)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("get owner digest rss token: %w", err)
	}
	return tok, nil
}

// ValidateOwnerDigestRSSToken performs a constant-time check of the provided owner digest RSS token.
func (s *Store) ValidateOwnerDigestRSSToken(ctx context.Context, candidate string) (bool, error) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false, nil
	}
	stored, err := s.GetOwnerDigestRSSToken(ctx)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if stored == "" {
		return false, nil
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(candidate)) == 1, nil
}

// RotateOwnerDigestRSSToken generates and persists a brand-new secret token for the 站主 full daily digest RSS.
func (s *Store) RotateOwnerDigestRSSToken(ctx context.Context, now time.Time) (string, error) {
	tok, err := generateRSSToken()
	if err != nil {
		return "", fmt.Errorf("generate rotated owner digest token: %w", err)
	}
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO rss_settings (id, owner_digest_token, updated_at)
VALUES (1, ?, ?)
ON CONFLICT(id) DO UPDATE SET owner_digest_token = excluded.owner_digest_token, updated_at = excluded.updated_at`, tok, ts); err != nil {
		return "", fmt.Errorf("rotate owner digest token: %w", err)
	}
	return tok, nil
}

// ListInterestsWithRSSTokens returns all 关注领域 alongside their private RSS tokens.
func (s *Store) ListInterestsWithRSSTokens(ctx context.Context) ([]InterestRSSToken, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT `+interestSelectColumns+`, i.rss_token
FROM interests i
ORDER BY i.id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list interests with rss tokens: %w", err)
	}
	defer rows.Close()

	out := []InterestRSSToken{}
	for rows.Next() {
		var (
			it          domain.Interest
			vis, mode   string
			enabledInt  int
			createdText string
			updatedText string
			token       string
		)
		if err := rows.Scan(
			&it.ID, &it.Name, &it.Slug, &vis, &mode, &it.SelectionPrompt,
			&it.ThresholdTier1, &it.ThresholdTier2, &it.ThresholdTier3, &it.HeatMinSources,
			&enabledInt, &createdText, &updatedText, &token,
		); err != nil {
			return nil, err
		}
		if it.HeatMinSources <= 0 {
			it.HeatMinSources = domain.DefaultHeatMinSources
		}
		it.Visibility = domain.Visibility(vis)
		it.SelectionMode = domain.SelectionMode(mode)
		it.Enabled = enabledInt != 0
		it.CreatedAt = parseTimestamp(createdText)
		it.UpdatedAt = parseTimestamp(updatedText)
		out = append(out, InterestRSSToken{Interest: it, RSSToken: token})
	}
	return out, rows.Err()
}

// RotateInterestRSSToken replaces the secret RSS token for the specified 关注领域.
func (s *Store) RotateInterestRSSToken(ctx context.Context, interestID int64, now time.Time) (domain.Interest, string, error) {
	tok, err := generateRSSToken()
	if err != nil {
		return domain.Interest{}, "", fmt.Errorf("generate rotated interest token: %w", err)
	}
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `UPDATE interests SET rss_token = ?, updated_at = ? WHERE id = ?`, tok, ts, interestID)
	if err != nil {
		return domain.Interest{}, "", fmt.Errorf("rotate interest %d rss token: %w", interestID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return domain.Interest{}, "", err
	}
	if affected == 0 {
		return domain.Interest{}, "", ErrNotFound
	}
	it, err := s.GetInterest(ctx, interestID)
	if err != nil {
		return domain.Interest{}, "", err
	}
	return it, tok, nil
}

// GetInterestBySlugAndRSSToken validates a private RSS secret token for the given 关注领域 slug.
// Returns ErrNotFound if the slug does not exist, is disabled, or the token does not match.
func (s *Store) GetInterestBySlugAndRSSToken(ctx context.Context, slug, candidate string) (domain.Interest, error) {
	slug = strings.TrimSpace(slug)
	candidate = strings.TrimSpace(candidate)
	if slug == "" || candidate == "" {
		return domain.Interest{}, ErrNotFound
	}

	var (
		it          domain.Interest
		vis, mode   string
		enabledInt  int
		createdText string
		updatedText string
		storedToken string
	)
	err := s.db.QueryRowContext(ctx, `
SELECT `+interestSelectColumns+`, i.rss_token
FROM interests i
WHERE i.slug = ? AND i.enabled = 1`, slug).Scan(
		&it.ID, &it.Name, &it.Slug, &vis, &mode, &it.SelectionPrompt,
		&it.ThresholdTier1, &it.ThresholdTier2, &it.ThresholdTier3, &it.HeatMinSources,
		&enabledInt, &createdText, &updatedText, &storedToken,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Interest{}, ErrNotFound
	}
	if err != nil {
		return domain.Interest{}, fmt.Errorf("lookup interest by slug and rss token: %w", err)
	}
	if storedToken == "" || subtle.ConstantTimeCompare([]byte(storedToken), []byte(candidate)) != 1 {
		return domain.Interest{}, ErrNotFound
	}
	if it.HeatMinSources <= 0 {
		it.HeatMinSources = domain.DefaultHeatMinSources
	}
	it.Visibility = domain.Visibility(vis)
	it.SelectionMode = domain.SelectionMode(mode)
	it.Enabled = enabledInt != 0
	it.CreatedAt = parseTimestamp(createdText)
	it.UpdatedAt = parseTimestamp(updatedText)
	return it, nil
}

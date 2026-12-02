package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

const budgetEpsilon = 1e-12

// ShanghaiMonth returns the Asia/Shanghai calendar month key ("YYYY-MM") for t.
func ShanghaiMonth(t time.Time) string {
	return t.In(clock.ShanghaiLocation).Format("2006-01")
}

// ListModelConfigs returns all per-step OpenAI-compatible model configurations in pipeline order.
func (s *Store) ListModelConfigs(ctx context.Context) ([]domain.ModelStepConfig, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT step, base_url, model, api_key, input_price_per_1m, output_price_per_1m, enabled, updated_at
FROM model_configs`)
	if err != nil {
		return nil, fmt.Errorf("list model configs: %w", err)
	}
	defer rows.Close()

	byStep := make(map[domain.ModelStep]domain.ModelStepConfig, len(domain.AllModelSteps))
	for rows.Next() {
		cfg, err := scanModelConfig(rows)
		if err != nil {
			return nil, err
		}
		byStep[cfg.Step] = cfg
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]domain.ModelStepConfig, 0, len(domain.AllModelSteps))
	for _, step := range domain.AllModelSteps {
		if cfg, ok := byStep[step]; ok {
			out = append(out, cfg)
		} else {
			out = append(out, domain.ModelStepConfig{Step: step, Enabled: true})
		}
	}
	return out, nil
}

// GetModelConfig loads a single step's model configuration.
func (s *Store) GetModelConfig(ctx context.Context, step domain.ModelStep) (domain.ModelStepConfig, error) {
	if !step.Valid() {
		return domain.ModelStepConfig{}, fmt.Errorf("invalid model step %q", step)
	}
	row := s.db.QueryRowContext(ctx, `
SELECT step, base_url, model, api_key, input_price_per_1m, output_price_per_1m, enabled, updated_at
FROM model_configs WHERE step = ?`, string(step))
	cfg, err := scanModelConfig(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ModelStepConfig{Step: step, Enabled: true}, nil
	}
	if err != nil {
		return domain.ModelStepConfig{}, fmt.Errorf("get model config %s: %w", step, err)
	}
	return cfg, nil
}

// UpsertModelConfig saves one step's model settings. If preserveAPIKey is true and in.APIKey is empty,
// the existing stored API key is retained.
func (s *Store) UpsertModelConfig(ctx context.Context, in domain.ModelStepConfig, preserveAPIKey bool, now time.Time) (domain.ModelStepConfig, error) {
	if !in.Step.Valid() {
		return domain.ModelStepConfig{}, fmt.Errorf("invalid model step %q", in.Step)
	}
	apiKey := strings.TrimSpace(in.APIKey)
	if preserveAPIKey && apiKey == "" {
		existing, err := s.GetModelConfig(ctx, in.Step)
		if err != nil {
			return domain.ModelStepConfig{}, err
		}
		apiKey = existing.APIKey
	}

	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO model_configs (
	step, base_url, model, api_key, input_price_per_1m, output_price_per_1m, enabled, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(step) DO UPDATE SET
	base_url = excluded.base_url,
	model = excluded.model,
	api_key = excluded.api_key,
	input_price_per_1m = excluded.input_price_per_1m,
	output_price_per_1m = excluded.output_price_per_1m,
	enabled = excluded.enabled,
	updated_at = excluded.updated_at`,
		string(in.Step), strings.TrimSpace(in.BaseURL), strings.TrimSpace(in.Model), apiKey,
		in.InputPricePer1M, in.OutputPricePer1M, boolToInt(in.Enabled), ts,
	)
	if err != nil {
		return domain.ModelStepConfig{}, fmt.Errorf("upsert model config %s: %w", in.Step, err)
	}
	return s.GetModelConfig(ctx, in.Step)
}

func scanModelConfig(row scannable) (domain.ModelStepConfig, error) {
	var (
		cfg        domain.ModelStepConfig
		stepStr    string
		enabledInt int
		updatedStr string
	)
	if err := row.Scan(
		&stepStr, &cfg.BaseURL, &cfg.Model, &cfg.APIKey,
		&cfg.InputPricePer1M, &cfg.OutputPricePer1M, &enabledInt, &updatedStr,
	); err != nil {
		return domain.ModelStepConfig{}, err
	}
	cfg.Step = domain.ModelStep(stepStr)
	cfg.Enabled = enabledInt != 0
	if updatedStr != "" {
		cfg.UpdatedAt = parseTimestamp(updatedStr)
	}
	return cfg, nil
}

// GetBudgetStatus computes the active Asia/Shanghai monthly spend, per-step breakdown,
// and 预算熔断 status as of now.
func (s *Store) GetBudgetStatus(ctx context.Context, now time.Time) (domain.BudgetStatus, error) {
	month := ShanghaiMonth(now)

	var (
		limitUSD     float64
		trippedMonth string
		trippedAtStr string
	)
	err := s.db.QueryRowContext(ctx, `
SELECT monthly_limit_usd, tripped_month, tripped_at
FROM budget_settings WHERE id = 1`).Scan(&limitUSD, &trippedMonth, &trippedAtStr)
	if errors.Is(err, sql.ErrNoRows) {
		limitUSD = domain.DefaultMonthlyBudgetUSD
	} else if err != nil {
		return domain.BudgetStatus{}, fmt.Errorf("query budget_settings: %w", err)
	}

	rows, err := s.db.QueryContext(ctx, `
SELECT step, COUNT(1), COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0), COALESCE(SUM(cost_usd), 0)
FROM model_usage_logs
WHERE month = ?
GROUP BY step`, month)
	if err != nil {
		return domain.BudgetStatus{}, fmt.Errorf("query monthly usage: %w", err)
	}
	defer rows.Close()

	stepMap := make(map[domain.ModelStep]domain.StepUsageSummary, len(domain.AllModelSteps))
	var spentUSD float64
	for rows.Next() {
		var (
			stepStr string
			sum     domain.StepUsageSummary
		)
		if err := rows.Scan(&stepStr, &sum.Calls, &sum.InputTokens, &sum.OutputTokens, &sum.CostUSD); err != nil {
			return domain.BudgetStatus{}, err
		}
		sum.Step = domain.ModelStep(stepStr)
		sum.Label = sum.Step.Label()
		stepMap[sum.Step] = sum
		spentUSD += sum.CostUSD
	}
	if err := rows.Err(); err != nil {
		return domain.BudgetStatus{}, err
	}

	breakdown := make([]domain.StepUsageSummary, 0, len(domain.PaidModelSteps))
	for _, step := range domain.PaidModelSteps {
		if sum, ok := stepMap[step]; ok {
			breakdown = append(breakdown, sum)
		} else {
			breakdown = append(breakdown, domain.StepUsageSummary{
				Step:  step,
				Label: step.Label(),
			})
		}
	}

	remaining := math.Max(0, limitUSD-spentUSD)
	tripped := budgetLimitReached(spentUSD, limitUSD)

	status := domain.BudgetStatus{
		Month:           month,
		MonthlyLimitUSD: limitUSD,
		SpentUSD:        spentUSD,
		RemainingUSD:    remaining,
		Tripped:         tripped,
		StepBreakdown:   breakdown,
	}
	if tripped && trippedMonth == month && trippedAtStr != "" {
		if t := parseTimestamp(trippedAtStr); !t.IsZero() {
			status.TrippedAt = &t
		}
	}
	return status, nil
}

func budgetLimitReached(spentUSD, limitUSD float64) bool {
	return limitUSD <= 0 || spentUSD+budgetEpsilon >= limitUSD
}

// UpdateMonthlyBudgetLimit updates the monthly hard USD cap atomically.
// If the new cap exceeds current-month spend, any active 预算熔断 marker is cleared immediately.
func (s *Store) UpdateMonthlyBudgetLimit(ctx context.Context, limitUSD float64, now time.Time) (domain.BudgetStatus, error) {
	if limitUSD <= 0 {
		return domain.BudgetStatus{}, errors.New("monthly_limit_usd must be positive")
	}

	month := ShanghaiMonth(now)
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.BudgetStatus{}, fmt.Errorf("begin update budget limit: %w", err)
	}
	defer tx.Rollback()

	var spentUSD float64
	if err := tx.QueryRowContext(ctx, `
SELECT COALESCE(SUM(cost_usd), 0) FROM model_usage_logs WHERE month = ?`, month).Scan(&spentUSD); err != nil {
		return domain.BudgetStatus{}, fmt.Errorf("sum monthly spend: %w", err)
	}

	trippedMonth := ""
	trippedAt := ""
	if budgetLimitReached(spentUSD, limitUSD) {
		trippedMonth = month
		trippedAt = ts
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE budget_settings
SET monthly_limit_usd = ?, tripped_month = ?, tripped_at = ?, updated_at = ?
WHERE id = 1`, limitUSD, trippedMonth, trippedAt, ts); err != nil {
		return domain.BudgetStatus{}, fmt.Errorf("update budget limit: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return domain.BudgetStatus{}, fmt.Errorf("commit budget limit: %w", err)
	}
	return s.GetBudgetStatus(ctx, now)
}

// RecordModelUsage appends one paid model call to the ledger and immediately evaluates
// whether the Asia/Shanghai monthly cap has been reached, setting the 预算熔断 marker if so.
func (s *Store) RecordModelUsage(ctx context.Context, entry domain.ModelUsageLog, now time.Time) (domain.BudgetStatus, error) {
	month := ShanghaiMonth(now)
	ts := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)

	var matID, intID sql.NullInt64
	if entry.MaterialID != nil && *entry.MaterialID > 0 {
		matID = sql.NullInt64{Int64: *entry.MaterialID, Valid: true}
	}
	if entry.InterestID != nil && *entry.InterestID > 0 {
		intID = sql.NullInt64{Int64: *entry.InterestID, Valid: true}
	}
	attempt := entry.Attempt
	if attempt <= 0 {
		attempt = 1
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.BudgetStatus{}, fmt.Errorf("begin record model usage: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO model_usage_logs (
	material_id, interest_id, step, attempt, model, input_tokens, output_tokens, cost_usd, month, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		matID, intID, string(entry.Step), attempt, entry.Model,
		entry.InputTokens, entry.OutputTokens, entry.CostUSD, month, ts,
	); err != nil {
		return domain.BudgetStatus{}, fmt.Errorf("insert model_usage_logs: %w", err)
	}

	var limitUSD, spentUSD float64
	var curTrippedMonth string
	if err := tx.QueryRowContext(ctx, `
SELECT monthly_limit_usd, tripped_month FROM budget_settings WHERE id = 1`).Scan(&limitUSD, &curTrippedMonth); err != nil {
		return domain.BudgetStatus{}, fmt.Errorf("read budget settings in tx: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `
SELECT COALESCE(SUM(cost_usd), 0) FROM model_usage_logs WHERE month = ?`, month).Scan(&spentUSD); err != nil {
		return domain.BudgetStatus{}, fmt.Errorf("sum monthly spend in tx: %w", err)
	}

	if budgetLimitReached(spentUSD, limitUSD) && curTrippedMonth != month {
		if _, err := tx.ExecContext(ctx, `
UPDATE budget_settings SET tripped_month = ?, tripped_at = ?, updated_at = ? WHERE id = 1`,
			month, ts, ts); err != nil {
			return domain.BudgetStatus{}, fmt.Errorf("mark budget tripped: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return domain.BudgetStatus{}, fmt.Errorf("commit model usage: %w", err)
	}
	return s.GetBudgetStatus(ctx, now)
}

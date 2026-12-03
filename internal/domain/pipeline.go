package domain

import (
	"strings"
	"time"
)

// DefaultMonthlyBudgetUSD is the default monthly hard spending cap (Asia/Shanghai calendar month).
const DefaultMonthlyBudgetUSD = 20.0

// ModelStep identifies a configurable model processing stage.
type ModelStep string

const (
	ModelStepPrescreen   ModelStep = "prescreen"    // 预筛
	ModelStepScore       ModelStep = "score"        // 评分
	ModelStepWrite       ModelStep = "write"        // 中文写作
	ModelStepEmbedding   ModelStep = "embedding"    // 免费向量
	ModelStepEventGroup  ModelStep = "event_group"  // 事件归组
	ModelStepEventReview ModelStep = "event_review" // 事件复核（可选）
	ModelStepTranslate   ModelStep = "translate"    // 全文翻译
)

// AllModelSteps lists all configurable steps in pipeline order.
var AllModelSteps = []ModelStep{
	ModelStepPrescreen,
	ModelStepScore,
	ModelStepWrite,
	ModelStepEmbedding,
	ModelStepEventGroup,
	ModelStepEventReview,
	ModelStepTranslate,
}

// PaidModelSteps lists steps billed against the monthly USD budget cap.
var PaidModelSteps = []ModelStep{
	ModelStepPrescreen,
	ModelStepScore,
	ModelStepWrite,
	ModelStepEventGroup,
	ModelStepEventReview,
	ModelStepTranslate,
}

// Valid reports whether s is a supported model processing step.
func (s ModelStep) Valid() bool {
	switch s {
	case ModelStepPrescreen, ModelStepScore, ModelStepWrite, ModelStepEmbedding, ModelStepEventGroup, ModelStepEventReview, ModelStepTranslate:
		return true
	default:
		return false
	}
}

// Label returns the domain glossary label in Chinese.
func (s ModelStep) Label() string {
	switch s {
	case ModelStepPrescreen:
		return "预筛"
	case ModelStepScore:
		return "盲评打分"
	case ModelStepWrite:
		return "中文写作"
	case ModelStepEmbedding:
		return "免费向量"
	case ModelStepEventGroup:
		return "事件归组"
	case ModelStepEventReview:
		return "事件复核"
	case ModelStepTranslate:
		return "全文翻译"
	default:
		return string(s)
	}
}

// ModelStepConfig stores the OpenAI-compatible endpoint, credentials, and token pricing for one step.
type ModelStepConfig struct {
	Step             ModelStep
	BaseURL          string
	Model            string
	APIKey           string
	InputPricePer1M  float64
	OutputPricePer1M float64
	Enabled          bool
	UpdatedAt        time.Time
}

// Ready reports whether this step is enabled and has an endpoint and model name configured.
func (c ModelStepConfig) Ready() bool {
	return c.Enabled && strings.TrimSpace(c.BaseURL) != "" && strings.TrimSpace(c.Model) != ""
}

// CalculateCostUSD computes the USD cost for a single call given prompt and completion token counts.
func (c ModelStepConfig) CalculateCostUSD(inputTokens, outputTokens int64) float64 {
	return (float64(inputTokens)*c.InputPricePer1M + float64(outputTokens)*c.OutputPricePer1M) / 1_000_000.0
}

// ModelStepConfigView is the safe API/UI view of ModelStepConfig without exposing the raw API key.
type ModelStepConfigView struct {
	Step             ModelStep `json:"step"`
	Label            string    `json:"label"`
	BaseURL          string    `json:"base_url"`
	Model            string    `json:"model"`
	APIKeySet        bool      `json:"api_key_set"`
	APIKeyMasked     string    `json:"api_key_masked,omitempty"`
	InputPricePer1M  float64   `json:"input_price_per_1m"`
	OutputPricePer1M float64   `json:"output_price_per_1m"`
	Enabled          bool      `json:"enabled"`
	UpdatedAt        time.Time `json:"updated_at,omitempty"`
}

// View builds a secret-safe view of a ModelStepConfig.
func (c ModelStepConfig) View() ModelStepConfigView {
	return ModelStepConfigView{
		Step:             c.Step,
		Label:            c.Step.Label(),
		BaseURL:          c.BaseURL,
		Model:            c.Model,
		APIKeySet:        c.APIKey != "",
		APIKeyMasked:     maskSecret(c.APIKey),
		InputPricePer1M:  c.InputPricePer1M,
		OutputPricePer1M: c.OutputPricePer1M,
		Enabled:          c.Enabled,
		UpdatedAt:        c.UpdatedAt,
	}
}

func maskSecret(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "****"
	}
	return s[:3] + "..." + s[len(s)-4:]
}

// StepUsageSummary aggregates monthly token usage and USD spend for one model step.
type StepUsageSummary struct {
	Step         ModelStep `json:"step"`
	Label        string    `json:"label"`
	Calls        int       `json:"calls"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	CostUSD      float64   `json:"cost_usd"`
}

// BudgetStatus reports the current Asia/Shanghai calendar month budget and 预算熔断 status.
type BudgetStatus struct {
	Month           string             `json:"month"`
	MonthlyLimitUSD float64            `json:"monthly_limit_usd"`
	SpentUSD        float64            `json:"spent_usd"`
	RemainingUSD    float64            `json:"remaining_usd"`
	Tripped         bool               `json:"tripped"`
	TrippedAt       *time.Time         `json:"tripped_at,omitempty"`
	StepBreakdown   []StepUsageSummary `json:"step_breakdown"`
}

// ModelUsageLog records a single paid model invocation for billing and diagnostics.
type ModelUsageLog struct {
	ID           int64     `json:"id"`
	MaterialID   *int64    `json:"material_id,omitempty"`
	InterestID   *int64    `json:"interest_id,omitempty"`
	InterestName string    `json:"interest_name,omitempty"`
	Step         ModelStep `json:"step"`
	Attempt      int       `json:"attempt"`
	Model        string    `json:"model"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	CostUSD      float64   `json:"cost_usd"`
	Month        string    `json:"month"`
	CreatedAt    time.Time `json:"created_at"`
}

// PrescreenVerdict is the tri-state 预筛 verdict for a 资料 in a 逐条评分 关注领域.
type PrescreenVerdict string

const (
	PrescreenPass    PrescreenVerdict = "PASS"
	PrescreenBlock   PrescreenVerdict = "BLOCK"
	PrescreenUnknown PrescreenVerdict = "UNKNOWN"
)

// Valid reports whether v is a valid 预筛 verdict.
func (v PrescreenVerdict) Valid() bool {
	return v == PrescreenPass || v == PrescreenBlock || v == PrescreenUnknown
}

// PrescreenRecord stores the persisted 预筛 verdict for one (资料, 关注领域) pair.
type PrescreenRecord struct {
	MaterialID   int64            `json:"material_id"`
	InterestID   int64            `json:"interest_id"`
	InterestName string           `json:"interest_name,omitempty"`
	InterestSlug string           `json:"interest_slug,omitempty"`
	Verdict      PrescreenVerdict `json:"verdict"`
	Reason       string           `json:"reason"`
	CreatedAt    time.Time        `json:"created_at"`
}

// SelectionStatus tracks the lifecycle of a (资料, 关注领域) evaluation record.
type SelectionStatus string

const (
	SelectionStatusPending  SelectionStatus = "pending"
	SelectionStatusScored   SelectionStatus = "scored"
	SelectionStatusRejected SelectionStatus = "rejected"
	SelectionStatusSelected SelectionStatus = "selected"
	SelectionStatusDeduped  SelectionStatus = "deduped"
	SelectionStatusFailed   SelectionStatus = "failed"
)

// Label returns a Chinese display label for SelectionStatus.
func (s SelectionStatus) Label() string {
	switch s {
	case SelectionStatusSelected:
		return "已入选精选"
	case SelectionStatusRejected:
		return "未达门槛"
	case SelectionStatusScored:
		return "待中文写作"
	case SelectionStatusDeduped:
		return "同事件已归并"
	case SelectionStatusFailed:
		return "处理失败"
	default:
		return "待盲评打分"
	}
}

// MaterialSelection stores dual-blind scoring, threshold decision, and Chinese writing output.
type MaterialSelection struct {
	ID               int64                 `json:"id"`
	MaterialID       int64                 `json:"material_id"`
	InterestID       int64                 `json:"interest_id"`
	InterestName     string                `json:"interest_name,omitempty"`
	InterestSlug     string                `json:"interest_slug,omitempty"`
	Score1           *int                  `json:"score1,omitempty"`
	Score1Reason     string                `json:"score1_reason,omitempty"`
	Score2           *int                  `json:"score2,omitempty"`
	Score2Reason     string                `json:"score2_reason,omitempty"`
	AverageScore     float64               `json:"average_score"`
	ThresholdApplied int                   `json:"threshold_applied"`
	Selected         bool                  `json:"selected"`
	ZhTitle          string                `json:"zh_title,omitempty"`
	ZhSummary        string                `json:"zh_summary,omitempty"`
	SelectionReason  string                `json:"selection_reason,omitempty"`
	LastError        string                `json:"last_error,omitempty"`
	Status           SelectionStatus       `json:"status"`
	ManualLocked     bool                  `json:"manual_locked"`
	ManualDecision   ManualSelectionAction `json:"manual_decision,omitempty"`
	ManualScore      *float64              `json:"manual_score,omitempty"`
	ManualNote       string                `json:"manual_note,omitempty"`
	ManualUpdatedAt  *time.Time            `json:"manual_updated_at,omitempty"`
	CreatedAt        time.Time             `json:"created_at"`
	UpdatedAt        time.Time             `json:"updated_at"`
}

// SelectedCard is the presentation model for one 精选 card on the homepage and 关注领域 page.
type SelectedCard struct {
	SelectionID     int64                  `json:"selection_id"`
	MaterialID      int64                  `json:"material_id"`
	InterestID      int64                  `json:"interest_id"`
	InterestName    string                 `json:"interest_name"`
	InterestSlug    string                 `json:"interest_slug"`
	InterestVis     Visibility             `json:"interest_visibility"`
	ZhTitle         string                 `json:"zh_title"`
	OriginalTitle   string                 `json:"original_title"`
	ZhSummary       string                 `json:"zh_summary"`
	SelectionReason string                 `json:"selection_reason"`
	AverageScore    float64                `json:"average_score"`
	SourceName      string                 `json:"source_name"`
	SourceTier      SourceTier             `json:"source_tier"`
	URL             string                 `json:"url"`
	PublishedAt     time.Time              `json:"published_at"`
	SelectedAt      time.Time              `json:"selected_at"`
	EventID         int64                  `json:"event_id,omitempty"`
	EventTitle      string                 `json:"event_title,omitempty"`
	EventRelation   EventRelation          `json:"event_relation,omitempty"`
	IsFollowUp      bool                   `json:"is_followup,omitempty"`
	EventReports    []EventTimelinePreview `json:"event_reports,omitempty"`
}

// MaterialDiagnostic aggregates a single 资料 with its 预筛 verdicts, dual raw scores,
// embedding/event grouping info, 人工修正 logs, and model cost ledger.
type MaterialDiagnostic struct {
	Material       Material               `json:"material"`
	Embedding      *MaterialEmbeddingInfo `json:"embedding,omitempty"`
	EventGrouping  *MaterialEventGrouping `json:"event_grouping,omitempty"`
	Prescreens     []PrescreenRecord      `json:"prescreens"`
	Selections     []MaterialSelection    `json:"selections"`
	CorrectionLogs []ManualCorrectionLog  `json:"correction_logs"`
	UsageLogs      []ModelUsageLog        `json:"usage_logs"`
	TotalCostUSD   float64                `json:"total_cost_usd"`
	TotalInputTok  int64                  `json:"total_input_tokens"`
	TotalOutputTok int64                  `json:"total_output_tokens"`
}

// PipelineRunSummary summarizes a manual or scheduled run of the selection & event pipeline.
type PipelineRunSummary struct {
	ProcessedMaterials     int  `json:"processed_materials"`
	Prescreened            int  `json:"prescreened"`
	GroupedEvents          int  `json:"grouped_events"`
	Roundups               int  `json:"roundups"`
	Deduped                int  `json:"deduped"`
	Scored                 int  `json:"scored"`
	Selected               int  `json:"selected"`
	Rejected               int  `json:"rejected"`
	HeatGrouped            int  `json:"heat_grouped,omitempty"`
	HeatQualifiedEvents    int  `json:"heat_qualified_events,omitempty"`
	CrossDomainPrescreened int  `json:"cross_domain_prescreened,omitempty"`
	BudgetTripped          bool `json:"budget_tripped"`
	ExpiredSkipped         int  `json:"expired_skipped,omitempty"`
}

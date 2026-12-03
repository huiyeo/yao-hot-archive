package domain

import "time"

// DigestTriggerMode records whether a 日报 was auto-generated at 08:00 or triggered manually.
type DigestTriggerMode string

const (
	DigestTriggerScheduled DigestTriggerMode = "scheduled"
	DigestTriggerManual    DigestTriggerMode = "manual"
)

// Label returns the Chinese display label for the digest trigger mode.
func (m DigestTriggerMode) Label() string {
	switch m {
	case DigestTriggerScheduled:
		return "定时出刊（08:00）"
	case DigestTriggerManual:
		return "手动触发"
	default:
		return string(m)
	}
}

// DigestScope separates 站主 (owner) and 访客 (public) column assignments per 日报.
type DigestScope string

const (
	DigestScopeOwner  DigestScope = "owner"
	DigestScopePublic DigestScope = "public"
)

// DailyDigestItem is one deduplicated entry placed in a single 关注领域 column of a 日报.
type DailyDigestItem struct {
	ID                 int64      `json:"id"`
	DigestDate         string     `json:"digest_date"`
	InterestID         int64      `json:"interest_id"`
	InterestName       string     `json:"interest_name"`
	InterestSlug       string     `json:"interest_slug"`
	InterestVisibility Visibility `json:"interest_visibility"`
	EventID            int64      `json:"event_id,omitempty"`
	EventTitle         string     `json:"event_title,omitempty"`
	MaterialID         int64      `json:"material_id"`
	SelectionID        int64      `json:"selection_id,omitempty"`
	Score              float64    `json:"score"`
	ZhTitle            string     `json:"zh_title"`
	OriginalTitle      string     `json:"original_title"`
	ZhSummary          string     `json:"zh_summary"`
	SelectionReason    string     `json:"selection_reason"`
	SourceName         string     `json:"source_name"`
	SourceTier         SourceTier `json:"source_tier"`
	URL                string     `json:"url"`
	PublishedAt        time.Time  `json:"published_at"`
	IsFollowUp         bool       `json:"is_follow_up"`
	FollowUpMaterialID int64      `json:"follow_up_material_id,omitempty"`
	FollowUpTitle      string     `json:"follow_up_title,omitempty"`
	RankInInterest     int        `json:"rank_in_interest"`
}

// DisplayTitle returns the Chinese title when available, falling back to the original 资料 title.
func (d DailyDigestItem) DisplayTitle() string {
	if d.ZhTitle != "" {
		return d.ZhTitle
	}
	return d.OriginalTitle
}

// DailyDigestColumn groups all 日报 items assigned to one 关注领域.
type DailyDigestColumn struct {
	InterestID         int64             `json:"interest_id"`
	InterestName       string            `json:"interest_name"`
	InterestSlug       string            `json:"interest_slug"`
	InterestVisibility Visibility        `json:"interest_visibility"`
	Items              []DailyDigestItem `json:"items"`
}

// DailyDigest is a complete viewer-scoped 日报 issue for one Asia/Shanghai date.
type DailyDigest struct {
	DigestDate  string              `json:"digest_date"`
	PeriodStart time.Time           `json:"period_start"`
	PeriodEnd   time.Time           `json:"period_end"`
	TriggerMode DigestTriggerMode   `json:"trigger_mode"`
	GeneratedAt time.Time           `json:"generated_at"`
	Scope       DigestScope         `json:"scope"`
	TotalItems  int                 `json:"total_items"`
	Columns     []DailyDigestColumn `json:"columns"`
}

// DailyDigestSummary is a lightweight archive row scoped to the current viewer.
type DailyDigestSummary struct {
	DigestDate  string            `json:"digest_date"`
	TriggerMode DigestTriggerMode `json:"trigger_mode"`
	GeneratedAt time.Time         `json:"generated_at"`
	TotalItems  int               `json:"total_items"`
	ColumnCount int               `json:"column_count"`
}

package domain

import "time"

const (
	// DefaultEmbeddingBaseURL is the default SiliconFlow OpenAI-compatible free embedding endpoint.
	DefaultEmbeddingBaseURL = "https://api.siliconflow.cn/v1"
	// DefaultEmbeddingModel is the default free multilingual embedding model on SiliconFlow.
	DefaultEmbeddingModel = "BAAI/bge-m3"
	// EventRecallWindowDays bounds candidate vector/lexical scanning and 14-day embedding recomputation (ADR-0004).
	EventRecallWindowDays = 14
	// HeatWindowHours is the sliding 48-hour window for unique independent 信源 heat calculation (ADR-0005).
	HeatWindowHours = 48
	// HeatHalfLifeHours is the 24-hour exponential decay half-life for event 热度.
	HeatHalfLifeHours = 24.0
	// HeatCompareHours is the snapshot lookback interval used to badge "上升" and "新".
	HeatCompareHours = 6
)

// EventRelation classifies how a 资料 relates to candidate global 事件.
type EventRelation string

const (
	EventRelationInitial        EventRelation = "INITIAL"         // 新建事件的首发资料
	EventRelationSameOccurrence EventRelation = "SAME_OCCURRENCE" // 同一次发生
	EventRelationSameStory      EventRelation = "SAME_STORY"      // 同一事件的不同进展
	EventRelationUnrelated      EventRelation = "UNRELATED"       // 不同的事（模型原始判定）
	EventRelationRoundup        EventRelation = "ROUNDUP"         // 多事件综合稿（不与单事件合并）
)

// ValidModelVerdict reports whether r is one of the 4 strict model grouping verdicts.
func (r EventRelation) ValidModelVerdict() bool {
	switch r {
	case EventRelationSameOccurrence, EventRelationSameStory, EventRelationUnrelated, EventRelationRoundup:
		return true
	default:
		return false
	}
}

// Label returns a Chinese display label aligned with GLOSSARY.md.
func (r EventRelation) Label() string {
	switch r {
	case EventRelationInitial:
		return "首发报道"
	case EventRelationSameOccurrence:
		return "同次报道"
	case EventRelationSameStory:
		return "新进展"
	case EventRelationRoundup:
		return "多事件综合稿"
	default:
		return string(r)
	}
}

// RecallMode records whether candidate 事件 recall used dense vectors or lexical overlap fallback.
type RecallMode string

const (
	RecallModeVector  RecallMode = "vector"
	RecallModeLexical RecallMode = "lexical"
	RecallModeNone    RecallMode = "none"
)

// HeatTrend marks a global 事件 as newly emerged or rising relative to 6 hours ago.
type HeatTrend string

const (
	HeatTrendSteady HeatTrend = "steady"
	HeatTrendNew    HeatTrend = "new"
	HeatTrendRising HeatTrend = "rising"
)

// Label returns the Chinese badge text for HeatTrend.
func (t HeatTrend) Label() string {
	switch t {
	case HeatTrendNew:
		return "新"
	case HeatTrendRising:
		return "上升"
	default:
		return ""
	}
}

// MaterialEmbeddingInfo summarizes a persisted embedding vector without shipping raw float arrays over JSON.
type MaterialEmbeddingInfo struct {
	MaterialID int64     `json:"material_id"`
	Model      string    `json:"model"`
	Dims       int       `json:"dims"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// MaterialEventGrouping summarizes how a single 资料 was grouped into a global 事件.
type MaterialEventGrouping struct {
	MaterialID      int64         `json:"material_id"`
	EventID         *int64        `json:"event_id,omitempty"`
	EventTitle      string        `json:"event_title,omitempty"`
	Relation        EventRelation `json:"relation"`
	RecallMode      RecallMode    `json:"recall_mode"`
	Reviewed        bool          `json:"reviewed"`
	Reason          string        `json:"reason,omitempty"`
	ManualLocked    bool          `json:"manual_locked"`
	ManualNote      string        `json:"manual_note,omitempty"`
	ManualUpdatedAt *time.Time    `json:"manual_updated_at,omitempty"`
	OccurredAt      time.Time     `json:"occurred_at"`
	CreatedAt       time.Time     `json:"created_at"`
}

// EventCandidate represents a recent global 事件 passed to similarity recall and grouping models.
type EventCandidate struct {
	ID              int64
	Title           string
	Summary         string
	EmbeddingModel  string
	EmbeddingVector []float32
	LastActivityAt  time.Time
	Similarity      float64
	RecallMode      RecallMode
}

// EventTimelinePreview is a compact report entry rendered inside homepage/interest card accordions.
type EventTimelinePreview struct {
	MaterialID int64         `json:"material_id"`
	Title      string        `json:"title"`
	URL        string        `json:"url"`
	SourceName string        `json:"source_name"`
	Relation   EventRelation `json:"relation"`
	OccurredAt time.Time     `json:"occurred_at"`
}

// HotEvent represents one entry in the global 热点事件榜.
type HotEvent struct {
	ID                 int64      `json:"id"`
	Title              string     `json:"title"`
	Summary            string     `json:"summary"`
	Heat               float64    `json:"heat"`
	PreviousHeat6h     float64    `json:"previous_heat_6h"`
	HeatDelta6h        float64    `json:"heat_delta_6h"`
	Trend              HeatTrend  `json:"trend"`
	TrendLabel         string     `json:"trend_label,omitempty"`
	UniqueSourceCount  int        `json:"unique_source_count"`
	VisibleReportCount int        `json:"visible_report_count"`
	FollowUpCount      int        `json:"follow_up_count"`
	QualifiedHot       bool       `json:"qualified_hot"`
	QualifiedHotAt     *time.Time `json:"qualified_hot_at,omitempty"`
	FirstSeenAt        time.Time  `json:"first_seen_at"`
	LastActivityAt     time.Time  `json:"last_activity_at"`
}

// EventTimelineItem represents one associated 资料 on the 事件详情页 timeline.
type EventTimelineItem struct {
	MaterialID  int64             `json:"material_id"`
	Title       string            `json:"title"`
	URL         string            `json:"url"`
	Excerpt     string            `json:"excerpt"`
	SourceID    int64             `json:"source_id"`
	SourceName  string            `json:"source_name"`
	SourceTier  SourceTier        `json:"source_tier"`
	Relation    EventRelation     `json:"relation"`
	Reason      string            `json:"reason,omitempty"`
	Interests   []InterestSummary `json:"interests"`
	PublishedAt time.Time         `json:"published_at"`
	OccurredAt  time.Time         `json:"occurred_at"`
}

// TimelineOrder controls the chronological direction of an 事件详情页 timeline.
type TimelineOrder string

const (
	TimelineOrderDesc TimelineOrder = "desc" // 最新在前
	TimelineOrderAsc  TimelineOrder = "asc"  // 最早在前
)

// ParseTimelineOrder parses a query parameter into a valid TimelineOrder (defaults to 最新在前).
func ParseTimelineOrder(raw string) TimelineOrder {
	if raw == "asc" || raw == "ASC" {
		return TimelineOrderAsc
	}
	return TimelineOrderDesc
}

// EventDetail is the complete visibility-filtered model for an 事件详情页.
type EventDetail struct {
	Event      HotEvent            `json:"event"`
	Order      TimelineOrder       `json:"order"` // "desc" (最新在前) or "asc" (最早在前)
	Selections []SelectedCard      `json:"selections"`
	Timeline   []EventTimelineItem `json:"timeline"`
}

// EmbeddingRecomputeSummary summarizes a 14-day embedding recomputation triggered from admin.
type EmbeddingRecomputeSummary struct {
	Model          string `json:"model"`
	Scanned        int    `json:"scanned"`
	Updated        int    `json:"updated"`
	Failed         int    `json:"failed"`
	EventsRefreshed int   `json:"events_refreshed"`
}

// HeatRefreshSummary summarizes a heat calculation and snapshot recording pass.
type HeatRefreshSummary struct {
	EvaluatedEvents   int `json:"evaluated_events"`
	SnapshotsRecorded int `json:"snapshots_recorded"`
}

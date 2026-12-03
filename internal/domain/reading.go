package domain

import "time"

// MaterialDetailSelection represents one visible 精选 entry on a 资料详情页.
type MaterialDetailSelection struct {
	SelectionID     int64      `json:"selection_id"`
	InterestID      int64      `json:"interest_id"`
	InterestName    string     `json:"interest_name"`
	InterestSlug    string     `json:"interest_slug"`
	InterestVis     Visibility `json:"interest_visibility"`
	ZhTitle         string     `json:"zh_title"`
	ZhSummary       string     `json:"zh_summary"`
	SelectionReason string     `json:"selection_reason"`
	AverageScore    float64    `json:"average_score"`
	SelectedAt      time.Time  `json:"selected_at"`
}

// MaterialEventLink links a 资料 to its parent 事件 on the detail page.
type MaterialEventLink struct {
	EventID      int64         `json:"event_id"`
	Title        string        `json:"title"`
	Relation     EventRelation `json:"relation"`
	QualifiedHot bool          `json:"qualified_hot"`
}

// MaterialTranslation stores a cached on-demand Chinese full-text translation for a 资料.
type MaterialTranslation struct {
	MaterialID     int64     `json:"material_id"`
	TranslatedBody string    `json:"translated_body"`
	Model          string    `json:"model"`
	Cached         bool      `json:"cached"`
	TranslatedAt   time.Time `json:"translated_at"`
}

// MaterialDetail is the full visibility-filtered view model for a single 资料详情页.
type MaterialDetail struct {
	Material            Material                  `json:"material"`
	DisplayTitle        string                    `json:"display_title"`
	Selections          []MaterialDetailSelection `json:"selections"`
	Event               *MaterialEventLink        `json:"event,omitempty"`
	Translation         *MaterialTranslation      `json:"translation,omitempty"`
	TranslationEligible bool                      `json:"translation_eligible"`
}

// SearchResultItem represents a single FTS5 search hit visible to the caller.
type SearchResultItem struct {
	MaterialID   int64             `json:"material_id"`
	DisplayTitle string            `json:"display_title"`
	OriginalTitle string           `json:"original_title"`
	ZhTitle      string            `json:"zh_title,omitempty"`
	ZhSummary    string            `json:"zh_summary,omitempty"`
	Snippet      string            `json:"snippet,omitempty"`
	URL          string            `json:"url"`
	SourceName   string            `json:"source_name"`
	SourceTier   SourceTier        `json:"source_tier"`
	PublishedAt  time.Time         `json:"published_at"`
	Interests    []InterestSummary `json:"interests,omitempty"`
	EventID      int64             `json:"event_id,omitempty"`
	EventTitle   string            `json:"event_title,omitempty"`
}

// SearchResponse wraps the FTS5 search query results.
type SearchResponse struct {
	Query string             `json:"query"`
	Total int                `json:"total"`
	Items []SearchResultItem `json:"items"`
}

package domain

import "time"

// Visibility controls whether 访客 can see a 关注领域 and its exclusive 资料.
type Visibility string

const (
	VisibilityPrivate Visibility = "private" // 私密（默认）
	VisibilityPublic  Visibility = "public"  // 公开
)

// Valid reports whether v is a supported visibility value.
func (v Visibility) Valid() bool {
	return v == VisibilityPrivate || v == VisibilityPublic
}

// Label returns the domain glossary label in Chinese.
func (v Visibility) Label() string {
	if v == VisibilityPublic {
		return "公开"
	}
	return "私密"
}

// SelectionMode controls how a 关注领域 promotes 资料 into 精选.
type SelectionMode string

const (
	SelectionModePerItem    SelectionMode = "per_item"    // 逐条评分
	SelectionModeHeatDriven SelectionMode = "heat_driven" // 热度驱动
)

// Valid reports whether m is a supported selection mode.
func (m SelectionMode) Valid() bool {
	return m == SelectionModePerItem || m == SelectionModeHeatDriven
}

// Label returns the domain glossary label in Chinese.
func (m SelectionMode) Label() string {
	if m == SelectionModeHeatDriven {
		return "热度驱动"
	}
	return "逐条评分"
}

// SourceKind represents the ingestion method of a 信源.
type SourceKind string

const (
	SourceKindRSS     SourceKind = "rss"
	SourceKindWebList SourceKind = "web_list"
	SourceKindJSON    SourceKind = "json"
	SourceKindPush    SourceKind = "push"
)

// Valid reports whether k is a supported source kind.
func (k SourceKind) Valid() bool {
	switch k {
	case SourceKindRSS, SourceKindWebList, SourceKindJSON, SourceKindPush:
		return true
	default:
		return false
	}
}

// Label returns the domain glossary label in Chinese.
func (k SourceKind) Label() string {
	switch k {
	case SourceKindRSS:
		return "RSS"
	case SourceKindWebList:
		return "网页列表"
	case SourceKindJSON:
		return "JSON 接口"
	case SourceKindPush:
		return "外部推送"
	default:
		return string(k)
	}
}

// SourceTier represents 信源等级: 1 官方一手, 2 官方账号与准官方, 3 媒体与个人.
type SourceTier int

const (
	SourceTierOfficial     SourceTier = 1
	SourceTierSemiOfficial SourceTier = 2
	SourceTierMedia        SourceTier = 3
)

// Valid reports whether t is within tiers 1..3.
func (t SourceTier) Valid() bool {
	return t >= SourceTierOfficial && t <= SourceTierMedia
}

// Label returns the domain glossary label in Chinese.
func (t SourceTier) Label() string {
	switch t {
	case SourceTierOfficial:
		return "一级·官方一手"
	case SourceTierSemiOfficial:
		return "二级·官方账号与准官方"
	default:
		return "三级·媒体与个人"
	}
}

// DefaultSourceFetchIntervalMinutes is the default polling interval for pullable 信源.
const DefaultSourceFetchIntervalMinutes = 60

// DefaultSourceDailyLimit is the default per-source daily processing cap (Asia/Shanghai day).
const DefaultSourceDailyLimit = 50

// SourceConfig holds ingestion-method-specific settings for a 信源.
type SourceConfig struct {
	// RSS options
	FetchFullText bool `json:"fetch_full_text,omitempty"`

	// Web list options (网页列表)
	ListSelector    string `json:"list_selector,omitempty"`
	TitleSelector   string `json:"title_selector,omitempty"`
	LinkSelector    string `json:"link_selector,omitempty"`
	ContentSelector string `json:"content_selector,omitempty"`
	UseJinaReader   bool   `json:"use_jina_reader,omitempty"`

	// JSON API options (JSON 接口)
	ItemsPath       string `json:"items_path,omitempty"`
	TitleField      string `json:"title_field,omitempty"`
	URLField        string `json:"url_field,omitempty"`
	BodyField       string `json:"body_field,omitempty"`
	PublishedField  string `json:"published_field,omitempty"`
	ItemURLTemplate string `json:"item_url_template,omitempty"`
}

// DefaultHeatMinSources is the default 48-hour independent 信源 minimum for 热度驱动 关注领域 (ADR-0005).
const DefaultHeatMinSources = 3

// Interest represents a 关注领域.
type Interest struct {
	ID              int64         `json:"id"`
	Name            string        `json:"name"`
	Slug            string        `json:"slug"`
	Visibility      Visibility    `json:"visibility"`
	SelectionMode   SelectionMode `json:"selection_mode"`
	SelectionPrompt string        `json:"selection_prompt"`
	ThresholdTier1  int           `json:"threshold_tier1"`
	ThresholdTier2  int           `json:"threshold_tier2"`
	ThresholdTier3  int           `json:"threshold_tier3"`
	HeatMinSources  int           `json:"heat_min_sources"`
	Enabled         bool          `json:"enabled"`
	CreatedAt       time.Time     `json:"created_at"`
	UpdatedAt       time.Time     `json:"updated_at"`
}

// ThresholdForTier returns the configured selection threshold for the given 信源等级.
func (it Interest) ThresholdForTier(tier SourceTier) int {
	switch tier {
	case SourceTierOfficial:
		return it.ThresholdTier1
	case SourceTierSemiOfficial:
		return it.ThresholdTier2
	default:
		return it.ThresholdTier3
	}
}

// InterestSummary is a lightweight reference to a 关注领域 shown on 资料 cards.
type InterestSummary struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Slug       string     `json:"slug"`
	Visibility Visibility `json:"visibility"`
}

// Source represents a 信源 mounted to one or more 关注领域.
type Source struct {
	ID                   int64        `json:"id"`
	Name                 string       `json:"name"`
	Kind                 SourceKind   `json:"kind"`
	URL                  string       `json:"url"`
	Tier                 SourceTier   `json:"tier"`
	Enabled              bool         `json:"enabled"`
	FetchIntervalMinutes int          `json:"fetch_interval_minutes"`
	DailyLimit           int          `json:"daily_limit"`
	Config               SourceConfig `json:"config"`
	PushToken            string       `json:"push_token,omitempty"`
	InterestIDs          []int64      `json:"interest_ids"`
	LastCollectedAt      *time.Time   `json:"last_collected_at,omitempty"`
	LastInsertedCount    int          `json:"last_inserted_count"`
	LastError            string       `json:"last_error,omitempty"`
	CreatedAt            time.Time    `json:"created_at"`
	UpdatedAt            time.Time    `json:"updated_at"`
}

// Material represents a 资料 collected from a 信源.
type Material struct {
	ID                 int64             `json:"id"`
	SourceID           int64             `json:"source_id"`
	SourceName         string            `json:"source_name"`
	SourceTier         SourceTier        `json:"source_tier"`
	Title              string            `json:"title"`
	URL                string            `json:"url"`
	CanonicalURL       string            `json:"canonical_url"`
	ContentFingerprint string            `json:"content_fingerprint"`
	Body               string            `json:"body"`
	PublishedAt        time.Time         `json:"published_at"`
	CollectedAt        time.Time         `json:"collected_at"`
	ExpiredAt          *time.Time        `json:"expired_at,omitempty"`
	BodyCleanedAt      *time.Time        `json:"body_cleaned_at,omitempty"`
	Interests          []InterestSummary `json:"interests"`
}

// MaterialExpiryAge is the 72-hour window after which an unprocessed 资料 becomes 过期资料.
const MaterialExpiryAge = 72 * time.Hour

// IsExpiredAt reports whether this 资料 is 过期资料: already marked, or past the 72-hour window
// since collection. 付费模型调用 must consult it at the moment of spending, so the guarantee
// does not depend on the background expiry sweep having run first.
func (m Material) IsExpiredAt(now time.Time) bool {
	if m.ExpiredAt != nil {
		return true
	}
	if m.CollectedAt.IsZero() {
		return false
	}
	return now.Sub(m.CollectedAt) > MaterialExpiryAge
}

// PreviewMaterial represents a parsed 资料 returned by 信源试抓 without persistence.
type PreviewMaterial struct {
	Title        string    `json:"title"`
	URL          string    `json:"url"`
	CanonicalURL string    `json:"canonical_url"`
	Body         string    `json:"body"`
	PublishedAt  time.Time `json:"published_at"`
}

// CollectResult summarizes a single 信源采集 run.
type CollectResult struct {
	SourceID       int64 `json:"source_id"`
	Fetched        int   `json:"fetched"`
	Inserted       int   `json:"inserted"`
	Duplicate      int   `json:"duplicate"`
	SkippedByLimit int   `json:"skipped_by_limit,omitempty"`
}

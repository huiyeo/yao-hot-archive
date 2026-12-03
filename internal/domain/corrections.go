package domain

import "time"

// ManualCorrectionAction identifies a persisted 人工修正 or unlock action.
type ManualCorrectionAction string

const (
	ManualActionSetScore        ManualCorrectionAction = "score"
	ManualActionForceSelect     ManualCorrectionAction = "force_select"
	ManualActionForceExclude    ManualCorrectionAction = "force_exclude"
	ManualActionUnlockSelection ManualCorrectionAction = "unlock_selection"
	ManualActionMoveEvent       ManualCorrectionAction = "move_event"
	ManualActionMergeEvents     ManualCorrectionAction = "merge_events"
	ManualActionSplitEvent      ManualCorrectionAction = "split_event"
	ManualActionUnlockEvent     ManualCorrectionAction = "unlock_event_grouping"
)

// Label returns a Chinese display label aligned with GLOSSARY.md.
func (a ManualCorrectionAction) Label() string {
	switch a {
	case ManualActionSetScore:
		return "人工修正评分"
	case ManualActionForceSelect:
		return "强制设为精选"
	case ManualActionForceExclude:
		return "强制排除出精选"
	case ManualActionUnlockSelection:
		return "解除评分与精选锁定"
	case ManualActionMoveEvent:
		return "移入已有事件"
	case ManualActionMergeEvents:
		return "合并事件"
	case ManualActionSplitEvent:
		return "拆分为独立事件"
	case ManualActionUnlockEvent:
		return "解除事件归属锁定"
	default:
		return string(a)
	}
}

// ManualSelectionAction identifies how 站主 performs 人工修正 on a 资料's score or 精选 status.
type ManualSelectionAction string

const (
	ManualSelectionSetScore     ManualSelectionAction = ManualSelectionAction(ManualActionSetScore)     // 调整评分（按门槛判定精选）
	ManualSelectionForceSelect  ManualSelectionAction = ManualSelectionAction(ManualActionForceSelect)  // 强制设为精选
	ManualSelectionForceExclude ManualSelectionAction = ManualSelectionAction(ManualActionForceExclude) // 强制排除出精选
)

// Valid reports whether a is a supported 人工修正 selection action.
func (a ManualSelectionAction) Valid() bool {
	switch a {
	case ManualSelectionSetScore, ManualSelectionForceSelect, ManualSelectionForceExclude:
		return true
	default:
		return false
	}
}

// Label returns a Chinese display label aligned with GLOSSARY.md.
func (a ManualSelectionAction) Label() string {
	return ManualCorrectionAction(a).Label()
}

// ManualCorrectionTarget distinguishes selection-level and event-grouping-level 人工修正 records.
type ManualCorrectionTarget string

const (
	ManualCorrectionTargetSelection     ManualCorrectionTarget = "selection"
	ManualCorrectionTargetEventGrouping ManualCorrectionTarget = "event_grouping"
)

// ManualCorrectionLog records one persisted 人工修正 or unlock action for admin diagnostics audit.
type ManualCorrectionLog struct {
	ID           int64                  `json:"id"`
	TargetType   ManualCorrectionTarget `json:"target_type"`
	Action       ManualCorrectionAction `json:"action"`
	ActionLabel  string                 `json:"action_label"`
	MaterialID   *int64                 `json:"material_id,omitempty"`
	InterestID   *int64                 `json:"interest_id,omitempty"`
	InterestName string                 `json:"interest_name,omitempty"`
	EventID      *int64                 `json:"event_id,omitempty"`
	EventTitle   string                 `json:"event_title,omitempty"`
	Detail       string                 `json:"detail"`
	Note         string                 `json:"note,omitempty"`
	CreatedAt    time.Time              `json:"created_at"`
}

// EventOption is a lightweight event summary for 站主 admin selectors.
type EventOption struct {
	ID          int64     `json:"id"`
	Title       string    `json:"title"`
	Heat        float64   `json:"heat"`
	ReportCount int       `json:"report_count"`
	LastActAt   time.Time `json:"last_activity_at"`
}

// EventMoveResult summarizes moving one 资料 into another existing global 事件.
type EventMoveResult struct {
	MaterialID         int64    `json:"material_id"`
	PreviousEventID    *int64   `json:"previous_event_id,omitempty"`
	DeletedPreviousEvt bool     `json:"deleted_previous_event"`
	TargetEvent        HotEvent `json:"target_event"`
}

// EventMergeResult summarizes merging a source global 事件 into a target global 事件.
type EventMergeResult struct {
	SourceEventID    int64    `json:"source_event_id"`
	TargetEventID    int64    `json:"target_event_id"`
	MovedMaterialIDs []int64  `json:"moved_material_ids"`
	TargetEvent      HotEvent `json:"target_event"`
}

// EventSplitResult summarizes splitting one 资料 into a standalone new global 事件.
type EventSplitResult struct {
	MaterialID      int64    `json:"material_id"`
	PreviousEventID *int64   `json:"previous_event_id,omitempty"`
	NewEvent        HotEvent `json:"new_event"`
}

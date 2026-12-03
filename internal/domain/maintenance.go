package domain

import "time"

// JobType identifies a scheduled or manually triggered background operational task.
type JobType string

const (
	JobTypeIngest      JobType = "ingest"
	JobTypePipeline    JobType = "pipeline"
	JobTypeDigest      JobType = "digest"
	JobTypeExpiry      JobType = "expiry"
	JobTypeBodyCleanup JobType = "body_cleanup"
	JobTypeR2Backup    JobType = "r2_backup"
)

// AllJobTypes lists every operational job type in display order.
var AllJobTypes = []JobType{
	JobTypeIngest,
	JobTypePipeline,
	JobTypeDigest,
	JobTypeExpiry,
	JobTypeBodyCleanup,
	JobTypeR2Backup,
}

// Valid reports whether j is a supported JobType.
func (j JobType) Valid() bool {
	switch j {
	case JobTypeIngest, JobTypePipeline, JobTypeDigest, JobTypeExpiry, JobTypeBodyCleanup, JobTypeR2Backup:
		return true
	default:
		return false
	}
}

// Label returns the domain glossary label in Chinese.
func (j JobType) Label() string {
	switch j {
	case JobTypeIngest:
		return "信源采集"
	case JobTypePipeline:
		return "模型处理"
	case JobTypeDigest:
		return "每日日报"
	case JobTypeExpiry:
		return "过期标记"
	case JobTypeBodyCleanup:
		return "正文清理"
	case JobTypeR2Backup:
		return "R2 备份"
	default:
		return string(j)
	}
}

// JobTriggerMode distinguishes scheduled vs owner manual runs.
type JobTriggerMode string

const (
	JobTriggerScheduled JobTriggerMode = "scheduled"
	JobTriggerManual    JobTriggerMode = "manual"
)

// Label returns the Chinese label for a trigger mode.
func (m JobTriggerMode) Label() string {
	if m == JobTriggerManual {
		return "手动触发"
	}
	return "定时任务"
}

// JobRunStatus represents the outcome of a single job execution.
type JobRunStatus string

const (
	JobRunStatusSuccess JobRunStatus = "success"
	JobRunStatusFailed  JobRunStatus = "failed"
	JobRunStatusSkipped JobRunStatus = "skipped"
)

// Label returns the Chinese label for a run status.
func (s JobRunStatus) Label() string {
	switch s {
	case JobRunStatusSuccess:
		return "成功"
	case JobRunStatusFailed:
		return "失败"
	case JobRunStatusSkipped:
		return "已跳过"
	default:
		return string(s)
	}
}

// JobRunLog records one historical execution of a background or manual task.
type JobRunLog struct {
	ID             int64          `json:"id"`
	JobType        JobType        `json:"job_type"`
	JobLabel       string         `json:"job_label"`
	TriggerMode    JobTriggerMode `json:"trigger_mode"`
	Status         JobRunStatus   `json:"status"`
	StartedAt      time.Time      `json:"started_at"`
	FinishedAt     time.Time      `json:"finished_at"`
	DurationMS     int64          `json:"duration_ms"`
	ProcessedCount int            `json:"processed_count"`
	Detail         string         `json:"detail,omitempty"`
	ErrorSummary   string         `json:"error_summary,omitempty"`
}

// ExpiryRunResult summarizes a 72-hour material expiration pass.
type ExpiryRunResult struct {
	ExpiredCount int       `json:"expired_count"`
	Run          JobRunLog `json:"run"`
}

// BodyCleanupRunResult summarizes a 30-day non-selected body cleanup pass.
type BodyCleanupRunResult struct {
	CleanedCount int       `json:"cleaned_count"`
	Run          JobRunLog `json:"run"`
}

// BackupRunResult summarizes an online SQLite snapshot upload to Cloudflare R2.
type BackupRunResult struct {
	ObjectKey   string    `json:"object_key,omitempty"`
	SizeBytes   int64     `json:"size_bytes"`
	DeletedKeys []string  `json:"deleted_keys,omitempty"`
	Verified    bool      `json:"verified"`
	Run         JobRunLog `json:"run"`
}

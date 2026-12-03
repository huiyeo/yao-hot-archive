package backup

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/store"
)

// MaintenanceService coordinates scheduled and manual lifecycle & disaster-recovery tasks:
// 72h 过期资料 marking, 30-day unselected body cleanup, and daily online R2 backups.
type MaintenanceService struct {
	store    *store.Store
	backuper *R2Backuper
	clk      clock.Clock

	mu sync.Mutex
}

// NewMaintenanceService constructs a MaintenanceService backed by Store and R2Backuper.
func NewMaintenanceService(st *store.Store, backuper *R2Backuper, clk clock.Clock) *MaintenanceService {
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &MaintenanceService{
		store:    st,
		backuper: backuper,
		clk:      clk,
	}
}

// R2Configured reports whether Cloudflare R2 backup credentials are configured.
func (m *MaintenanceService) R2Configured() bool {
	return m != nil && m.backuper != nil && m.backuper.Configured()
}

func (m *MaintenanceService) runLoggedJob(
	ctx context.Context,
	jobType domain.JobType,
	mode domain.JobTriggerMode,
	fn func(startedAt time.Time) (processedCount int, detail string, err error),
) (domain.JobRunLog, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	startedWall := time.Now()
	startedAt := m.clk.Now()
	count, detail, err := fn(startedAt)
	finishedAt := m.clk.Now()
	durMS := time.Since(startedWall).Milliseconds()

	run := domain.JobRunLog{
		JobType:        jobType,
		TriggerMode:    mode,
		Status:         domain.JobRunStatusSuccess,
		StartedAt:      startedAt,
		FinishedAt:     finishedAt,
		DurationMS:     durMS,
		ProcessedCount: count,
		Detail:         detail,
	}
	if err != nil {
		run.Status = domain.JobRunStatusFailed
		run.ProcessedCount = 0
		run.Detail = ""
		run.ErrorSummary = err.Error()
	}
	if saved, recErr := m.store.RecordJobRun(ctx, run); recErr == nil {
		run = saved
	}
	return run, err
}

// RunExpiry executes one 72-hour material expiration pass and persists a job_run_logs entry.
func (m *MaintenanceService) RunExpiry(ctx context.Context, mode domain.JobTriggerMode) (domain.ExpiryRunResult, error) {
	var count int
	run, err := m.runLoggedJob(ctx, domain.JobTypeExpiry, mode, func(startedAt time.Time) (int, string, error) {
		c, err := m.store.MarkExpiredMaterials(ctx, startedAt)
		count = c
		return c, fmt.Sprintf("标记 %d 条超过 72 小时未处理的过期资料", c), err
	})
	if err != nil {
		return domain.ExpiryRunResult{Run: run}, err
	}
	return domain.ExpiryRunResult{ExpiredCount: count, Run: run}, nil
}

// RunBodyCleanup executes one 30-day unselected body cleanup pass and persists a job_run_logs entry.
func (m *MaintenanceService) RunBodyCleanup(ctx context.Context, mode domain.JobTriggerMode) (domain.BodyCleanupRunResult, error) {
	var count int
	run, err := m.runLoggedJob(ctx, domain.JobTypeBodyCleanup, mode, func(startedAt time.Time) (int, string, error) {
		c, err := m.store.CleanStaleUnselectedBodies(ctx, startedAt)
		count = c
		return c, fmt.Sprintf("清理 %d 条满 30 天未入选资料的正文并同步移除 FTS5 正文索引", c), err
	})
	if err != nil {
		return domain.BodyCleanupRunResult{Run: run}, err
	}
	return domain.BodyCleanupRunResult{CleanedCount: count, Run: run}, nil
}

// RunR2Backup exports a consistent gzipped SQLite snapshot, verifies it, uploads to R2,
// prunes >30d remote snapshots, and persists a job_run_logs entry.
func (m *MaintenanceService) RunR2Backup(ctx context.Context, mode domain.JobTriggerMode) (domain.BackupRunResult, error) {
	var snapRes SnapshotBackupResult
	run, err := m.runLoggedJob(ctx, domain.JobTypeR2Backup, mode, func(_ time.Time) (int, string, error) {
		res, err := m.backuper.Run(ctx)
		snapRes = res
		detail := fmt.Sprintf("上传 %s（%d 字节，校验通过，清理旧快照 %d 个）", res.ObjectKey, res.SizeBytes, len(res.DeletedKeys))
		return 1, detail, err
	})
	return domain.BackupRunResult{
		ObjectKey:   snapRes.ObjectKey,
		SizeBytes:   snapRes.SizeBytes,
		DeletedKeys: snapRes.DeletedKeys,
		Verified:    snapRes.Verified,
		Run:         run,
	}, err
}

// RunDue checks scheduled maintenance windows against clk.Now() (Asia/Shanghai) and runs any due jobs:
// - 72h expiry: at most once per hour
// - 30-day body cleanup: once per Asia/Shanghai day at >= 02:00
// - R2 daily online backup: once per Asia/Shanghai day at >= 03:00 (when R2 is configured)
func (m *MaintenanceService) RunDue(ctx context.Context) {
	now := m.clk.Now()
	nowSH := now.In(clock.ShanghaiLocation)
	today := nowSH.Format("2006-01-02")

	// 1. 72h expiry (hourly cadence)
	lastExpiry, err := m.store.LastScheduledJobRunAt(ctx, domain.JobTypeExpiry)
	if err == nil && (lastExpiry == nil || now.Sub(*lastExpiry) >= time.Hour) {
		_, _ = m.RunExpiry(ctx, domain.JobTriggerScheduled)
	}

	// 2. 30-day body cleanup (daily >= 02:00 Asia/Shanghai)
	if nowSH.Hour() >= 2 {
		ranToday, err := m.store.HasScheduledJobRunOnDate(ctx, domain.JobTypeBodyCleanup, today)
		if err == nil && !ranToday {
			_, _ = m.RunBodyCleanup(ctx, domain.JobTriggerScheduled)
		}
	}

	// 3. Daily R2 online backup (daily >= 03:00 Asia/Shanghai when configured)
	if m.R2Configured() && nowSH.Hour() >= 3 {
		ranToday, err := m.store.HasScheduledJobRunOnDate(ctx, domain.JobTypeR2Backup, today)
		if err == nil && !ranToday {
			_, _ = m.RunR2Backup(ctx, domain.JobTriggerScheduled)
		}
	}
}

package ingest

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/store"
)

const defaultSchedulerPollInterval = time.Minute

// Scheduler periodically checks all enabled pullable 信源 against the Clock seam
// and dispatches due collections with bounded concurrency.
type Scheduler struct {
	store     *store.Store
	collector *Collector
	clk       clock.Clock
	onTick    func()

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewScheduler creates a built-in collection scheduler.
func NewScheduler(st *store.Store, collector *Collector, clk clock.Clock, onTick func()) *Scheduler {
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &Scheduler{
		store:     st,
		collector: collector,
		clk:       clk,
		onTick:    onTick,
	}
}

// RunDue runs one pass of scheduled collection for every enabled pullable 信源
// whose configured interval has elapsed at clk.Now().
func (s *Scheduler) RunDue(ctx context.Context) error {
	sources, err := s.store.ListSources(ctx)
	if err != nil {
		return err
	}

	now := s.clk.Now()
	dueIDs := make([]int64, 0, len(sources))
	for _, src := range sources {
		if !isDueSource(src, now) {
			continue
		}
		dueIDs = append(dueIDs, src.ID)
	}
	if len(dueIDs) == 0 {
		return nil
	}

	workers := s.collector.MaxConcurrency()
	if workers <= 0 {
		workers = defaultMaxConcurrency
	}
	if workers > len(dueIDs) {
		workers = len(dueIDs)
	}

	jobs := make(chan int64, len(dueIDs))
	for _, id := range dueIDs {
		jobs <- id
	}
	close(jobs)

	startedWall := time.Now()
	var (
		wg            sync.WaitGroup
		resMu         sync.Mutex
		totalInserted int
		errCount      int
		firstErr      string
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				if ctx.Err() != nil {
					return
				}
				res, err := s.collector.CollectSource(ctx, id)
				resMu.Lock()
				if err != nil {
					errCount++
					if firstErr == "" {
						firstErr = err.Error()
					}
				} else {
					totalInserted += res.Inserted
				}
				resMu.Unlock()
			}
		}()
	}
	wg.Wait()

	status := domain.JobRunStatusSuccess
	if errCount > 0 && totalInserted == 0 {
		status = domain.JobRunStatusFailed
	}
	_, _ = s.store.RecordJobRun(ctx, domain.JobRunLog{
		JobType:        domain.JobTypeIngest,
		TriggerMode:    domain.JobTriggerScheduled,
		Status:         status,
		StartedAt:      now,
		FinishedAt:     s.clk.Now(),
		DurationMS:     time.Since(startedWall).Milliseconds(),
		ProcessedCount: totalInserted,
		Detail:         fmt.Sprintf("定时采集 %d 个信源，新增 %d 条资料", len(dueIDs), totalInserted),
		ErrorSummary:   firstErr,
	})
	return nil
}

// Start launches the background scheduling loop until ctx is canceled or Stop is called.
func (s *Scheduler) Start(ctx context.Context, pollInterval time.Duration) {
	if pollInterval <= 0 {
		pollInterval = defaultSchedulerPollInterval
	}

	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		_ = s.RunDue(runCtx)
		if s.onTick != nil {
			s.onTick()
		}

		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				_ = s.RunDue(runCtx)
				if s.onTick != nil {
					s.onTick()
				}
			}
		}
	}()
}

// Stop cancels the background scheduling loop and waits for in-flight collections to finish.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

func isDueSource(src domain.Source, now time.Time) bool {
	if !src.Enabled || src.Kind == domain.SourceKindPush {
		return false
	}
	if src.LastCollectedAt == nil {
		return true
	}
	interval := src.FetchIntervalMinutes
	if interval <= 0 {
		interval = domain.DefaultSourceFetchIntervalMinutes
	}
	return now.Sub(*src.LastCollectedAt) >= time.Duration(interval)*time.Minute
}

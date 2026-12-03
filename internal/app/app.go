package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/huiyeo/yao-hot/internal/auth"
	"github.com/huiyeo/yao-hot/internal/backup"
	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/ingest"
	"github.com/huiyeo/yao-hot/internal/llm"
	"github.com/huiyeo/yao-hot/internal/pipeline"
	"github.com/huiyeo/yao-hot/internal/store"
	"github.com/huiyeo/yao-hot/internal/web"
)

// Config configures a single-process yao-hot application instance.
type Config struct {
	DBPath                   string
	AdminPassword            string
	SessionSecret            string
	CookieSecure             bool
	MaxResponseBody          int64
	MaxFetchConcurrency      int
	JinaReaderBaseURL        string
	JinaAPIKey               string
	PublicBaseURL            string
	RateLimitPublicPerMin    int
	RateLimitSearchPerMin    int
	RateLimitTranslatePerMin int
	R2                       backup.R2Config
	DisableDefaultSeed       bool
	Clock                    clock.Clock
	HTTPClient               *http.Client
}

// App is the top-level runnable yao-hot application.
type App struct {
	store     *store.Store
	collector *ingest.Collector
	scheduler *ingest.Scheduler
	pipeline  *pipeline.Processor
	handler   http.Handler
}

// New initializes the application, opens SQLite in WAL mode, and runs migrations.
func New(cfg Config) (*App, error) {
	if cfg.DBPath == "" {
		return nil, errors.New("DBPath is required")
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.RealClock{}
	}

	authMgr, err := auth.NewManager(cfg.AdminPassword, cfg.SessionSecret, cfg.CookieSecure, cfg.Clock)
	if err != nil {
		return nil, err
	}

	st, err := store.Open(context.Background(), cfg.DBPath, cfg.Clock.Now())
	if err != nil {
		return nil, err
	}
	if !cfg.DisableDefaultSeed {
		if _, err := st.EnsureDefaultSeed(context.Background(), cfg.Clock.Now()); err != nil {
			_ = st.Close()
			return nil, err
		}
	}

	gateway := llm.NewGateway(cfg.HTTPClient, st, cfg.Clock)
	proc := pipeline.NewProcessor(st, gateway, cfg.Clock)
	proc.Start(context.Background())

	r2Backuper := backup.NewR2Backuper(st, cfg.R2, cfg.HTTPClient, cfg.Clock)
	maint := backup.NewMaintenanceService(st, r2Backuper, cfg.Clock)

	collector := ingest.NewCollector(cfg.HTTPClient, st, cfg.Clock, ingest.CollectorOptions{
		MaxBodyBytes:        cfg.MaxResponseBody,
		MaxConcurrency:      cfg.MaxFetchConcurrency,
		JinaReaderBaseURL:   cfg.JinaReaderBaseURL,
		JinaAPIKey:          cfg.JinaAPIKey,
		OnMaterialPersisted: proc.OnMaterialPersisted,
		OnBatchInserted:     proc.Trigger,
	})
	webServer, err := web.NewServer(st, authMgr, collector, proc, gateway, maint, cfg.Clock, web.ServerOptions{
		PublicBaseURL: cfg.PublicBaseURL,
		RateLimits: web.RateLimitConfig{
			PublicPerMin:    cfg.RateLimitPublicPerMin,
			SearchPerMin:    cfg.RateLimitSearchPerMin,
			TranslatePerMin: cfg.RateLimitTranslatePerMin,
		},
	})
	if err != nil {
		proc.Stop()
		_ = st.Close()
		return nil, err
	}
	proc.SetOnSelectionPromoted(webServer.InvalidatePublicCache)
	scheduler := ingest.NewScheduler(st, collector, cfg.Clock, func() {
		proc.Trigger()
		tickCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		maint.RunDue(tickCtx)
		runScheduledDailyDigest(tickCtx, st, cfg.Clock, webServer.InvalidatePublicCache)
	})

	return &App{
		store:     st,
		collector: collector,
		scheduler: scheduler,
		pipeline:  proc,
		handler:   webServer,
	}, nil
}

// Handler returns the root HTTP handler for public pages, admin pages, and admin APIs.
func (a *App) Handler() http.Handler {
	return a.handler
}

// StartScheduler starts the built-in background collection scheduler loop.
func (a *App) StartScheduler(ctx context.Context, pollInterval time.Duration) {
	if a.scheduler != nil {
		a.scheduler.Start(ctx, pollInterval)
	}
}

// JournalMode returns the active SQLite journal mode (for startup verification).
func (a *App) JournalMode() (string, error) {
	return a.store.JournalMode(context.Background())
}

// Close cleanly shuts down background schedulers, pipeline workers, and database connections.
func (a *App) Close() error {
	if a.scheduler != nil {
		a.scheduler.Stop()
	}
	if a.pipeline != nil {
		a.pipeline.Stop()
	}
	if a.store == nil {
		return nil
	}
	return a.store.Close()
}

func runScheduledDailyDigest(ctx context.Context, st *store.Store, clk clock.Clock, invalidateCache func()) {
	startedWall := time.Now()
	startedAt := clk.Now()
	generated, err := st.EnsureDueDailyDigest(ctx, startedAt)
	durMS := time.Since(startedWall).Milliseconds()
	if err != nil {
		_, _ = st.RecordJobRun(ctx, domain.JobRunLog{
			JobType:      domain.JobTypeDigest,
			TriggerMode:  domain.JobTriggerScheduled,
			Status:       domain.JobRunStatusFailed,
			StartedAt:    startedAt,
			FinishedAt:   clk.Now(),
			DurationMS:   durMS,
			ErrorSummary: err.Error(),
		})
		return
	}
	if !generated {
		return
	}
	finishedAt := clk.Now()
	_, _ = st.RecordJobRun(ctx, domain.JobRunLog{
		JobType:        domain.JobTypeDigest,
		TriggerMode:    domain.JobTriggerScheduled,
		Status:         domain.JobRunStatusSuccess,
		StartedAt:      startedAt,
		FinishedAt:     finishedAt,
		DurationMS:     durMS,
		ProcessedCount: 1,
		Detail:         "定时生成今日日报：" + startedAt.In(clock.ShanghaiLocation).Format("2006-01-02"),
	})
	if invalidateCache != nil {
		invalidateCache()
	}
}

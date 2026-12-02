package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/huiyeo/yao-hot/internal/auth"
	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/ingest"
	"github.com/huiyeo/yao-hot/internal/store"
	"github.com/huiyeo/yao-hot/internal/web"
)

const defaultMaxResponseBody int64 = 5 << 20 // 5 MiB cap per response (ADR-0003)

// Config configures a single-process yao-hot application instance.
type Config struct {
	DBPath          string
	AdminPassword   string
	SessionSecret   string
	CookieSecure    bool
	MaxResponseBody int64
	Clock           clock.Clock
	HTTPClient      *http.Client
}

// App is the top-level runnable yao-hot application.
type App struct {
	store   *store.Store
	clock   clock.Clock
	handler http.Handler
}

// New initializes the application, opens SQLite in WAL mode, and runs migrations.
func New(cfg Config) (*App, error) {
	if cfg.DBPath == "" {
		return nil, errors.New("DBPath is required")
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.RealClock{}
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	if cfg.MaxResponseBody <= 0 {
		cfg.MaxResponseBody = defaultMaxResponseBody
	}

	authMgr, err := auth.NewManager(cfg.AdminPassword, cfg.SessionSecret, cfg.CookieSecure, cfg.Clock)
	if err != nil {
		return nil, err
	}

	st, err := store.Open(context.Background(), cfg.DBPath)
	if err != nil {
		return nil, err
	}

	collector := ingest.NewCollector(cfg.HTTPClient, st, cfg.Clock, cfg.MaxResponseBody)
	webServer, err := web.NewServer(st, authMgr, collector, cfg.Clock)
	if err != nil {
		_ = st.Close()
		return nil, err
	}

	return &App{
		store:   st,
		clock:   cfg.Clock,
		handler: webServer,
	}, nil
}

// Handler returns the root HTTP handler for public pages, admin pages, and admin APIs.
func (a *App) Handler() http.Handler {
	return a.handler
}

// JournalMode returns the active SQLite journal mode (for startup verification).
func (a *App) JournalMode() (string, error) {
	return a.store.JournalMode(context.Background())
}

// Close cleanly shuts down database connections and background resources.
func (a *App) Close() error {
	if a.store == nil {
		return nil
	}
	return a.store.Close()
}

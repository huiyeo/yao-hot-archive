package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/huiyeo/yao-hot/internal/app"
	"github.com/huiyeo/yao-hot/internal/backup"
	"github.com/huiyeo/yao-hot/internal/clock"
)

func main() {
	addr := envOr("YAO_HOT_ADDR", ":8080")
	dbPath := envOr("YAO_HOT_DB_PATH", "data/yao-hot.db")
	adminPassword := os.Getenv("YAO_HOT_ADMIN_PASSWORD")
	if adminPassword == "" {
		log.Fatal("YAO_HOT_ADMIN_PASSWORD must be set")
	}

	application, err := app.New(app.Config{
		DBPath:                   dbPath,
		AdminPassword:            adminPassword,
		SessionSecret:            os.Getenv("YAO_HOT_SESSION_SECRET"),
		CookieSecure:             os.Getenv("YAO_HOT_COOKIE_SECURE") == "true",
		MaxResponseBody:          envInt64("YAO_HOT_MAX_RESPONSE_BYTES", 0),
		MaxFetchConcurrency:      int(envInt64("YAO_HOT_MAX_FETCH_CONCURRENCY", 0)),
		JinaReaderBaseURL:        os.Getenv("YAO_HOT_JINA_BASE_URL"),
		JinaAPIKey:               os.Getenv("YAO_HOT_JINA_API_KEY"),
		PublicBaseURL:            os.Getenv("YAO_HOT_PUBLIC_BASE_URL"),
		RateLimitPublicPerMin:    int(envInt64("YAO_HOT_RATE_LIMIT_PUBLIC_PER_MIN", 0)),
		RateLimitSearchPerMin:    int(envInt64("YAO_HOT_RATE_LIMIT_SEARCH_PER_MIN", 0)),
		RateLimitTranslatePerMin: int(envInt64("YAO_HOT_RATE_LIMIT_TRANSLATE_PER_MIN", 0)),
		R2: backup.R2Config{
			Endpoint:        os.Getenv("YAO_HOT_R2_ENDPOINT"),
			Bucket:          os.Getenv("YAO_HOT_R2_BUCKET"),
			AccessKeyID:     os.Getenv("YAO_HOT_R2_ACCESS_KEY_ID"),
			SecretAccessKey: os.Getenv("YAO_HOT_R2_SECRET_ACCESS_KEY"),
			Region:          os.Getenv("YAO_HOT_R2_REGION"),
			KeyPrefix:       os.Getenv("YAO_HOT_R2_KEY_PREFIX"),
			RetentionDays:   int(envInt64("YAO_HOT_BACKUP_RETENTION_DAYS", 30)),
		},
		Clock: clock.RealClock{},
	})
	if err != nil {
		log.Fatalf("initialize yao-hot: %v", err)
	}
	defer func() {
		if err := application.Close(); err != nil {
			log.Printf("close app: %v", err)
		}
	}()

	srv := &http.Server{
		Addr:              addr,
		Handler:           application.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	tickSeconds := envInt64("YAO_HOT_SCHEDULER_TICK_SECONDS", 60)
	application.StartScheduler(ctx, time.Duration(tickSeconds)*time.Second)

	go func() {
		log.Printf("yao-hot listening on %s (db=%s)", addr, dbPath)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("http shutdown: %v", err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt64(key string, fallback int64) int64 {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

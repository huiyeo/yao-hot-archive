package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/huiyeo/yao-hot/internal/app"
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
		DBPath:        dbPath,
		AdminPassword: adminPassword,
		SessionSecret: os.Getenv("YAO_HOT_SESSION_SECRET"),
		CookieSecure:  os.Getenv("YAO_HOT_COOKIE_SECURE") == "true",
		Clock:         clock.RealClock{},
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

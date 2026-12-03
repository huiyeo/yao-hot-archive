package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// Common store errors returned across public repository boundaries.
var (
	ErrNotFound         = errors.New("record not found")
	ErrConflict         = errors.New("record already exists")
	ErrInvalidOperation = errors.New("invalid operation")
)

// Store manages the single SQLite WAL database for yao-hot.
type Store struct {
	db *sql.DB
}

// Open opens (or creates) a SQLite database at dbPath, enables WAL mode and foreign keys,
// and applies all pending schema migrations using now as the migration timestamp.
func Open(ctx context.Context, dbPath string, now time.Time) (*Store, error) {
	if dbPath == "" {
		return nil, errors.New("dbPath is required")
	}
	if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single-writer discipline per ADR-0004 avoids SQLITE_BUSY under concurrent requests.
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA busy_timeout=5000;",
		"PRAGMA journal_mode=WAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA synchronous=NORMAL;",
	}
	for _, p := range pragmas {
		if _, err := db.ExecContext(ctx, p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	if err := runMigrations(ctx, db, now); err != nil {
		_ = db.Close()
		return nil, err
	}

	st := &Store{db: db}
	if err := st.ensureMaterialsFTSBackfill(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("backfill materials fts: %w", err)
	}
	if err := st.EnsureRSSTokens(ctx, now); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ensure rss tokens: %w", err)
	}
	return st, nil
}

// JournalMode returns the active SQLite journal_mode pragma.
func (s *Store) JournalMode(ctx context.Context) (string, error) {
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&mode); err != nil {
		return "", fmt.Errorf("query journal_mode: %w", err)
	}
	return mode, nil
}

// BackupToFile creates a consistent, compacted online SQLite snapshot at destPath via VACUUM INTO.
func (s *Store) BackupToFile(ctx context.Context, destPath string) error {
	if destPath == "" {
		return errors.New("destPath is required")
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, destPath); err != nil {
		return fmt.Errorf("sqlite vacuum into %s: %w", destPath, err)
	}
	return nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	return s.db.Close()
}

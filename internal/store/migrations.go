package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
)

type migration struct {
	version int
	name    string
	sql     string
}

var migrations = []migration{
	{
		version: 1,
		name:    "initial_interests_sources_materials",
		sql: `
CREATE TABLE IF NOT EXISTS interests (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	name             TEXT    NOT NULL,
	slug             TEXT    NOT NULL UNIQUE,
	visibility       TEXT    NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'public')),
	selection_mode   TEXT    NOT NULL DEFAULT 'per_item' CHECK (selection_mode IN ('per_item', 'heat_driven')),
	selection_prompt TEXT    NOT NULL DEFAULT '',
	threshold_tier1  INTEGER NOT NULL DEFAULT 60,
	threshold_tier2  INTEGER NOT NULL DEFAULT 65,
	threshold_tier3  INTEGER NOT NULL DEFAULT 76,
	enabled          INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
	created_at       TEXT    NOT NULL,
	updated_at       TEXT    NOT NULL
);

CREATE TABLE IF NOT EXISTS sources (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	name       TEXT    NOT NULL,
	kind       TEXT    NOT NULL DEFAULT 'rss',
	url        TEXT    NOT NULL,
	tier       INTEGER NOT NULL DEFAULT 3 CHECK (tier IN (1, 2, 3)),
	enabled    INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
	created_at TEXT    NOT NULL,
	updated_at TEXT    NOT NULL
);

CREATE TABLE IF NOT EXISTS source_interests (
	source_id   INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
	interest_id INTEGER NOT NULL REFERENCES interests(id) ON DELETE CASCADE,
	PRIMARY KEY (source_id, interest_id)
);

CREATE INDEX IF NOT EXISTS idx_source_interests_interest ON source_interests(interest_id);

CREATE TABLE IF NOT EXISTS materials (
	id                  INTEGER PRIMARY KEY AUTOINCREMENT,
	source_id           INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
	title               TEXT    NOT NULL,
	url                 TEXT    NOT NULL DEFAULT '',
	canonical_url       TEXT    UNIQUE,
	content_fingerprint TEXT    NOT NULL UNIQUE,
	body                TEXT    NOT NULL DEFAULT '',
	published_at        TEXT    NOT NULL,
	collected_at        TEXT    NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_materials_source_collected ON materials(source_id, collected_at DESC);
CREATE INDEX IF NOT EXISTS idx_materials_published ON materials(published_at DESC, id DESC);
`,
	},
	{
		version: 2,
		name:    "source_ingest_config_schedule_and_status",
		sql: `
ALTER TABLE sources ADD COLUMN fetch_interval_minutes INTEGER NOT NULL DEFAULT 60;
ALTER TABLE sources ADD COLUMN daily_limit INTEGER NOT NULL DEFAULT 50;
ALTER TABLE sources ADD COLUMN config_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE sources ADD COLUMN push_token TEXT NOT NULL DEFAULT '';
ALTER TABLE sources ADD COLUMN last_collected_at TEXT NOT NULL DEFAULT '';
ALTER TABLE sources ADD COLUMN last_inserted_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sources ADD COLUMN last_error TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_sources_kind_enabled ON sources(kind, enabled);
CREATE UNIQUE INDEX IF NOT EXISTS idx_sources_push_token_unique ON sources(push_token) WHERE push_token != '';
`,
	},
}

func runMigrations(ctx context.Context, db *sql.DB, now time.Time) error {
	if _, err := db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	name       TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	appliedAt := now.In(clock.ShanghaiLocation).Format(time.RFC3339Nano)
	for _, m := range migrations {
		var exists int
		err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, m.version).Scan(&exists)
		if err != nil {
			return fmt.Errorf("check migration %d: %w", m.version, err)
		}
		if exists > 0 {
			continue
		}

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %d (%s): %w", m.version, m.name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`, m.version, m.name, appliedAt); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", m.version, err)
		}
	}
	return nil
}

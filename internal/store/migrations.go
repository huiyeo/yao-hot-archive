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
	{
		version: 3,
		name:    "model_gateway_budget_prescreen_and_selections",
		sql: `
CREATE TABLE IF NOT EXISTS model_configs (
	step                TEXT PRIMARY KEY CHECK (step IN ('prescreen', 'score', 'write')),
	base_url            TEXT NOT NULL DEFAULT '',
	model               TEXT NOT NULL DEFAULT '',
	api_key             TEXT NOT NULL DEFAULT '',
	input_price_per_1m  REAL NOT NULL DEFAULT 0,
	output_price_per_1m REAL NOT NULL DEFAULT 0,
	enabled             INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
	updated_at          TEXT NOT NULL DEFAULT ''
);

INSERT OR IGNORE INTO model_configs (step, base_url, model, api_key, input_price_per_1m, output_price_per_1m, enabled, updated_at)
VALUES
	('prescreen', '', '', '', 0, 0, 1, ''),
	('score', '', '', '', 0, 0, 1, ''),
	('write', '', '', '', 0, 0, 1, '');

CREATE TABLE IF NOT EXISTS budget_settings (
	id                INTEGER PRIMARY KEY CHECK (id = 1),
	monthly_limit_usd REAL NOT NULL DEFAULT 20.0,
	tripped_month     TEXT NOT NULL DEFAULT '',
	tripped_at        TEXT NOT NULL DEFAULT '',
	updated_at        TEXT NOT NULL DEFAULT ''
);

INSERT OR IGNORE INTO budget_settings (id, monthly_limit_usd, tripped_month, tripped_at, updated_at)
VALUES (1, 20.0, '', '', '');

CREATE TABLE IF NOT EXISTS model_usage_logs (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	material_id   INTEGER REFERENCES materials(id) ON DELETE CASCADE,
	interest_id   INTEGER REFERENCES interests(id) ON DELETE SET NULL,
	step          TEXT    NOT NULL CHECK (step IN ('prescreen', 'score', 'write')),
	attempt       INTEGER NOT NULL DEFAULT 1,
	model         TEXT    NOT NULL DEFAULT '',
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd      REAL    NOT NULL DEFAULT 0,
	month         TEXT    NOT NULL,
	created_at    TEXT    NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_model_usage_month_step ON model_usage_logs(month, step);
CREATE INDEX IF NOT EXISTS idx_model_usage_material ON model_usage_logs(material_id, id ASC);

CREATE TABLE IF NOT EXISTS material_prescreens (
	material_id INTEGER NOT NULL REFERENCES materials(id) ON DELETE CASCADE,
	interest_id INTEGER NOT NULL REFERENCES interests(id) ON DELETE CASCADE,
	verdict     TEXT    NOT NULL CHECK (verdict IN ('PASS', 'BLOCK', 'UNKNOWN')),
	reason      TEXT    NOT NULL DEFAULT '',
	created_at  TEXT    NOT NULL,
	PRIMARY KEY (material_id, interest_id)
);

CREATE INDEX IF NOT EXISTS idx_material_prescreens_interest ON material_prescreens(interest_id, verdict);

CREATE TABLE IF NOT EXISTS material_selections (
	id                INTEGER PRIMARY KEY AUTOINCREMENT,
	material_id       INTEGER NOT NULL REFERENCES materials(id) ON DELETE CASCADE,
	interest_id       INTEGER NOT NULL REFERENCES interests(id) ON DELETE CASCADE,
	score1            INTEGER,
	score1_reason     TEXT    NOT NULL DEFAULT '',
	score2            INTEGER,
	score2_reason     TEXT    NOT NULL DEFAULT '',
	average_score     REAL    NOT NULL DEFAULT 0,
	threshold_applied INTEGER NOT NULL DEFAULT 0,
	selected          INTEGER NOT NULL DEFAULT 0 CHECK (selected IN (0, 1)),
	zh_title          TEXT    NOT NULL DEFAULT '',
	zh_summary        TEXT    NOT NULL DEFAULT '',
	selection_reason  TEXT    NOT NULL DEFAULT '',
	last_error        TEXT    NOT NULL DEFAULT '',
	status            TEXT    NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'scored', 'rejected', 'selected', 'failed')),
	created_at        TEXT    NOT NULL,
	updated_at        TEXT    NOT NULL,
	UNIQUE (material_id, interest_id)
);

CREATE INDEX IF NOT EXISTS idx_material_selections_interest_selected
	ON material_selections(interest_id, selected, updated_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_material_selections_material
	ON material_selections(material_id);
`,
	},
	{
		version: 4,
		name:    "embeddings_global_events_and_heat_snapshots",
		sql: `
CREATE TABLE model_configs_v4 (
	step                TEXT PRIMARY KEY CHECK (step IN ('prescreen', 'score', 'write', 'embedding', 'event_group', 'event_review')),
	base_url            TEXT NOT NULL DEFAULT '',
	model               TEXT NOT NULL DEFAULT '',
	api_key             TEXT NOT NULL DEFAULT '',
	input_price_per_1m  REAL NOT NULL DEFAULT 0,
	output_price_per_1m REAL NOT NULL DEFAULT 0,
	enabled             INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
	updated_at          TEXT NOT NULL DEFAULT ''
);
INSERT INTO model_configs_v4 (step, base_url, model, api_key, input_price_per_1m, output_price_per_1m, enabled, updated_at)
SELECT step, base_url, model, api_key, input_price_per_1m, output_price_per_1m, enabled, updated_at
FROM model_configs;
DROP TABLE model_configs;
ALTER TABLE model_configs_v4 RENAME TO model_configs;

INSERT OR IGNORE INTO model_configs (step, base_url, model, api_key, input_price_per_1m, output_price_per_1m, enabled, updated_at)
VALUES
	('embedding', 'https://api.siliconflow.cn/v1', 'BAAI/bge-m3', '', 0, 0, 0, ''),
	('event_group', '', '', '', 0, 0, 1, ''),
	('event_review', '', '', '', 0, 0, 1, '');

CREATE TABLE model_usage_logs_v4 (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	material_id   INTEGER REFERENCES materials(id) ON DELETE CASCADE,
	interest_id   INTEGER REFERENCES interests(id) ON DELETE SET NULL,
	step          TEXT    NOT NULL CHECK (step IN ('prescreen', 'score', 'write', 'embedding', 'event_group', 'event_review')),
	attempt       INTEGER NOT NULL DEFAULT 1,
	model         TEXT    NOT NULL DEFAULT '',
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd      REAL    NOT NULL DEFAULT 0,
	month         TEXT    NOT NULL,
	created_at    TEXT    NOT NULL
);
INSERT INTO model_usage_logs_v4 (id, material_id, interest_id, step, attempt, model, input_tokens, output_tokens, cost_usd, month, created_at)
SELECT id, material_id, interest_id, step, attempt, model, input_tokens, output_tokens, cost_usd, month, created_at
FROM model_usage_logs;
DROP TABLE model_usage_logs;
ALTER TABLE model_usage_logs_v4 RENAME TO model_usage_logs;
CREATE INDEX IF NOT EXISTS idx_model_usage_month_step ON model_usage_logs(month, step);
CREATE INDEX IF NOT EXISTS idx_model_usage_material ON model_usage_logs(material_id, id ASC);

CREATE TABLE material_selections_v4 (
	id                INTEGER PRIMARY KEY AUTOINCREMENT,
	material_id       INTEGER NOT NULL REFERENCES materials(id) ON DELETE CASCADE,
	interest_id       INTEGER NOT NULL REFERENCES interests(id) ON DELETE CASCADE,
	score1            INTEGER,
	score1_reason     TEXT    NOT NULL DEFAULT '',
	score2            INTEGER,
	score2_reason     TEXT    NOT NULL DEFAULT '',
	average_score     REAL    NOT NULL DEFAULT 0,
	threshold_applied INTEGER NOT NULL DEFAULT 0,
	selected          INTEGER NOT NULL DEFAULT 0 CHECK (selected IN (0, 1)),
	zh_title          TEXT    NOT NULL DEFAULT '',
	zh_summary        TEXT    NOT NULL DEFAULT '',
	selection_reason  TEXT    NOT NULL DEFAULT '',
	last_error        TEXT    NOT NULL DEFAULT '',
	status            TEXT    NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'scored', 'rejected', 'selected', 'deduped', 'failed')),
	created_at        TEXT    NOT NULL,
	updated_at        TEXT    NOT NULL,
	UNIQUE (material_id, interest_id)
);
INSERT INTO material_selections_v4 (
	id, material_id, interest_id, score1, score1_reason, score2, score2_reason,
	average_score, threshold_applied, selected, zh_title, zh_summary, selection_reason,
	last_error, status, created_at, updated_at
)
SELECT
	id, material_id, interest_id, score1, score1_reason, score2, score2_reason,
	average_score, threshold_applied, selected, zh_title, zh_summary, selection_reason,
	last_error, status, created_at, updated_at
FROM material_selections;
DROP TABLE material_selections;
ALTER TABLE material_selections_v4 RENAME TO material_selections;
CREATE INDEX IF NOT EXISTS idx_material_selections_interest_selected
	ON material_selections(interest_id, selected, updated_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_material_selections_material
	ON material_selections(material_id);

CREATE TABLE IF NOT EXISTS material_embeddings (
	material_id INTEGER PRIMARY KEY REFERENCES materials(id) ON DELETE CASCADE,
	model       TEXT    NOT NULL DEFAULT '',
	dims        INTEGER NOT NULL DEFAULT 0,
	vector      BLOB    NOT NULL,
	updated_at  TEXT    NOT NULL
);

CREATE TABLE IF NOT EXISTS events (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	title            TEXT    NOT NULL,
	summary          TEXT    NOT NULL DEFAULT '',
	seed_material_id INTEGER REFERENCES materials(id) ON DELETE SET NULL,
	embedding_model  TEXT    NOT NULL DEFAULT '',
	embedding_dims   INTEGER NOT NULL DEFAULT 0,
	embedding_vector BLOB,
	embedding_count  INTEGER NOT NULL DEFAULT 0,
	heat             REAL    NOT NULL DEFAULT 0,
	unique_sources   INTEGER NOT NULL DEFAULT 0,
	first_seen_at    TEXT    NOT NULL,
	last_activity_at TEXT    NOT NULL,
	created_at       TEXT    NOT NULL,
	updated_at       TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_events_last_activity ON events(last_activity_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_events_heat ON events(heat DESC, last_activity_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS event_materials (
	material_id  INTEGER PRIMARY KEY REFERENCES materials(id) ON DELETE CASCADE,
	event_id     INTEGER REFERENCES events(id) ON DELETE CASCADE,
	relation     TEXT    NOT NULL CHECK (relation IN ('INITIAL', 'SAME_OCCURRENCE', 'SAME_STORY', 'ROUNDUP')),
	recall_mode  TEXT    NOT NULL DEFAULT 'none' CHECK (recall_mode IN ('vector', 'lexical', 'none')),
	reviewed     INTEGER NOT NULL DEFAULT 0 CHECK (reviewed IN (0, 1)),
	reason       TEXT    NOT NULL DEFAULT '',
	occurred_at  TEXT    NOT NULL,
	created_at   TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_event_materials_event_time
	ON event_materials(event_id, occurred_at DESC, material_id DESC);

CREATE TABLE IF NOT EXISTS event_heat_snapshots (
	id                  INTEGER PRIMARY KEY AUTOINCREMENT,
	event_id            INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
	heat                REAL    NOT NULL,
	unique_source_count INTEGER NOT NULL DEFAULT 0,
	recorded_at         TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_event_heat_snapshots_event_time
	ON event_heat_snapshots(event_id, recorded_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_event_heat_snapshots_time
	ON event_heat_snapshots(recorded_at DESC);
`,
	},
	{
		version: 5,
		name:    "heat_driven_selection_and_cross_domain",
		sql: `
ALTER TABLE interests ADD COLUMN heat_min_sources INTEGER NOT NULL DEFAULT 3;

ALTER TABLE events ADD COLUMN qualified_hot INTEGER NOT NULL DEFAULT 0 CHECK (qualified_hot IN (0, 1));
ALTER TABLE events ADD COLUMN qualified_hot_at TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_events_qualified_hot ON events(qualified_hot, last_activity_at DESC);

CREATE TABLE IF NOT EXISTS event_heat_qualifications (
	event_id                   INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
	interest_id                INTEGER NOT NULL REFERENCES interests(id) ON DELETE CASCADE,
	representative_material_id INTEGER NOT NULL REFERENCES materials(id) ON DELETE CASCADE,
	unique_source_count        INTEGER NOT NULL DEFAULT 0,
	qualified_at               TEXT    NOT NULL,
	cross_domain_checked       INTEGER NOT NULL DEFAULT 0 CHECK (cross_domain_checked IN (0, 1)),
	cross_domain_checked_at    TEXT    NOT NULL DEFAULT '',
	updated_at                 TEXT    NOT NULL,
	PRIMARY KEY (event_id, interest_id)
);
CREATE INDEX IF NOT EXISTS idx_event_heat_qual_interest
	ON event_heat_qualifications(interest_id, qualified_at DESC);

CREATE TABLE IF NOT EXISTS event_cross_domain_checks (
	event_id           INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
	target_interest_id INTEGER NOT NULL REFERENCES interests(id) ON DELETE CASCADE,
	source_material_id INTEGER REFERENCES materials(id) ON DELETE SET NULL,
	verdict            TEXT    NOT NULL CHECK (verdict IN ('PASS', 'BLOCK', 'UNKNOWN', 'SKIPPED')),
	checked_at         TEXT    NOT NULL,
	PRIMARY KEY (event_id, target_interest_id)
);
`,
	},
	{
		version: 6,
		name:    "manual_corrections_and_locks",
		sql: `
ALTER TABLE material_selections ADD COLUMN manual_locked INTEGER NOT NULL DEFAULT 0 CHECK (manual_locked IN (0, 1));
ALTER TABLE material_selections ADD COLUMN manual_decision TEXT NOT NULL DEFAULT '' CHECK (manual_decision IN ('', 'score', 'force_select', 'force_exclude'));
ALTER TABLE material_selections ADD COLUMN manual_score REAL;
ALTER TABLE material_selections ADD COLUMN manual_note TEXT NOT NULL DEFAULT '';
ALTER TABLE material_selections ADD COLUMN manual_updated_at TEXT NOT NULL DEFAULT '';

ALTER TABLE event_materials ADD COLUMN manual_locked INTEGER NOT NULL DEFAULT 0 CHECK (manual_locked IN (0, 1));
ALTER TABLE event_materials ADD COLUMN manual_note TEXT NOT NULL DEFAULT '';
ALTER TABLE event_materials ADD COLUMN manual_updated_at TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS manual_correction_logs (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	target_type TEXT    NOT NULL CHECK (target_type IN ('selection', 'event_grouping')),
	action      TEXT    NOT NULL,
	material_id INTEGER REFERENCES materials(id) ON DELETE CASCADE,
	interest_id INTEGER REFERENCES interests(id) ON DELETE SET NULL,
	event_id    INTEGER REFERENCES events(id) ON DELETE SET NULL,
	detail      TEXT    NOT NULL DEFAULT '',
	note        TEXT    NOT NULL DEFAULT '',
	created_at  TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_manual_correction_logs_material
	ON manual_correction_logs(material_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_manual_correction_logs_event
	ON manual_correction_logs(event_id, id DESC);
`,
	},
	{
		version: 7,
		name:    "daily_digests",
		sql: `
CREATE TABLE IF NOT EXISTS daily_digests (
	digest_date  TEXT PRIMARY KEY,
	period_start TEXT NOT NULL,
	period_end   TEXT NOT NULL,
	trigger_mode TEXT NOT NULL DEFAULT 'scheduled' CHECK (trigger_mode IN ('scheduled', 'manual')),
	generated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS daily_digest_items (
	id                    INTEGER PRIMARY KEY AUTOINCREMENT,
	digest_date           TEXT    NOT NULL REFERENCES daily_digests(digest_date) ON DELETE CASCADE,
	scope                 TEXT    NOT NULL CHECK (scope IN ('owner', 'public')),
	interest_id           INTEGER NOT NULL REFERENCES interests(id) ON DELETE CASCADE,
	event_id              INTEGER REFERENCES events(id) ON DELETE SET NULL,
	material_id           INTEGER NOT NULL REFERENCES materials(id) ON DELETE CASCADE,
	selection_id          INTEGER REFERENCES material_selections(id) ON DELETE SET NULL,
	score                 REAL    NOT NULL DEFAULT 0,
	zh_title              TEXT    NOT NULL DEFAULT '',
	zh_summary            TEXT    NOT NULL DEFAULT '',
	selection_reason      TEXT    NOT NULL DEFAULT '',
	is_follow_up          INTEGER NOT NULL DEFAULT 0 CHECK (is_follow_up IN (0, 1)),
	follow_up_material_id INTEGER REFERENCES materials(id) ON DELETE SET NULL,
	follow_up_title       TEXT    NOT NULL DEFAULT '',
	rank_in_interest      INTEGER NOT NULL DEFAULT 1,
	created_at            TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_daily_digest_items_lookup
	ON daily_digest_items(digest_date, scope, interest_id, rank_in_interest);
CREATE INDEX IF NOT EXISTS idx_daily_digest_items_event
	ON daily_digest_items(scope, event_id, digest_date);
`,
	},
	{
		version: 8,
		name:    "translate_model_step_and_material_translations",
		sql: `
CREATE TABLE model_configs_v8 (
	step                TEXT PRIMARY KEY CHECK (step IN ('prescreen', 'score', 'write', 'embedding', 'event_group', 'event_review', 'translate')),
	base_url            TEXT NOT NULL DEFAULT '',
	model               TEXT NOT NULL DEFAULT '',
	api_key             TEXT NOT NULL DEFAULT '',
	input_price_per_1m  REAL NOT NULL DEFAULT 0,
	output_price_per_1m REAL NOT NULL DEFAULT 0,
	enabled             INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
	updated_at          TEXT NOT NULL DEFAULT ''
);
INSERT INTO model_configs_v8 (step, base_url, model, api_key, input_price_per_1m, output_price_per_1m, enabled, updated_at)
SELECT step, base_url, model, api_key, input_price_per_1m, output_price_per_1m, enabled, updated_at
FROM model_configs;
DROP TABLE model_configs;
ALTER TABLE model_configs_v8 RENAME TO model_configs;

INSERT OR IGNORE INTO model_configs (step, base_url, model, api_key, input_price_per_1m, output_price_per_1m, enabled, updated_at)
VALUES ('translate', '', '', '', 0, 0, 1, '');

CREATE TABLE model_usage_logs_v8 (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	material_id   INTEGER REFERENCES materials(id) ON DELETE CASCADE,
	interest_id   INTEGER REFERENCES interests(id) ON DELETE SET NULL,
	step          TEXT    NOT NULL CHECK (step IN ('prescreen', 'score', 'write', 'embedding', 'event_group', 'event_review', 'translate')),
	attempt       INTEGER NOT NULL DEFAULT 1,
	model         TEXT    NOT NULL DEFAULT '',
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd      REAL    NOT NULL DEFAULT 0,
	month         TEXT    NOT NULL,
	created_at    TEXT    NOT NULL
);
INSERT INTO model_usage_logs_v8 (id, material_id, interest_id, step, attempt, model, input_tokens, output_tokens, cost_usd, month, created_at)
SELECT id, material_id, interest_id, step, attempt, model, input_tokens, output_tokens, cost_usd, month, created_at
FROM model_usage_logs;
DROP TABLE model_usage_logs;
ALTER TABLE model_usage_logs_v8 RENAME TO model_usage_logs;
CREATE INDEX IF NOT EXISTS idx_model_usage_month_step ON model_usage_logs(month, step);
CREATE INDEX IF NOT EXISTS idx_model_usage_material ON model_usage_logs(material_id, id ASC);

CREATE TABLE IF NOT EXISTS material_translations (
	material_id     INTEGER PRIMARY KEY REFERENCES materials(id) ON DELETE CASCADE,
	translated_body TEXT    NOT NULL,
	model           TEXT    NOT NULL DEFAULT '',
	created_at      TEXT    NOT NULL,
	updated_at      TEXT    NOT NULL
);
`,
	},
	{
		version: 9,
		name:    "materials_fts5_search_index",
		sql: `
CREATE VIRTUAL TABLE IF NOT EXISTS materials_fts USING fts5(
	material_id UNINDEXED,
	title,
	body,
	public_zh_title,
	public_zh_summary,
	private_zh_title,
	private_zh_summary,
	tokenize = 'unicode61'
);
`,
	},
	{
		version: 10,
		name:    "material_lifecycle_and_job_run_logs",
		sql: `
ALTER TABLE materials ADD COLUMN expired_at TEXT NOT NULL DEFAULT '';
ALTER TABLE materials ADD COLUMN body_cleaned_at TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_materials_expired ON materials(expired_at, collected_at);
CREATE INDEX IF NOT EXISTS idx_materials_body_cleaned ON materials(body_cleaned_at, collected_at);

CREATE TABLE IF NOT EXISTS job_run_logs (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	job_type        TEXT    NOT NULL CHECK (job_type IN ('ingest', 'pipeline', 'digest', 'expiry', 'body_cleanup', 'r2_backup')),
	trigger_mode    TEXT    NOT NULL DEFAULT 'scheduled' CHECK (trigger_mode IN ('scheduled', 'manual')),
	status          TEXT    NOT NULL CHECK (status IN ('success', 'failed', 'skipped')),
	started_at      TEXT    NOT NULL,
	finished_at     TEXT    NOT NULL,
	duration_ms     INTEGER NOT NULL DEFAULT 0,
	processed_count INTEGER NOT NULL DEFAULT 0,
	detail          TEXT    NOT NULL DEFAULT '',
	error_summary   TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_job_run_logs_type_id ON job_run_logs(job_type, id DESC);
CREATE INDEX IF NOT EXISTS idx_job_run_logs_id ON job_run_logs(id DESC);
`,
	},
	{
		version: 11,
		name:    "rss_tokens",
		sql: `
ALTER TABLE interests ADD COLUMN rss_token TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS rss_settings (
	id                 INTEGER PRIMARY KEY CHECK (id = 1),
	owner_digest_token TEXT NOT NULL,
	updated_at         TEXT NOT NULL
);
`,
	},
	{
		version: 12,
		name:    "bootstrap_state",
		sql: `
CREATE TABLE IF NOT EXISTS bootstrap_state (
	key        TEXT PRIMARY KEY,
	applied_at TEXT NOT NULL
);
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

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("记录不存在")

type DB struct {
	sql *sql.DB
}

func Open(path string) (*DB, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("数据库路径不能为空")
	}
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		dir := filepath.Dir(path)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("创建数据库父目录失败: %w", err)
			}
		}
	}

	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开 SQLite 失败: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	db := &DB{sql: sqlDB}
	if err := db.configure(context.Background()); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := db.Migrate(context.Background()); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return db, nil
}

func (d *DB) configure(ctx context.Context) error {
	if err := d.sql.PingContext(ctx); err != nil {
		return fmt.Errorf("连接 SQLite 失败: %w", err)
	}
	for _, pragma := range []string{
		"PRAGMA busy_timeout = 5000",
		"PRAGMA foreign_keys = ON",
	} {
		if _, err := d.sql.ExecContext(ctx, pragma); err != nil {
			return fmt.Errorf("执行 %s 失败: %w", pragma, err)
		}
	}
	var mode string
	if err := d.sql.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return fmt.Errorf("启用 WAL 失败: %w", err)
	}
	return nil
}

func (d *DB) Migrate(ctx context.Context) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS tracks (
			song_id TEXT PRIMARY KEY,
			original_id INTEGER NOT NULL DEFAULT 0,
			title TEXT NOT NULL DEFAULT '',
			artists_json TEXT NOT NULL DEFAULT '[]',
			album TEXT NOT NULL DEFAULT '',
			duration_ms INTEGER NOT NULL DEFAULT 0,
			is_cloud INTEGER NOT NULL DEFAULT 0,
			play_flag INTEGER NOT NULL DEFAULT 1,
			visible INTEGER NOT NULL DEFAULT 1,
			vip_flag INTEGER NOT NULL DEFAULT 0,
			liked INTEGER NOT NULL DEFAULT 0,
			source_position INTEGER,
			first_seen_at TEXT NOT NULL,
			last_seen_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_tracks_source_position ON tracks(source_position)`,
		`CREATE INDEX IF NOT EXISTS idx_tracks_cloud ON tracks(is_cloud)`,
		`CREATE TABLE IF NOT EXISTS track_evidence (
			song_id TEXT PRIMARY KEY REFERENCES tracks(song_id) ON DELETE CASCADE,
			lyric_text TEXT NOT NULL DEFAULT '',
			trans_lyric TEXT NOT NULL DEFAULT '',
			pure_music INTEGER NOT NULL DEFAULT 0,
			no_lyric INTEGER NOT NULL DEFAULT 0,
			hot_comments_json TEXT NOT NULL DEFAULT '[]',
			evidence_level TEXT NOT NULL DEFAULT 'metadata_only',
			fetched_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS track_profiles (
			song_id TEXT PRIMARY KEY REFERENCES tracks(song_id) ON DELETE CASCADE,
			energy INTEGER NOT NULL DEFAULT 0,
			valence INTEGER NOT NULL DEFAULT 0,
			tempo TEXT NOT NULL DEFAULT '',
			language TEXT NOT NULL DEFAULT '',
			era TEXT NOT NULL DEFAULT '',
			genres_json TEXT NOT NULL DEFAULT '[]',
			moods_json TEXT NOT NULL DEFAULT '[]',
			scenes_json TEXT NOT NULL DEFAULT '[]',
			roles_json TEXT NOT NULL DEFAULT '[]',
			summary TEXT NOT NULL DEFAULT '',
			confidence REAL NOT NULL DEFAULT 0,
			model TEXT NOT NULL DEFAULT '',
			prompt_version TEXT NOT NULL DEFAULT '',
			manual_override INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS track_stats (
			song_id TEXT PRIMARY KEY REFERENCES tracks(song_id) ON DELETE CASCADE,
			rank_all_play_count INTEGER NOT NULL DEFAULT 0,
			rank_all_score INTEGER NOT NULL DEFAULT 0,
			rank_week_play_count INTEGER NOT NULL DEFAULT 0,
			rank_week_score INTEGER NOT NULL DEFAULT 0,
			recent_history_rank INTEGER NOT NULL DEFAULT 0,
			last_served_at TEXT NOT NULL DEFAULT '',
			served_count INTEGER NOT NULL DEFAULT 0,
			cooldown_until TEXT NOT NULL DEFAULT '',
			manual_block INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS setlists (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			source TEXT NOT NULL DEFAULT '',
			target_playlist_id TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			prompt_version TEXT NOT NULL DEFAULT '',
			criteria_json TEXT NOT NULL DEFAULT '{}',
			status TEXT NOT NULL DEFAULT 'draft',
			created_at TEXT NOT NULL,
			applied_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS setlist_items (
			setlist_id INTEGER NOT NULL REFERENCES setlists(id) ON DELETE CASCADE,
			song_id TEXT NOT NULL REFERENCES tracks(song_id) ON DELETE CASCADE,
			position INTEGER NOT NULL,
			act TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT '',
			narration TEXT NOT NULL DEFAULT '',
			score REAL NOT NULL DEFAULT 0,
			role TEXT NOT NULL DEFAULT '',
			is_rediscovery INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (setlist_id, song_id),
			UNIQUE (setlist_id, position)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_setlist_items_position ON setlist_items(setlist_id, position)`,
		`CREATE TABLE IF NOT EXISTS apply_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			setlist_id INTEGER REFERENCES setlists(id) ON DELETE SET NULL,
			target_playlist_id TEXT NOT NULL DEFAULT '',
			operation TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT '',
			added_count INTEGER NOT NULL DEFAULT 0,
			removed_count INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '',
			started_at TEXT NOT NULL,
			finished_at TEXT NOT NULL DEFAULT '',
			details_json TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE IF NOT EXISTS sync_meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`PRAGMA user_version = 1`,
	}
	for _, statement := range statements {
		if _, err := d.sql.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("执行数据库迁移失败: %w", err)
		}
	}
	// 波次 1 建好的数据库没有 title/act/narration/is_rediscovery 列。
	// 这里按列名幂等补齐，保证老库可以直接升级。
	columns := []struct {
		table   string
		column  string
		ddlType string
	}{
		{"setlists", "title", "TEXT NOT NULL DEFAULT ''"},
		{"setlist_items", "act", "TEXT NOT NULL DEFAULT ''"},
		{"setlist_items", "narration", "TEXT NOT NULL DEFAULT ''"},
		{"setlist_items", "is_rediscovery", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, item := range columns {
		if err := d.ensureColumn(ctx, item.table, item.column, item.ddlType); err != nil {
			return err
		}
	}
	if _, err := d.sql.ExecContext(ctx, `UPDATE setlists SET title = name WHERE TRIM(title) = ''`); err != nil {
		return fmt.Errorf("回填 setlist title 失败: %w", err)
	}
	return nil
}

func (d *DB) ensureColumn(ctx context.Context, table, column, ddlType string) error {
	rows, err := d.sql.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return fmt.Errorf("读取表 %s 结构失败: %w", table, err)
	}
	found := false
	for rows.Next() {
		var (
			cid        int
			name       string
			columnType string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultVal, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if found {
		return nil
	}
	if _, err := d.sql.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+column+` `+ddlType); err != nil {
		return fmt.Errorf("为表 %s 补充列 %s 失败: %w", table, column, err)
	}
	return nil
}

func (d *DB) Close() error {
	if d == nil || d.sql == nil {
		return nil
	}
	return d.sql.Close()
}

func (d *DB) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func nowText() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func intBool(value int) bool {
	return value != 0
}

type Overview struct {
	Tracks         int `json:"tracks"`
	SourceTracks   int `json:"source_tracks"`
	PlayableSource int `json:"playable_source"`
	CloudTracks    int `json:"cloud_tracks"`
	Evidence       int `json:"evidence"`
	Profiles       int `json:"profiles"`
	Stats          int `json:"stats"`
	Setlists       int `json:"setlists"`
	ApplyRuns      int `json:"apply_runs"`
}

func (d *DB) Overview(ctx context.Context) (Overview, error) {
	var out Overview
	queries := []struct {
		query string
		dest  *int
	}{
		{`SELECT COUNT(*) FROM tracks`, &out.Tracks},
		{`SELECT COUNT(*) FROM tracks WHERE source_position IS NOT NULL`, &out.SourceTracks},
		{`SELECT COUNT(*) FROM tracks WHERE source_position IS NOT NULL AND play_flag = 1 AND visible = 1`, &out.PlayableSource},
		{`SELECT COUNT(*) FROM tracks WHERE is_cloud = 1`, &out.CloudTracks},
		{`SELECT COUNT(*) FROM track_evidence`, &out.Evidence},
		{`SELECT COUNT(*) FROM track_profiles`, &out.Profiles},
		{`SELECT COUNT(*) FROM track_stats`, &out.Stats},
		{`SELECT COUNT(*) FROM setlists`, &out.Setlists},
		{`SELECT COUNT(*) FROM apply_runs`, &out.ApplyRuns},
	}
	for _, item := range queries {
		if err := d.sql.QueryRowContext(ctx, item.query).Scan(item.dest); err != nil {
			return Overview{}, fmt.Errorf("统计数据库失败: %w", err)
		}
	}
	return out, nil
}

func (d *DB) SetSyncMeta(ctx context.Context, key, value string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("sync_meta key 不能为空")
	}
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO sync_meta(key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, key, value, nowText())
	return err
}

func (d *DB) SetSyncMetaJSON(ctx context.Context, key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("序列化 sync_meta %s 失败: %w", key, err)
	}
	return d.SetSyncMeta(ctx, key, string(data))
}

func (d *DB) GetSyncMeta(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := d.sql.QueryRowContext(ctx, `SELECT value FROM sync_meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

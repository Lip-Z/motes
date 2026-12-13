package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type SetlistItem struct {
	SongID        string  `json:"song_id"`
	Position      int     `json:"position"`
	Act           string  `json:"act"`
	Reason        string  `json:"reason"`
	Narration     string  `json:"narration"`
	Score         float64 `json:"score"`
	Role          string  `json:"role"`
	IsRediscovery bool    `json:"is_rediscovery"`
}

type Setlist struct {
	ID               int64         `json:"id"`
	Name             string        `json:"name"`
	Title            string        `json:"title"`
	Description      string        `json:"description"`
	Source           string        `json:"source"`
	TargetPlaylistID string        `json:"target_playlist_id"`
	Model            string        `json:"model"`
	PromptVersion    string        `json:"prompt_version"`
	CriteriaJSON     string        `json:"criteria_json"`
	Status           string        `json:"status"`
	CreatedAt        string        `json:"created_at"`
	AppliedAt        string        `json:"applied_at"`
	Items            []SetlistItem `json:"items"`
}

func (s *Setlist) DisplayTitle() string {
	if s == nil {
		return ""
	}
	if strings.TrimSpace(s.Title) != "" {
		return strings.TrimSpace(s.Title)
	}
	return strings.TrimSpace(s.Name)
}

type CreateSetlistInput struct {
	Name             string
	Title            string
	Description      string
	Source           string
	TargetPlaylistID string
	Model            string
	PromptVersion    string
	CriteriaJSON     string
	Status           string
	Items            []SetlistItem
}

func (d *DB) CreateSetlist(ctx context.Context, input CreateSetlistInput) (int64, error) {
	name := strings.TrimSpace(input.Name)
	title := strings.TrimSpace(input.Title)
	if name == "" {
		name = title
	}
	if title == "" {
		title = name
	}
	if name == "" {
		return 0, fmt.Errorf("setlist 名称不能为空")
	}
	status := strings.TrimSpace(input.Status)
	if status == "" {
		status = "draft"
	}
	createdAt := nowText()
	var id int64
	err := d.withTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			INSERT INTO setlists (
				name, title, description, source, target_playlist_id, model,
				prompt_version, criteria_json, status, created_at, applied_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')
		`, name, title, input.Description, input.Source, input.TargetPlaylistID, input.Model,
			input.PromptVersion, defaultJSONObject(input.CriteriaJSON), status, createdAt)
		if err != nil {
			return err
		}
		id, err = result.LastInsertId()
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO setlist_items (
				setlist_id, song_id, position, act, reason, narration, score, role, is_rediscovery
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for index, item := range input.Items {
			position := item.Position
			if position == 0 && index > 0 {
				position = index
			}
			if _, err := stmt.ExecContext(ctx, id, item.SongID, position, item.Act, item.Reason,
				item.Narration, item.Score, item.Role, boolInt(item.IsRediscovery)); err != nil {
				return fmt.Errorf("写入 setlist item %s 失败: %w", item.SongID, err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

func defaultJSONObject(value string) string {
	if strings.TrimSpace(value) == "" {
		return "{}"
	}
	return value
}

func (d *DB) GetSetlist(ctx context.Context, id int64) (*Setlist, error) {
	var setlist Setlist
	err := d.sql.QueryRowContext(ctx, `
		SELECT id, name, title, description, source, target_playlist_id, model,
		       prompt_version, criteria_json, status, created_at, applied_at
		FROM setlists WHERE id = ?
	`, id).Scan(
		&setlist.ID, &setlist.Name, &setlist.Title, &setlist.Description, &setlist.Source, &setlist.TargetPlaylistID, &setlist.Model,
		&setlist.PromptVersion, &setlist.CriteriaJSON, &setlist.Status, &setlist.CreatedAt, &setlist.AppliedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := d.sql.QueryContext(ctx, `
		SELECT song_id, position, act, reason, narration, score, role, is_rediscovery
		FROM setlist_items WHERE setlist_id = ? ORDER BY position, song_id
	`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item SetlistItem
		var isRediscovery int
		if err := rows.Scan(&item.SongID, &item.Position, &item.Act, &item.Reason,
			&item.Narration, &item.Score, &item.Role, &isRediscovery); err != nil {
			return nil, err
		}
		item.IsRediscovery = intBool(isRediscovery)
		setlist.Items = append(setlist.Items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &setlist, nil
}

func (d *DB) CountSetlists(ctx context.Context) (int, error) {
	var count int
	if err := d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM setlists`).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (d *DB) GetLatestSetlist(ctx context.Context) (*Setlist, error) {
	var id int64
	err := d.sql.QueryRowContext(ctx, `SELECT id FROM setlists ORDER BY id DESC LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return d.GetSetlist(ctx, id)
}

func (d *DB) MarkSetlistApplied(ctx context.Context, id int64, appliedAt time.Time) error {
	if appliedAt.IsZero() {
		appliedAt = time.Now()
	}
	result, err := d.sql.ExecContext(ctx, `
		UPDATE setlists SET status = 'applied', applied_at = ? WHERE id = ?
	`, appliedAt.UTC().Format(time.RFC3339Nano), id)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (d *DB) RecordServedTracks(ctx context.Context, songIDs []string, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	return d.recordServedTracks(ctx, songIDs, at)
}

type ApplyRunRecord struct {
	SetlistID        *int64
	TargetPlaylistID string
	Operation        string
	Status           string
	AddedCount       int
	RemovedCount     int
	Error            string
	StartedAt        time.Time
	FinishedAt       time.Time
	DetailsJSON      string
}

func (d *DB) RecordApplyRun(ctx context.Context, record ApplyRunRecord) (int64, error) {
	startedAt := record.StartedAt
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	finishedAt := record.FinishedAt
	if finishedAt.IsZero() {
		finishedAt = startedAt
	}
	result, err := d.sql.ExecContext(ctx, `
		INSERT INTO apply_runs (
			setlist_id, target_playlist_id, operation, status,
			added_count, removed_count, error, started_at, finished_at, details_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, record.SetlistID, record.TargetPlaylistID, record.Operation, record.Status,
		record.AddedCount, record.RemovedCount, record.Error,
		startedAt.UTC().Format(time.RFC3339Nano), finishedAt.UTC().Format(time.RFC3339Nano),
		defaultJSONObject(record.DetailsJSON))
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

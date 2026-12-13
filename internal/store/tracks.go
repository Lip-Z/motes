package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type TrackRecord struct {
	SongID         string
	OriginalID     int64
	Title          string
	ArtistsJSON    string
	Album          string
	DurationMS     int64
	IsCloud        bool
	PlayFlag       bool
	Visible        bool
	VIPFlag        bool
	Liked          bool
	SourcePosition *int
	FirstSeenAt    string
	LastSeenAt     string
}

func (r TrackRecord) Playable() bool {
	return r.PlayFlag && r.Visible
}

func (d *DB) UpsertTracks(ctx context.Context, records []TrackRecord) error {
	if len(records) == 0 {
		return nil
	}
	return d.withTx(ctx, func(tx *sql.Tx) error {
		return upsertTracksTx(ctx, tx, records)
	})
}

func (d *DB) ReplaceSourceTracks(ctx context.Context, records []TrackRecord) error {
	return d.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tracks SET source_position = NULL WHERE source_position IS NOT NULL`); err != nil {
			return err
		}
		return upsertTracksTx(ctx, tx, records)
	})
}

func upsertTracksTx(ctx context.Context, tx *sql.Tx, records []TrackRecord) error {
	stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO tracks (
				song_id, original_id, title, artists_json, album, duration_ms,
				is_cloud, play_flag, visible, vip_flag, liked, source_position,
				first_seen_at, last_seen_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(song_id) DO UPDATE SET
				original_id = excluded.original_id,
				title = excluded.title,
				artists_json = excluded.artists_json,
				album = excluded.album,
				duration_ms = excluded.duration_ms,
				is_cloud = CASE WHEN excluded.is_cloud = 1 THEN 1 ELSE tracks.is_cloud END,
				play_flag = excluded.play_flag,
				visible = excluded.visible,
				vip_flag = excluded.vip_flag,
				liked = excluded.liked,
				source_position = COALESCE(excluded.source_position, tracks.source_position),
				first_seen_at = CASE WHEN tracks.first_seen_at = '' THEN excluded.first_seen_at ELSE tracks.first_seen_at END,
				last_seen_at = excluded.last_seen_at
		`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, record := range records {
		if strings.TrimSpace(record.SongID) == "" {
			continue
		}
		firstSeen := strings.TrimSpace(record.FirstSeenAt)
		if firstSeen == "" {
			firstSeen = nowText()
		}
		lastSeen := strings.TrimSpace(record.LastSeenAt)
		if lastSeen == "" {
			lastSeen = firstSeen
		}
		var sourcePosition any
		if record.SourcePosition != nil {
			sourcePosition = *record.SourcePosition
		}
		if _, err := stmt.ExecContext(ctx,
			record.SongID,
			record.OriginalID,
			record.Title,
			defaultJSON(record.ArtistsJSON),
			record.Album,
			record.DurationMS,
			boolInt(record.IsCloud),
			boolInt(record.PlayFlag),
			boolInt(record.Visible),
			boolInt(record.VIPFlag),
			boolInt(record.Liked),
			sourcePosition,
			firstSeen,
			lastSeen,
		); err != nil {
			return fmt.Errorf("写入曲目 %s 失败: %w", record.SongID, err)
		}
	}
	return nil
}

func defaultJSON(value string) string {
	if strings.TrimSpace(value) == "" {
		return "[]"
	}
	return value
}

func (d *DB) GetTrack(ctx context.Context, songID string) (*TrackRecord, error) {
	var (
		record         TrackRecord
		isCloud        int
		playFlag       int
		visible        int
		vipFlag        int
		liked          int
		sourcePosition sql.NullInt64
	)
	err := d.sql.QueryRowContext(ctx, `
		SELECT song_id, original_id, title, artists_json, album, duration_ms,
		       is_cloud, play_flag, visible, vip_flag, liked, source_position,
		       first_seen_at, last_seen_at
		FROM tracks WHERE song_id = ?
	`, songID).Scan(
		&record.SongID, &record.OriginalID, &record.Title, &record.ArtistsJSON, &record.Album, &record.DurationMS,
		&isCloud, &playFlag, &visible, &vipFlag, &liked, &sourcePosition,
		&record.FirstSeenAt, &record.LastSeenAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	record.IsCloud = intBool(isCloud)
	record.PlayFlag = intBool(playFlag)
	record.Visible = intBool(visible)
	record.VIPFlag = intBool(vipFlag)
	record.Liked = intBool(liked)
	if sourcePosition.Valid {
		position := int(sourcePosition.Int64)
		record.SourcePosition = &position
	}
	return &record, nil
}

func (d *DB) ReplaceCloudFlags(ctx context.Context, songIDs []string) error {
	return d.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tracks SET is_cloud = 0 WHERE is_cloud = 1`); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `UPDATE tracks SET is_cloud = 1 WHERE song_id = ?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, songID := range songIDs {
			if strings.TrimSpace(songID) == "" {
				continue
			}
			if _, err := stmt.ExecContext(ctx, songID); err != nil {
				return err
			}
		}
		return nil
	})
}

type SourceSummary struct {
	Total    int `json:"total"`
	Playable int `json:"playable"`
	Gray     int `json:"gray"`
}

func (d *DB) SourceSummary(ctx context.Context) (SourceSummary, error) {
	var total, playable int
	err := d.sql.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(CASE WHEN play_flag = 1 AND visible = 1 THEN 1 ELSE 0 END), 0)
		FROM tracks WHERE source_position IS NOT NULL
	`).Scan(&total, &playable)
	if err != nil {
		return SourceSummary{}, err
	}
	return SourceSummary{Total: total, Playable: playable, Gray: total - playable}, nil
}

type EvidenceRecord struct {
	SongID          string
	LyricText       string
	TransLyric      string
	PureMusic       bool
	NoLyric         bool
	HotCommentsJSON string
	EvidenceLevel   string
	FetchedAt       string
}

func (d *DB) UpsertEvidence(ctx context.Context, record EvidenceRecord) error {
	fetchedAt := strings.TrimSpace(record.FetchedAt)
	if fetchedAt == "" {
		fetchedAt = nowText()
	}
	level := strings.TrimSpace(record.EvidenceLevel)
	if level == "" {
		level = "metadata_only"
	}
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO track_evidence (
			song_id, lyric_text, trans_lyric, pure_music, no_lyric,
			hot_comments_json, evidence_level, fetched_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(song_id) DO UPDATE SET
			lyric_text = excluded.lyric_text,
			trans_lyric = excluded.trans_lyric,
			pure_music = excluded.pure_music,
			no_lyric = excluded.no_lyric,
			hot_comments_json = excluded.hot_comments_json,
			evidence_level = excluded.evidence_level,
			fetched_at = excluded.fetched_at
	`, record.SongID, record.LyricText, record.TransLyric, boolInt(record.PureMusic), boolInt(record.NoLyric),
		defaultJSON(record.HotCommentsJSON), level, fetchedAt)
	return err
}

func (d *DB) GetEvidence(ctx context.Context, songID string) (*EvidenceRecord, error) {
	var (
		record    EvidenceRecord
		pureMusic int
		noLyric   int
	)
	err := d.sql.QueryRowContext(ctx, `
		SELECT song_id, lyric_text, trans_lyric, pure_music, no_lyric,
		       hot_comments_json, evidence_level, fetched_at
		FROM track_evidence WHERE song_id = ?
	`, songID).Scan(
		&record.SongID, &record.LyricText, &record.TransLyric, &pureMusic, &noLyric,
		&record.HotCommentsJSON, &record.EvidenceLevel, &record.FetchedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	record.PureMusic = intBool(pureMusic)
	record.NoLyric = intBool(noLyric)
	return &record, nil
}

func (d *DB) EvidenceCoverage(ctx context.Context) (fetched int, pending int, err error) {
	if err := d.sql.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM track_evidence e
		JOIN tracks t ON t.song_id = e.song_id
		WHERE t.source_position IS NOT NULL
	`).Scan(&fetched); err != nil {
		return 0, 0, err
	}
	if err := d.sql.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM tracks t
		LEFT JOIN track_evidence e ON e.song_id = t.song_id
		WHERE t.source_position IS NOT NULL
		  AND t.play_flag = 1 AND t.visible = 1
		  AND e.song_id IS NULL
	`).Scan(&pending); err != nil {
		return 0, 0, err
	}
	return fetched, pending, nil
}

func (d *DB) ListTracksNeedingEvidence(ctx context.Context, limit int) ([]string, error) {
	query := `
		SELECT t.song_id
		FROM tracks t
		LEFT JOIN track_evidence e ON e.song_id = t.song_id
		WHERE t.source_position IS NOT NULL
		  AND t.play_flag = 1 AND t.visible = 1
		  AND e.song_id IS NULL
		ORDER BY t.source_position, t.song_id
	`
	args := []any{}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := d.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListEnrichCandidates 返回需要打标的可播曲目。
// force=false 时跳过已有画像；manual_override=1 的曲目无论 force 如何都不会返回。
func (d *DB) ListEnrichCandidates(ctx context.Context, force bool, limit int) ([]TrackRecord, error) {
	query := `
		SELECT t.song_id, t.original_id, t.title, t.artists_json, t.album, t.duration_ms,
		       t.is_cloud, t.play_flag, t.visible, t.vip_flag, t.liked, t.source_position,
		       t.first_seen_at, t.last_seen_at
		FROM tracks t
		LEFT JOIN track_profiles p ON p.song_id = t.song_id
		WHERE t.play_flag = 1 AND t.visible = 1
		  AND (t.source_position IS NOT NULL OR t.is_cloud = 1)
		  AND COALESCE(p.manual_override, 0) = 0
	`
	args := []any{}
	if !force {
		query += ` AND p.song_id IS NULL`
	}
	query += `
		ORDER BY CASE WHEN t.source_position IS NULL THEN 1 ELSE 0 END,
		         t.source_position, t.song_id
	`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := d.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrackRecord
	for rows.Next() {
		record, err := scanTrack(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, record)
	}
	return out, rows.Err()
}

func scanTrack(scanner interface{ Scan(...any) error }) (TrackRecord, error) {
	var (
		record         TrackRecord
		isCloud        int
		playFlag       int
		visible        int
		vipFlag        int
		liked          int
		sourcePosition sql.NullInt64
	)
	err := scanner.Scan(
		&record.SongID, &record.OriginalID, &record.Title, &record.ArtistsJSON, &record.Album, &record.DurationMS,
		&isCloud, &playFlag, &visible, &vipFlag, &liked, &sourcePosition,
		&record.FirstSeenAt, &record.LastSeenAt,
	)
	if err != nil {
		return TrackRecord{}, err
	}
	record.IsCloud = intBool(isCloud)
	record.PlayFlag = intBool(playFlag)
	record.Visible = intBool(visible)
	record.VIPFlag = intBool(vipFlag)
	record.Liked = intBool(liked)
	if sourcePosition.Valid {
		position := int(sourcePosition.Int64)
		record.SourcePosition = &position
	}
	return record, nil
}

// CandidateTrack 是一次性读出的排单候选：曲目元数据 + 证据 + 画像 + 曝光统计。
type CandidateTrack struct {
	Track    TrackRecord
	Evidence *EvidenceRecord
	Profile  *ProfileRecord
	Stats    *StatsRecord
}

// ListCandidateTracks 读取硬过滤后的完整候选池：
// 源歌单内（source_position 非空）或云盘歌曲（is_cloud=1），且 play_flag=1 AND visible=1 AND manual_block=0。
// 听歌排行/最近播放里出现、但既不在源歌单也不在云盘中的曲目不参与排单。
// 冷却期由 curate 层判断，以便候选不足时自动放宽。
func (d *DB) ListCandidateTracks(ctx context.Context) ([]CandidateTrack, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT
			t.song_id, t.original_id, t.title, t.artists_json, t.album, t.duration_ms,
			t.is_cloud, t.play_flag, t.visible, t.vip_flag, t.liked, t.source_position,
			t.first_seen_at, t.last_seen_at,
			e.song_id, e.lyric_text, e.trans_lyric, e.pure_music, e.no_lyric,
			e.hot_comments_json, e.evidence_level, e.fetched_at,
			p.song_id, p.energy, p.valence, p.tempo, p.language, p.era,
			p.genres_json, p.moods_json, p.scenes_json, p.roles_json,
			p.summary, p.confidence, p.model, p.prompt_version, p.manual_override, p.updated_at,
			s.song_id, s.rank_all_play_count, s.rank_all_score,
			s.rank_week_play_count, s.rank_week_score, s.recent_history_rank,
			s.last_served_at, s.served_count, s.cooldown_until, s.manual_block, s.updated_at
		FROM tracks t
		LEFT JOIN track_evidence e ON e.song_id = t.song_id
		LEFT JOIN track_profiles p ON p.song_id = t.song_id
		LEFT JOIN track_stats s ON s.song_id = t.song_id
		WHERE t.play_flag = 1 AND t.visible = 1
		  AND (t.source_position IS NOT NULL OR t.is_cloud = 1)
		  AND COALESCE(s.manual_block, 0) = 0
		ORDER BY CASE WHEN t.source_position IS NULL THEN 1 ELSE 0 END,
		         t.source_position, t.song_id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []CandidateTrack
	for rows.Next() {
		var (
			record             TrackRecord
			isCloud            int
			playFlag           int
			visible            int
			vipFlag            int
			liked              int
			sourcePosition     sql.NullInt64
			eSongID            sql.NullString
			eLyricText         sql.NullString
			eTransLyric        sql.NullString
			ePureMusic         sql.NullInt64
			eNoLyric           sql.NullInt64
			eHotComments       sql.NullString
			eEvidenceLevel     sql.NullString
			eFetchedAt         sql.NullString
			pSongID            sql.NullString
			pEnergy            sql.NullInt64
			pValence           sql.NullInt64
			pTempo             sql.NullString
			pLanguage          sql.NullString
			pEra               sql.NullString
			pGenres            sql.NullString
			pMoods             sql.NullString
			pScenes            sql.NullString
			pRoles             sql.NullString
			pSummary           sql.NullString
			pConfidence        sql.NullFloat64
			pModel             sql.NullString
			pPromptVersion     sql.NullString
			pManualOverride    sql.NullInt64
			pUpdatedAt         sql.NullString
			sSongID            sql.NullString
			sRankAllPlayCount  sql.NullInt64
			sRankAllScore      sql.NullInt64
			sRankWeekPlayCount sql.NullInt64
			sRankWeekScore     sql.NullInt64
			sRecentHistoryRank sql.NullInt64
			sLastServedAt      sql.NullString
			sServedCount       sql.NullInt64
			sCooldownUntil     sql.NullString
			sManualBlock       sql.NullInt64
			sUpdatedAt         sql.NullString
		)
		if err := rows.Scan(
			&record.SongID, &record.OriginalID, &record.Title, &record.ArtistsJSON, &record.Album, &record.DurationMS,
			&isCloud, &playFlag, &visible, &vipFlag, &liked, &sourcePosition,
			&record.FirstSeenAt, &record.LastSeenAt,
			&eSongID, &eLyricText, &eTransLyric, &ePureMusic, &eNoLyric,
			&eHotComments, &eEvidenceLevel, &eFetchedAt,
			&pSongID, &pEnergy, &pValence, &pTempo, &pLanguage, &pEra,
			&pGenres, &pMoods, &pScenes, &pRoles,
			&pSummary, &pConfidence, &pModel, &pPromptVersion, &pManualOverride, &pUpdatedAt,
			&sSongID, &sRankAllPlayCount, &sRankAllScore,
			&sRankWeekPlayCount, &sRankWeekScore, &sRecentHistoryRank,
			&sLastServedAt, &sServedCount, &sCooldownUntil, &sManualBlock, &sUpdatedAt,
		); err != nil {
			return nil, err
		}
		record.IsCloud = intBool(isCloud)
		record.PlayFlag = intBool(playFlag)
		record.Visible = intBool(visible)
		record.VIPFlag = intBool(vipFlag)
		record.Liked = intBool(liked)
		if sourcePosition.Valid {
			position := int(sourcePosition.Int64)
			record.SourcePosition = &position
		}
		candidate := CandidateTrack{Track: record}
		if eSongID.Valid {
			candidate.Evidence = &EvidenceRecord{
				SongID:          eSongID.String,
				LyricText:       eLyricText.String,
				TransLyric:      eTransLyric.String,
				PureMusic:       intBool(int(ePureMusic.Int64)),
				NoLyric:         intBool(int(eNoLyric.Int64)),
				HotCommentsJSON: defaultJSON(eHotComments.String),
				EvidenceLevel:   eEvidenceLevel.String,
				FetchedAt:       eFetchedAt.String,
			}
		}
		if pSongID.Valid {
			candidate.Profile = &ProfileRecord{
				SongID:         pSongID.String,
				Energy:         int(pEnergy.Int64),
				Valence:        int(pValence.Int64),
				Tempo:          pTempo.String,
				Language:       pLanguage.String,
				Era:            pEra.String,
				GenresJSON:     defaultJSON(pGenres.String),
				MoodsJSON:      defaultJSON(pMoods.String),
				ScenesJSON:     defaultJSON(pScenes.String),
				RolesJSON:      defaultJSON(pRoles.String),
				Summary:        pSummary.String,
				Confidence:     pConfidence.Float64,
				Model:          pModel.String,
				PromptVersion:  pPromptVersion.String,
				ManualOverride: intBool(int(pManualOverride.Int64)),
				UpdatedAt:      pUpdatedAt.String,
			}
		}
		if sSongID.Valid {
			candidate.Stats = &StatsRecord{
				SongID:            sSongID.String,
				RankAllPlayCount:  int(sRankAllPlayCount.Int64),
				RankAllScore:      int(sRankAllScore.Int64),
				RankWeekPlayCount: int(sRankWeekPlayCount.Int64),
				RankWeekScore:     int(sRankWeekScore.Int64),
				RecentHistoryRank: int(sRecentHistoryRank.Int64),
				LastServedAt:      sLastServedAt.String,
				ServedCount:       int(sServedCount.Int64),
				CooldownUntil:     sCooldownUntil.String,
				ManualBlock:       intBool(int(sManualBlock.Int64)),
				UpdatedAt:         sUpdatedAt.String,
			}
		}
		out = append(out, candidate)
	}
	return out, rows.Err()
}

type ProfileRecord struct {
	SongID         string
	Energy         int
	Valence        int
	Tempo          string
	Language       string
	Era            string
	GenresJSON     string
	MoodsJSON      string
	ScenesJSON     string
	RolesJSON      string
	Summary        string
	Confidence     float64
	Model          string
	PromptVersion  string
	ManualOverride bool
	UpdatedAt      string
}

func (d *DB) UpsertProfile(ctx context.Context, record ProfileRecord) error {
	updatedAt := strings.TrimSpace(record.UpdatedAt)
	if updatedAt == "" {
		updatedAt = nowText()
	}
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO track_profiles (
			song_id, energy, valence, tempo, language, era,
			genres_json, moods_json, scenes_json, roles_json,
			summary, confidence, model, prompt_version, manual_override, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(song_id) DO UPDATE SET
			energy = excluded.energy,
			valence = excluded.valence,
			tempo = excluded.tempo,
			language = excluded.language,
			era = excluded.era,
			genres_json = excluded.genres_json,
			moods_json = excluded.moods_json,
			scenes_json = excluded.scenes_json,
			roles_json = excluded.roles_json,
			summary = excluded.summary,
			confidence = excluded.confidence,
			model = excluded.model,
			prompt_version = excluded.prompt_version,
			manual_override = CASE WHEN track_profiles.manual_override = 1 THEN 1 ELSE excluded.manual_override END,
			updated_at = excluded.updated_at
	`, record.SongID, record.Energy, record.Valence, record.Tempo, record.Language, record.Era,
		defaultJSON(record.GenresJSON), defaultJSON(record.MoodsJSON), defaultJSON(record.ScenesJSON), defaultJSON(record.RolesJSON),
		record.Summary, record.Confidence, record.Model, record.PromptVersion, boolInt(record.ManualOverride), updatedAt)
	return err
}

func (d *DB) GetProfile(ctx context.Context, songID string) (*ProfileRecord, error) {
	var (
		record         ProfileRecord
		manualOverride int
	)
	err := d.sql.QueryRowContext(ctx, `
		SELECT song_id, energy, valence, tempo, language, era,
		       genres_json, moods_json, scenes_json, roles_json,
		       summary, confidence, model, prompt_version, manual_override, updated_at
		FROM track_profiles WHERE song_id = ?
	`, songID).Scan(
		&record.SongID, &record.Energy, &record.Valence, &record.Tempo, &record.Language, &record.Era,
		&record.GenresJSON, &record.MoodsJSON, &record.ScenesJSON, &record.RolesJSON,
		&record.Summary, &record.Confidence, &record.Model, &record.PromptVersion, &manualOverride, &record.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	record.ManualOverride = intBool(manualOverride)
	return &record, nil
}

type StatsRecord struct {
	SongID            string
	RankAllPlayCount  int
	RankAllScore      int
	RankWeekPlayCount int
	RankWeekScore     int
	RecentHistoryRank int
	LastServedAt      string
	ServedCount       int
	CooldownUntil     string
	ManualBlock       bool
	UpdatedAt         string
}

func (d *DB) ResetSnapshotStats(ctx context.Context) error {
	_, err := d.sql.ExecContext(ctx, `
		UPDATE track_stats SET
			rank_all_play_count = 0,
			rank_all_score = 0,
			rank_week_play_count = 0,
			rank_week_score = 0,
			recent_history_rank = 0,
			updated_at = ?
	`, nowText())
	return err
}

func (d *DB) UpsertRanking(ctx context.Context, songID string, rankingType, playCount, score int) error {
	if rankingType != 0 && rankingType != 1 {
		return fmt.Errorf("ranking type 只能是 0 或 1")
	}
	updatedAt := nowText()
	var query string
	if rankingType == 0 {
		query = `
			INSERT INTO track_stats (song_id, rank_all_play_count, rank_all_score, updated_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(song_id) DO UPDATE SET
				rank_all_play_count = excluded.rank_all_play_count,
				rank_all_score = excluded.rank_all_score,
				updated_at = excluded.updated_at
		`
	} else {
		query = `
			INSERT INTO track_stats (song_id, rank_week_play_count, rank_week_score, updated_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(song_id) DO UPDATE SET
				rank_week_play_count = excluded.rank_week_play_count,
				rank_week_score = excluded.rank_week_score,
				updated_at = excluded.updated_at
		`
	}
	_, err := d.sql.ExecContext(ctx, query, songID, playCount, score, updatedAt)
	return err
}

func (d *DB) UpsertHistoryRank(ctx context.Context, songID string, rank int) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO track_stats (song_id, recent_history_rank, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(song_id) DO UPDATE SET
			recent_history_rank = excluded.recent_history_rank,
			updated_at = excluded.updated_at
	`, songID, rank, nowText())
	return err
}

func (d *DB) GetTrackStats(ctx context.Context, songID string) (*StatsRecord, error) {
	var (
		record      StatsRecord
		manualBlock int
	)
	err := d.sql.QueryRowContext(ctx, `
		SELECT song_id, rank_all_play_count, rank_all_score,
		       rank_week_play_count, rank_week_score, recent_history_rank,
		       last_served_at, served_count, cooldown_until, manual_block, updated_at
		FROM track_stats WHERE song_id = ?
	`, songID).Scan(
		&record.SongID, &record.RankAllPlayCount, &record.RankAllScore,
		&record.RankWeekPlayCount, &record.RankWeekScore, &record.RecentHistoryRank,
		&record.LastServedAt, &record.ServedCount, &record.CooldownUntil, &manualBlock, &record.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	record.ManualBlock = intBool(manualBlock)
	return &record, nil
}

func (d *DB) recordServedTracks(ctx context.Context, songIDs []string, at time.Time) error {
	if len(songIDs) == 0 {
		return nil
	}
	savedAt := at.UTC().Format(time.RFC3339Nano)
	return d.withTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO track_stats (song_id, last_served_at, served_count, updated_at)
			VALUES (?, ?, 1, ?)
			ON CONFLICT(song_id) DO UPDATE SET
				last_served_at = excluded.last_served_at,
				served_count = track_stats.served_count + 1,
				updated_at = excluded.updated_at
		`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, songID := range songIDs {
			if strings.TrimSpace(songID) == "" {
				continue
			}
			if _, err := stmt.ExecContext(ctx, songID, savedAt, savedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecordServedTracksWithCooldown 更新曝光账本，并写入冷却截止时间。
func (d *DB) RecordServedTracksWithCooldown(ctx context.Context, songIDs []string, at time.Time, cooldownDays int) error {
	if len(songIDs) == 0 {
		return nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	savedAt := at.UTC().Format(time.RFC3339Nano)
	cooldownUntil := ""
	if cooldownDays > 0 {
		cooldownUntil = at.Add(time.Duration(cooldownDays) * 24 * time.Hour).UTC().Format(time.RFC3339Nano)
	}
	return d.withTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO track_stats (song_id, last_served_at, served_count, cooldown_until, updated_at)
			VALUES (?, ?, 1, ?, ?)
			ON CONFLICT(song_id) DO UPDATE SET
				last_served_at = excluded.last_served_at,
				served_count = track_stats.served_count + 1,
				cooldown_until = excluded.cooldown_until,
				updated_at = excluded.updated_at
		`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, songID := range songIDs {
			if strings.TrimSpace(songID) == "" {
				continue
			}
			if _, err := stmt.ExecContext(ctx, songID, savedAt, cooldownUntil, savedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

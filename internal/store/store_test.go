package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nested", "motes.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database file not created: %v", err)
	}
	return db
}

func TestOpenConfiguresWALForeignKeysAndBusyTimeout(t *testing.T) {
	db := openTestDB(t)
	var mode string
	if err := db.sql.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q", mode)
	}
	var foreignKeys int
	if err := db.sql.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d", foreignKeys)
	}
	var busyTimeout int
	if err := db.sql.QueryRow(`PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		t.Fatal(err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d", busyTimeout)
	}

	rows, err := db.sql.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	tables := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables[name] = true
	}
	for _, name := range []string{"tracks", "track_evidence", "track_profiles", "track_stats", "setlists", "setlist_items", "apply_runs", "sync_meta"} {
		if !tables[name] {
			t.Fatalf("missing table %s", name)
		}
	}
}

func TestTrackUpsertIsIdempotentAndPreservesFirstSeen(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	position := 0
	firstSeen := "2026-01-01T00:00:00Z"
	lastSeen := "2026-01-02T00:00:00Z"
	record := TrackRecord{
		SongID:         "song-1",
		OriginalID:     101,
		Title:          "first title",
		ArtistsJSON:    `["artist"]`,
		Album:          "album",
		DurationMS:     180000,
		PlayFlag:       true,
		Visible:        true,
		Liked:          true,
		SourcePosition: &position,
		FirstSeenAt:    firstSeen,
		LastSeenAt:     lastSeen,
	}
	if err := db.UpsertTracks(ctx, []TrackRecord{record, record}); err != nil {
		t.Fatalf("UpsertTracks: %v", err)
	}
	record.Title = "updated title"
	record.SourcePosition = nil
	record.LastSeenAt = "2026-01-03T00:00:00Z"
	if err := db.UpsertTracks(ctx, []TrackRecord{record}); err != nil {
		t.Fatal(err)
	}

	got, err := db.GetTrack(ctx, "song-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "updated title" {
		t.Fatalf("Title = %q", got.Title)
	}
	if got.FirstSeenAt != firstSeen {
		t.Fatalf("FirstSeenAt = %q", got.FirstSeenAt)
	}
	if got.LastSeenAt != "2026-01-03T00:00:00Z" {
		t.Fatalf("LastSeenAt = %q", got.LastSeenAt)
	}
	if got.SourcePosition == nil || *got.SourcePosition != 0 {
		t.Fatalf("SourcePosition = %v", got.SourcePosition)
	}
	if !got.Liked || !got.Playable() {
		t.Fatalf("flags lost: %#v", got)
	}
	if err := db.ReplaceSourceTracks(ctx, nil); err != nil {
		t.Fatalf("ReplaceSourceTracks: %v", err)
	}
	got, err = db.GetTrack(ctx, "song-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.SourcePosition != nil {
		t.Fatalf("stale source position was not cleared: %v", *got.SourcePosition)
	}
}

func TestEvidenceProfileAndRankingReadWrite(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	seedTrack(t, db, "song-1", 0, true)
	seedTrack(t, db, "song-2", 1, true)

	evidence := EvidenceRecord{
		SongID:          "song-1",
		LyricText:       "line 1\nline 2",
		TransLyric:      "translated",
		HotCommentsJSON: `[{"content":"good"}]`,
		EvidenceLevel:   "rich",
		FetchedAt:       "2026-02-01T00:00:00Z",
	}
	if err := db.UpsertEvidence(ctx, evidence); err != nil {
		t.Fatal(err)
	}
	evidence.EvidenceLevel = "partial"
	if err := db.UpsertEvidence(ctx, evidence); err != nil {
		t.Fatal(err)
	}
	gotEvidence, err := db.GetEvidence(ctx, "song-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotEvidence.EvidenceLevel != "partial" || gotEvidence.LyricText != evidence.LyricText {
		t.Fatalf("evidence = %#v", gotEvidence)
	}
	fetched, pending, err := db.EvidenceCoverage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fetched != 1 || pending != 1 {
		t.Fatalf("coverage = %d/%d", fetched, pending)
	}
	ids, err := db.ListTracksNeedingEvidence(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "song-2" {
		t.Fatalf("need evidence = %#v", ids)
	}

	profile := ProfileRecord{
		SongID:        "song-1",
		Energy:        80,
		Valence:       60,
		Tempo:         "fast",
		Language:      "zh",
		Era:           "2020s",
		GenresJSON:    `["pop"]`,
		MoodsJSON:     `["bright"]`,
		ScenesJSON:    `["commute"]`,
		RolesJSON:     `["opener"]`,
		Summary:       "summary",
		Confidence:    0.9,
		Model:         "model-x",
		PromptVersion: "v1",
	}
	if err := db.UpsertProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	profile.Summary = "manual summary"
	profile.ManualOverride = true
	if err := db.UpsertProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	gotProfile, err := db.GetProfile(ctx, "song-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotProfile.Summary != "manual summary" || !gotProfile.ManualOverride || gotProfile.Energy != 80 {
		t.Fatalf("profile = %#v", gotProfile)
	}

	if err := db.UpsertRanking(ctx, "song-1", 0, 129, 100); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertRanking(ctx, "song-1", 1, 12, 8); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertHistoryRank(ctx, "song-1", 3); err != nil {
		t.Fatal(err)
	}
	stats, err := db.GetTrackStats(ctx, "song-1")
	if err != nil {
		t.Fatal(err)
	}
	if stats.RankAllPlayCount != 129 || stats.RankWeekScore != 8 || stats.RecentHistoryRank != 3 {
		t.Fatalf("stats = %#v", stats)
	}
	if err := db.ResetSnapshotStats(ctx); err != nil {
		t.Fatal(err)
	}
	stats, err = db.GetTrackStats(ctx, "song-1")
	if err != nil {
		t.Fatal(err)
	}
	if stats.RankAllPlayCount != 0 || stats.RankWeekScore != 0 || stats.RecentHistoryRank != 0 {
		t.Fatalf("stats not reset: %#v", stats)
	}
}

func TestListEnrichCandidatesCoversSourceAndCloudOnly(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	position := 0
	records := []TrackRecord{
		{SongID: "source", SourcePosition: &position, PlayFlag: true, Visible: true},
		{SongID: "cloud", IsCloud: true, PlayFlag: true, Visible: true},
		{SongID: "history-only", PlayFlag: true, Visible: true},
		{SongID: "gray", IsCloud: true, PlayFlag: false, Visible: true},
	}
	if err := db.UpsertTracks(ctx, records); err != nil {
		t.Fatal(err)
	}
	candidates, err := db.ListEnrichCandidates(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		got[candidate.SongID] = true
	}
	if len(candidates) != 2 || !got["source"] || !got["cloud"] {
		t.Fatalf("candidates = %#v", got)
	}
}

func TestSetlistsMetaAndApplyRuns(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	seedTrack(t, db, "song-1", 0, true)
	seedTrack(t, db, "song-2", 1, true)

	id, err := db.CreateSetlist(ctx, CreateSetlistInput{
		Name:             "night drive",
		Description:      "desc",
		Source:           "source",
		TargetPlaylistID: "target",
		Model:            "model",
		PromptVersion:    "prompt-v1",
		CriteriaJSON:     `{"mood":"night"}`,
		Items: []SetlistItem{
			{SongID: "song-1", Position: 0, Reason: "opener", Score: 0.9, Role: "opener"},
			{SongID: "song-2", Position: 1, Reason: "closer", Score: 0.8, Role: "closer"},
		},
	})
	if err != nil {
		t.Fatalf("CreateSetlist: %v", err)
	}
	got, err := db.GetSetlist(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "night drive" || len(got.Items) != 2 || got.Items[1].SongID != "song-2" {
		t.Fatalf("setlist = %#v", got)
	}
	latest, err := db.GetLatestSetlist(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if latest.ID != id {
		t.Fatalf("latest = %#v", latest)
	}
	if err := db.MarkSetlistApplied(ctx, id, time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	got, err = db.GetSetlist(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "applied" || got.AppliedAt == "" {
		t.Fatalf("applied setlist = %#v", got)
	}

	if err := db.RecordServedTracks(ctx, []string{"song-1", "song-2"}, time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	stats, err := db.GetTrackStats(ctx, "song-1")
	if err != nil {
		t.Fatal(err)
	}
	if stats.ServedCount != 1 || stats.LastServedAt == "" {
		t.Fatalf("served stats = %#v", stats)
	}

	runID, err := db.RecordApplyRun(ctx, ApplyRunRecord{
		SetlistID:        &id,
		TargetPlaylistID: "target",
		Operation:        "replace",
		Status:           "success",
		AddedCount:       2,
		RemovedCount:     1,
		StartedAt:        time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC),
		FinishedAt:       time.Date(2026, 3, 3, 0, 1, 0, 0, time.UTC),
		DetailsJSON:      `{"ok":true}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if runID == 0 {
		t.Fatal("apply run id is zero")
	}

	if err := db.SetSyncMeta(ctx, "last_sync_at", "2026-03-04T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	value, ok, err := db.GetSyncMeta(ctx, "last_sync_at")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || value != "2026-03-04T00:00:00Z" {
		t.Fatalf("sync meta = %q/%v", value, ok)
	}
	overview, err := db.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if overview.Tracks != 2 || overview.Setlists != 1 || overview.ApplyRuns != 1 {
		t.Fatalf("overview = %#v", overview)
	}
}

func seedTrack(t *testing.T, db *DB, id string, position int, playable bool) {
	t.Helper()
	pos := position
	err := db.UpsertTracks(context.Background(), []TrackRecord{{
		SongID:         id,
		OriginalID:     int64(position + 100),
		Title:          "title-" + id,
		ArtistsJSON:    `["artist"]`,
		Album:          "album",
		DurationMS:     120000,
		PlayFlag:       playable,
		Visible:        playable,
		SourcePosition: &pos,
	}})
	if err != nil {
		t.Fatalf("seed track: %v", err)
	}
}

func TestReplaceCloudFlagsAndSourceSummary(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	seedTrack(t, db, "song-1", 0, true)
	pos := 1
	if err := db.UpsertTracks(ctx, []TrackRecord{{
		SongID: "song-2", SourcePosition: &pos, PlayFlag: false, Visible: true,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceCloudFlags(ctx, []string{"song-1"}); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetTrack(ctx, "song-1")
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsCloud {
		t.Fatal("song-1 should be cloud")
	}
	summary, err := db.SourceSummary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Total != 2 || summary.Playable != 1 || summary.Gray != 1 {
		t.Fatalf("summary = %#v", summary)
	}
}

func TestSetlistActNarrationAndCooldownMigration(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate should be idempotent: %v", err)
	}
	columns := map[string]bool{}
	rows, err := db.sql.Query(`PRAGMA table_info(setlist_items)`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var (
			cid        int
			name       string
			columnType string
			notNull    int
			defaultVal any
			pk         int
		)
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultVal, &pk); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		columns[name] = true
	}
	rows.Close()
	for _, column := range []string{"act", "narration", "is_rediscovery"} {
		if !columns[column] {
			t.Fatalf("missing setlist_items.%s", column)
		}
	}

	seedTrack(t, db, "song-1", 0, true)
	id, err := db.CreateSetlist(ctx, CreateSetlistInput{
		Name:        "AI Vol.01 · 测试",
		Description: "导赏文本",
		Items: []SetlistItem{{
			SongID: "song-1", Position: 0, Act: "起", Reason: "开场", Narration: "第一段导赏",
			Role: "opener", IsRediscovery: true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	setlist, err := db.GetSetlist(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if setlist.DisplayTitle() != "AI Vol.01 · 测试" || len(setlist.Items) != 1 {
		t.Fatalf("setlist = %#v", setlist)
	}
	item := setlist.Items[0]
	if item.Act != "起" || item.Narration != "第一段导赏" || !item.IsRediscovery {
		t.Fatalf("item = %#v", item)
	}
	count, err := db.CountSetlists(ctx)
	if err != nil || count != 1 {
		t.Fatalf("CountSetlists = %d, err=%v", count, err)
	}

	at := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	if err := db.RecordServedTracksWithCooldown(ctx, []string{"song-1"}, at, 14); err != nil {
		t.Fatal(err)
	}
	stats, err := db.GetTrackStats(ctx, "song-1")
	if err != nil {
		t.Fatal(err)
	}
	if stats.ServedCount != 1 || stats.LastServedAt != at.Format(time.RFC3339Nano) {
		t.Fatalf("stats = %#v", stats)
	}
	wantCooldown := at.Add(14 * 24 * time.Hour).Format(time.RFC3339Nano)
	if stats.CooldownUntil != wantCooldown {
		t.Fatalf("cooldown = %q, want %q", stats.CooldownUntil, wantCooldown)
	}
}

// 回归：候选池 = 源歌单 ∪ 云盘歌曲；仅出现在排行/最近播放里的歌不得进入排单。
func TestListCandidateTracksSourceOrCloudOnly(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	seedTrack(t, db, "in-source", 0, true)
	if err := db.UpsertTracks(ctx, []TrackRecord{
		{SongID: "cloud-outside", Title: "cloud-outside", ArtistsJSON: "[]", IsCloud: true, PlayFlag: true, Visible: true},
		{SongID: "plain-outside", Title: "plain-outside", ArtistsJSON: "[]", PlayFlag: true, Visible: true},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListCandidateTracks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(got))
	for _, c := range got {
		ids = append(ids, c.Track.SongID)
	}
	if len(ids) != 2 || ids[0] != "in-source" || ids[1] != "cloud-outside" {
		t.Fatalf("candidates = %v, want [in-source cloud-outside]", ids)
	}
}

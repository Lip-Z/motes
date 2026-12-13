package writer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Lip-Z/motes/internal/ncm"
	"github.com/Lip-Z/motes/internal/store"
)

type mockNCM struct {
	playlist   *ncm.Playlist
	tracks     []ncm.Track
	created    []ncm.Playlist
	ops        []string
	writeCalls int
	createCall int
	failAdd    bool
}

func (m *mockNCM) PlaylistGet(ctx context.Context, playlistID string) (*ncm.Playlist, error) {
	if m.playlist == nil {
		return nil, fmt.Errorf("playlist not found")
	}
	copy := *m.playlist
	return &copy, nil
}

func (m *mockNCM) PlaylistTracksAll(ctx context.Context, playlistID string) ([]ncm.Track, error) {
	return append([]ncm.Track(nil), m.tracks...), nil
}

func (m *mockNCM) PlaylistsCreated(ctx context.Context, limit, offset int) (*ncm.PlaylistsPage, error) {
	if offset >= len(m.created) {
		return &ncm.PlaylistsPage{RecordCount: len(m.created)}, nil
	}
	end := offset + limit
	if end > len(m.created) {
		end = len(m.created)
	}
	return &ncm.PlaylistsPage{
		RecordCount: len(m.created),
		Records:     append([]ncm.Playlist(nil), m.created[offset:end]...),
	}, nil
}

func (m *mockNCM) CreatePlaylist(ctx context.Context, name string) (*ncm.CreatedPlaylist, error) {
	m.writeCalls++
	m.createCall++
	m.ops = append(m.ops, "create")
	id := fmt.Sprintf("new-%d", m.createCall)
	m.playlist = &ncm.Playlist{ID: id, Name: name}
	m.tracks = nil
	m.created = append(m.created, ncm.Playlist{ID: id, Name: name})
	return &ncm.CreatedPlaylist{ID: id}, nil
}

func (m *mockNCM) AddTracks(ctx context.Context, playlistID string, songIDs []string) error {
	m.writeCalls++
	m.ops = append(m.ops, "add")
	if m.failAdd {
		return fmt.Errorf("mock add failure")
	}
	for _, id := range songIDs {
		m.tracks = append(m.tracks, ncm.Track{ID: id, Name: "added-" + id})
	}
	return nil
}

func (m *mockNCM) RemoveTracks(ctx context.Context, playlistID string, songIDs []string) error {
	m.writeCalls++
	m.ops = append(m.ops, "remove")
	remove := map[string]bool{}
	for _, id := range songIDs {
		remove[id] = true
	}
	kept := m.tracks[:0]
	for _, track := range m.tracks {
		if !remove[track.ID] {
			kept = append(kept, track)
		}
	}
	m.tracks = kept
	return nil
}

func (m *mockNCM) ReorderTracks(ctx context.Context, playlistID string, trackIDs []string) error {
	m.writeCalls++
	m.ops = append(m.ops, "reorder")
	byID := map[string]ncm.Track{}
	for _, track := range m.tracks {
		byID[track.ID] = track
	}
	ordered := make([]ncm.Track, 0, len(trackIDs))
	for _, id := range trackIDs {
		ordered = append(ordered, byID[id])
	}
	m.tracks = ordered
	return nil
}

func (m *mockNCM) UpdatePlaylistName(ctx context.Context, playlistID, name string) error {
	m.writeCalls++
	m.ops = append(m.ops, "updateName")
	m.playlist.Name = name
	return nil
}

func (m *mockNCM) UpdatePlaylistDesc(ctx context.Context, playlistID, desc string) error {
	m.writeCalls++
	m.ops = append(m.ops, "updateDesc")
	m.playlist.Describe = desc
	return nil
}

type writerFixture struct {
	db        *store.DB
	ncm       *mockNCM
	writer    *Writer
	setlistID int64
	songIDs   []string
	snapshot  string
}

func newWriterFixture(t *testing.T, targetName string, specialType int, currentIDs []string) *writerFixture {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "music.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	songIDs := []string{"song-a", "song-b", "song-c"}
	for index, id := range append(append([]string{}, songIDs...), currentIDs...) {
		pos := index
		if err := db.UpsertTracks(ctx, []store.TrackRecord{{
			SongID: id, Title: "title-" + id, ArtistsJSON: `["artist"]`, Album: "album",
			DurationMS: 180000, PlayFlag: true, Visible: true, SourcePosition: &pos,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	setlistID, err := db.CreateSetlist(ctx, store.CreateSetlistInput{
		Name:        "AI Vol.01 · 夜行",
		Description: "夜里收工后的三段导赏。",
		Source:      "test",
		Items: []store.SetlistItem{
			{SongID: "song-a", Position: 0, Act: "起", Reason: "开场", Narration: "第一段", Role: "opener"},
			{SongID: "song-b", Position: 1, Act: "承", Reason: "承接", Narration: "第二段", Role: "build"},
			{SongID: "song-c", Position: 2, Act: "合", Reason: "收尾", Narration: "第三段", Role: "closer"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	playlist := &ncm.Playlist{ID: "target", Name: targetName, SpecialType: specialType}
	tracks := make([]ncm.Track, 0, len(currentIDs))
	for _, id := range currentIDs {
		tracks = append(tracks, ncm.Track{ID: id, Name: "old-" + id})
	}
	mock := &mockNCM{
		playlist: playlist,
		tracks:   tracks,
		created:  []ncm.Playlist{{ID: "target", Name: targetName, SpecialType: specialType}},
	}
	snapshotDir := filepath.Join(t.TempDir(), "snapshots")
	w := &Writer{
		Store:            db,
		NCM:              mock,
		SourcePlaylistID: "source",
		TargetPlaylistID: "target",
		TargetNamePrefix: "AI",
		SnapshotDir:      snapshotDir,
		CooldownDays:     14,
		Now: func() time.Time {
			return time.Date(2026, 3, 1, 22, 0, 0, 0, time.UTC)
		},
	}
	return &writerFixture{db: db, ncm: mock, writer: w, setlistID: setlistID, songIDs: songIDs, snapshot: snapshotDir}
}

func TestWriterGuardsAndDryRun(t *testing.T) {
	tests := []struct {
		name      string
		target    string
		special   int
		source    string
		confirm   bool
		wantError string
	}{
		{name: "source playlist", target: "AI Radio", special: 0, source: "target", confirm: true, wantError: "护栏 1/4"},
		{name: "heart playlist", target: "AI Radio", special: 5, source: "source", confirm: true, wantError: "护栏 2/4"},
		{name: "name without prefix", target: "普通歌单", special: 0, source: "source", confirm: true, wantError: "护栏 3/4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newWriterFixture(t, tt.target, tt.special, []string{"old-1"})
			fixture.writer.SourcePlaylistID = tt.source
			_, err := fixture.writer.Run(context.Background(), Options{
				SetlistID: fixture.setlistID, Confirm: tt.confirm, CooldownDays: 14,
			})
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("err = %v, want %s", err, tt.wantError)
			}
			if fixture.ncm.writeCalls != 0 {
				t.Fatalf("guard failure made %d write calls", fixture.ncm.writeCalls)
			}
		})
	}

	t.Run("dry run", func(t *testing.T) {
		fixture := newWriterFixture(t, "AI Radio", 0, []string{"old-1", "old-2"})
		plan, err := fixture.writer.Run(context.Background(), Options{SetlistID: fixture.setlistID})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if plan.RemoveCount != 2 || plan.AddCount != 3 || plan.TargetPlaylistID != "target" {
			t.Fatalf("plan = %#v", plan)
		}
		if fixture.ncm.writeCalls != 0 || len(fixture.ncm.ops) != 0 {
			t.Fatalf("dry run wrote: calls=%d ops=%v", fixture.ncm.writeCalls, fixture.ncm.ops)
		}
		entries, err := os.ReadDir(fixture.snapshot)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("dry run created snapshots: %v", entries)
		}
	})
}

func TestWriterConfirmFullPipeline(t *testing.T) {
	fixture := newWriterFixture(t, "AI Radio", 0, []string{"old-1", "old-2"})
	plan, err := fixture.writer.Run(context.Background(), Options{
		SetlistID: fixture.setlistID, Confirm: true, CooldownDays: 14,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	wantOps := []string{"remove", "add", "reorder", "updateName", "updateDesc"}
	if strings.Join(fixture.ncm.ops, ",") != strings.Join(wantOps, ",") {
		t.Fatalf("ops = %v", fixture.ncm.ops)
	}
	if len(fixture.ncm.tracks) != 3 {
		t.Fatalf("readback tracks = %d", len(fixture.ncm.tracks))
	}
	for index, id := range fixture.songIDs {
		if fixture.ncm.tracks[index].ID != id {
			t.Fatalf("readback order = %#v", fixture.ncm.tracks)
		}
	}
	if fixture.ncm.playlist.Name != "AI Vol.01 · 夜行" {
		t.Fatalf("playlist name = %q", fixture.ncm.playlist.Name)
	}
	if plan.SnapshotPath == "" {
		t.Fatal("snapshot path is empty")
	}
	data, err := os.ReadFile(plan.SnapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot snapshotFile
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Operation != "refresh" || len(snapshot.PreviousTracks) != 2 || len(snapshot.NewOrder) != 3 {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	setlist, err := fixture.db.GetSetlist(context.Background(), fixture.setlistID)
	if err != nil || setlist.Status != "applied" || setlist.AppliedAt == "" {
		t.Fatalf("setlist = %#v, err=%v", setlist, err)
	}
	overview, err := fixture.db.Overview(context.Background())
	if err != nil || overview.ApplyRuns != 1 {
		t.Fatalf("overview = %#v, err=%v", overview, err)
	}
	for _, id := range fixture.songIDs {
		stats, err := fixture.db.GetTrackStats(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if stats.ServedCount != 1 || stats.CooldownUntil == "" {
			t.Fatalf("stats for %s = %#v", id, stats)
		}
		until, err := time.Parse(time.RFC3339Nano, stats.CooldownUntil)
		if err != nil {
			t.Fatal(err)
		}
		want := time.Date(2026, 3, 15, 22, 0, 0, 0, time.UTC)
		if !until.Equal(want) {
			t.Fatalf("cooldown for %s = %s, want %s", id, until, want)
		}
	}
}

func TestWriterCreateMode(t *testing.T) {
	fixture := newWriterFixture(t, "unused", 0, nil)
	plan, err := fixture.writer.Run(context.Background(), Options{
		SetlistID: fixture.setlistID, Create: true, Confirm: true, CooldownDays: 14,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if fixture.ncm.createCall != 1 || plan.TargetPlaylistID != "new-1" {
		t.Fatalf("create=%d plan=%#v", fixture.ncm.createCall, plan)
	}
	if len(fixture.ncm.tracks) != 3 || fixture.ncm.tracks[0].ID != "song-a" {
		t.Fatalf("tracks = %#v", fixture.ncm.tracks)
	}
	data, err := os.ReadFile(plan.SnapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot snapshotFile
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Operation != "create" || snapshot.TargetPlaylistID != "" {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	stats, err := fixture.db.GetTrackStats(context.Background(), "song-a")
	if err != nil || stats.ServedCount != 1 {
		t.Fatalf("stats = %#v, err=%v", stats, err)
	}
}

func TestWriterCreateModeRecordsFailure(t *testing.T) {
	fixture := newWriterFixture(t, "unused", 0, nil)
	fixture.ncm.failAdd = true
	_, err := fixture.writer.Run(context.Background(), Options{
		SetlistID: fixture.setlistID, Create: true, Confirm: true, CooldownDays: 14,
	})
	if err == nil || !strings.Contains(err.Error(), "写入新歌单失败") {
		t.Fatalf("err = %v, want 写入新歌单失败", err)
	}
	overview, err := fixture.db.Overview(context.Background())
	if err != nil || overview.ApplyRuns != 1 {
		t.Fatalf("overview = %#v, err=%v", overview, err)
	}
}

func TestWriterZeroCooldownMeansNoCooldown(t *testing.T) {
	fixture := newWriterFixture(t, "AI Radio", 0, []string{"old-1"})
	_, err := fixture.writer.Run(context.Background(), Options{
		SetlistID: fixture.setlistID, Confirm: true, CooldownDays: 0,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, id := range fixture.songIDs {
		stats, err := fixture.db.GetTrackStats(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if stats.ServedCount != 1 || stats.CooldownUntil != "" {
			t.Fatalf("stats for %s = %#v", id, stats)
		}
	}
}

func TestWriterRejectsUnplayableTrack(t *testing.T) {
	fixture := newWriterFixture(t, "AI Radio", 0, []string{"old-1"})
	ctx := context.Background()
	if err := fixture.db.UpsertTracks(ctx, []store.TrackRecord{{
		SongID: "gray-song", Title: "已变灰", PlayFlag: false, Visible: true,
	}}); err != nil {
		t.Fatal(err)
	}
	id, err := fixture.db.CreateSetlist(ctx, store.CreateSetlistInput{
		Title:       "AI 灰歌",
		Description: "测试",
		Source:      "test",
		Items: []store.SetlistItem{
			{SongID: "gray-song", Position: 0, Act: "起", Reason: "测试", Narration: "测试", Role: "opener"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = fixture.writer.Run(ctx, Options{SetlistID: id, Confirm: true, CooldownDays: 14})
	if err == nil || !strings.Contains(err.Error(), "当前不可播") {
		t.Fatalf("err = %v, want 当前不可播", err)
	}
	if fixture.ncm.writeCalls != 0 {
		t.Fatalf("unplayable setlist made %d write calls", fixture.ncm.writeCalls)
	}
}

func TestWriterRejectsTooLongTitleBeforeWriting(t *testing.T) {
	fixture := newWriterFixture(t, "AI Radio", 0, []string{"old-1"})
	ctx := context.Background()
	longTitle := "AI " + strings.Repeat("长", 20)
	id, err := fixture.db.CreateSetlist(ctx, store.CreateSetlistInput{
		Title:       longTitle,
		Description: "过长标题",
		Source:      "test",
		Items: []store.SetlistItem{
			{SongID: "song-a", Position: 0, Act: "起", Reason: "开场", Narration: "第一段", Role: "opener"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = fixture.writer.Run(ctx, Options{SetlistID: id, Confirm: true, CooldownDays: 14})
	if err == nil || !strings.Contains(err.Error(), "标题过长") {
		t.Fatalf("err = %v, want 标题过长", err)
	}
	if fixture.ncm.writeCalls != 0 {
		t.Fatalf("long title made %d write calls", fixture.ncm.writeCalls)
	}
}

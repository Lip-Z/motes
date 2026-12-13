package sync

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Lip-Z/motes/internal/ncm"
	"github.com/Lip-Z/motes/internal/store"
)

type fakeNCM struct {
	login       *ncm.LoginStatus
	loginErr    error
	source      []ncm.Track
	sourceErr   error
	cloud       []ncm.Track
	cloudErr    error
	history     []ncm.Track
	historyErr  error
	rankAll     []ncm.RankingEntry
	rankWeek    []ncm.RankingEntry
	rankErr     error
	lyrics      map[string]*ncm.Lyric
	comments    map[string][]ncm.HotComment
	evidenceErr map[string]error
	sourceCalls int
	lyricCalls  int
}

func (f *fakeNCM) LoginCheck(context.Context) (*ncm.LoginStatus, error) {
	if f.loginErr != nil {
		return nil, f.loginErr
	}
	if f.login == nil {
		return &ncm.LoginStatus{Success: true}, nil
	}
	return f.login, nil
}

func (f *fakeNCM) PlaylistTracksAll(context.Context, string) ([]ncm.Track, error) {
	f.sourceCalls++
	return f.source, f.sourceErr
}

func (f *fakeNCM) CloudTracksAll(context.Context) ([]ncm.Track, error) {
	return f.cloud, f.cloudErr
}

func (f *fakeNCM) UserHistory(context.Context, int) ([]ncm.Track, error) {
	return f.history, f.historyErr
}

func (f *fakeNCM) ListenRanking(_ context.Context, rankingType, _, _ int) ([]ncm.RankingEntry, error) {
	if f.rankErr != nil {
		return nil, f.rankErr
	}
	if rankingType == 0 {
		return f.rankAll, nil
	}
	return f.rankWeek, nil
}

func (f *fakeNCM) SongLyric(_ context.Context, songID string) (*ncm.Lyric, error) {
	f.lyricCalls++
	if err := f.evidenceErr[songID]; err != nil {
		return nil, err
	}
	if lyric, ok := f.lyrics[songID]; ok {
		return lyric, nil
	}
	return &ncm.Lyric{SongID: songID}, nil
}

func (f *fakeNCM) HotComments(_ context.Context, songID string, _ int) ([]ncm.HotComment, error) {
	if err := f.evidenceErr[songID]; err != nil {
		return nil, err
	}
	return f.comments[songID], nil
}

func newTestSyncer(t *testing.T, client Client) (*Syncer, *store.DB) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "motes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &Syncer{
		Store:            db,
		NCM:              client,
		SourcePlaylistID: "source-playlist",
		EvidenceDelay:    time.Nanosecond,
		Now:              func() time.Time { return time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC) },
	}, db
}

func testTrack(id string, playable bool) ncm.Track {
	return ncm.Track{
		ID:         id,
		OriginalID: 1000,
		Name:       "title-" + id,
		Duration:   200000,
		PlayFlag:   playable,
		Visible:    playable,
		Album:      ncm.Album{Name: "album"},
		Artists:    []ncm.Artist{{Name: "artist"}},
	}
}

func TestSyncMergesSourceCloudRankingHistory(t *testing.T) {
	client := &fakeNCM{
		source: []ncm.Track{testTrack("s1", true), testTrack("s2", true), testTrack("s3", false)},
		cloud:  []ncm.Track{testTrack("c1", true)},
		rankAll: []ncm.RankingEntry{
			{PlayCount: 129, Score: 100, Song: testTrack("s1", true)},
			{PlayCount: 50, Score: 20, Song: testTrack("absent", true)},
		},
		rankWeek: []ncm.RankingEntry{
			{PlayCount: 12, Score: 8, Song: testTrack("s2", true)},
		},
		history: []ncm.Track{testTrack("s2", true), testTrack("s3", false)},
	}
	syncer, db := newTestSyncer(t, client)
	ctx := context.Background()
	position := 99
	if err := db.UpsertTracks(ctx, []store.TrackRecord{{
		SongID:         "s1",
		Title:          "stale",
		SourcePosition: &position,
		PlayFlag:       true,
		Visible:        true,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertRanking(ctx, "s1", 0, 999, 999); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertHistoryRank(ctx, "s1", 7); err != nil {
		t.Fatal(err)
	}

	stats, err := syncer.Run(ctx, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stats.TotalTracks != 3 || stats.PlayableTracks != 2 || stats.GrayTracks != 1 {
		t.Fatalf("summary = %#v", stats)
	}
	if stats.CloudTracks != 1 || stats.RankAllHits != 2 || stats.RankWeekHits != 1 || stats.HistoryHits != 2 {
		t.Fatalf("hit stats = %#v", stats)
	}
	if client.sourceCalls != 1 {
		t.Fatalf("sourceCalls = %d", client.sourceCalls)
	}

	s1, err := db.GetTrack(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if s1.SourcePosition == nil || *s1.SourcePosition != 0 {
		t.Fatalf("s1 position = %v", s1.SourcePosition)
	}
	cloud, err := db.GetTrack(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if !cloud.IsCloud || cloud.SourcePosition != nil {
		t.Fatalf("cloud track = %#v", cloud)
	}
	statsS1, err := db.GetTrackStats(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if statsS1.RankAllPlayCount != 129 || statsS1.RankAllScore != 100 {
		t.Fatalf("s1 ranking = %#v", statsS1)
	}
	if statsS1.RecentHistoryRank != 0 {
		t.Fatalf("s1 stale history rank was not reset: %#v", statsS1)
	}
	statsS2, err := db.GetTrackStats(ctx, "s2")
	if err != nil {
		t.Fatal(err)
	}
	if statsS2.RankWeekScore != 8 || statsS2.RecentHistoryRank != 1 {
		t.Fatalf("s2 stats = %#v", statsS2)
	}
	value, ok, err := db.GetSyncMeta(ctx, "last_sync_at")
	if err != nil || !ok || value == "" {
		t.Fatalf("last_sync_at = %q/%v err=%v", value, ok, err)
	}
}

func TestSyncRequiresLogin(t *testing.T) {
	client := &fakeNCM{login: &ncm.LoginStatus{Success: false, Message: "未登录"}}
	syncer, _ := newTestSyncer(t, client)
	_, err := syncer.Run(context.Background(), Options{})
	if err == nil || !strings.Contains(err.Error(), "ncm-cli login") {
		t.Fatalf("err = %v", err)
	}
	if client.sourceCalls != 0 {
		t.Fatal("source should not be fetched when login fails")
	}
}

func TestEvidenceFetchIsIncrementalAndResumable(t *testing.T) {
	client := &fakeNCM{
		source:   []ncm.Track{testTrack("e1", true), testTrack("e2", true)},
		lyrics:   map[string]*ncm.Lyric{"e1": {SongID: "e1", Lyric: "[00:00]one"}, "e2": {SongID: "e2", Lyric: "[00:00]two"}},
		comments: map[string][]ncm.HotComment{"e1": {{Content: "good"}}, "e2": {{Content: "nice"}}},
	}
	syncer, db := newTestSyncer(t, client)
	ctx := context.Background()

	stats, err := syncer.Run(ctx, Options{EvidenceLimit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if stats.EvidenceFetched != 1 || client.lyricCalls != 1 {
		t.Fatalf("first run fetched=%d lyricCalls=%d", stats.EvidenceFetched, client.lyricCalls)
	}
	if _, err := db.GetEvidence(ctx, "e1"); err != nil {
		t.Fatalf("e1 evidence missing: %v", err)
	}
	if _, err := db.GetEvidence(ctx, "e2"); err == nil {
		t.Fatal("e2 should not have evidence yet")
	}

	stats, err = syncer.Run(ctx, Options{EvidenceLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if stats.EvidenceFetched != 1 || client.lyricCalls != 2 {
		t.Fatalf("second run fetched=%d lyricCalls=%d", stats.EvidenceFetched, client.lyricCalls)
	}
	if stats.EvidenceTotal != 2 || stats.EvidencePending != 0 {
		t.Fatalf("coverage = %d/%d", stats.EvidenceTotal, stats.EvidencePending)
	}

	stats, err = syncer.Run(ctx, Options{WithEvidence: true})
	if err != nil {
		t.Fatal(err)
	}
	if stats.EvidenceFetched != 0 || client.lyricCalls != 2 {
		t.Fatalf("third run should skip all: fetched=%d lyricCalls=%d", stats.EvidenceFetched, client.lyricCalls)
	}
}

func TestEvidenceSingleFailureDoesNotAbortSync(t *testing.T) {
	client := &fakeNCM{
		source:      []ncm.Track{testTrack("bad", true), testTrack("good", true)},
		lyrics:      map[string]*ncm.Lyric{"good": {SongID: "good", Lyric: "[00:00]ok"}},
		comments:    map[string][]ncm.HotComment{"good": {{Content: "nice"}}},
		evidenceErr: map[string]error{"bad": fmt.Errorf("upstream timeout")},
	}
	syncer, db := newTestSyncer(t, client)
	var logs bytes.Buffer
	syncer.Log = &logs

	stats, err := syncer.Run(context.Background(), Options{WithEvidence: true})
	if err != nil {
		t.Fatalf("single evidence failure must not abort: %v", err)
	}
	if stats.EvidenceFetched != 1 {
		t.Fatalf("fetched = %d", stats.EvidenceFetched)
	}
	if _, err := db.GetEvidence(context.Background(), "good"); err != nil {
		t.Fatalf("good evidence missing: %v", err)
	}
	if _, err := db.GetEvidence(context.Background(), "bad"); err == nil {
		t.Fatal("bad evidence should not exist")
	}
	if !strings.Contains(logs.String(), "bad") {
		t.Fatalf("failure was not logged: %q", logs.String())
	}
}

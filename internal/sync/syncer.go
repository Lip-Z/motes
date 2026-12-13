package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Lip-Z/motes/internal/ncm"
	"github.com/Lip-Z/motes/internal/store"
)

const defaultEvidenceDelay = 250 * time.Millisecond

type Client interface {
	LoginCheck(ctx context.Context) (*ncm.LoginStatus, error)
	PlaylistTracksAll(ctx context.Context, playlistID string) ([]ncm.Track, error)
	CloudTracksAll(ctx context.Context) ([]ncm.Track, error)
	UserHistory(ctx context.Context, limit int) ([]ncm.Track, error)
	ListenRanking(ctx context.Context, rankingType, offset, limit int) ([]ncm.RankingEntry, error)
	SongLyric(ctx context.Context, songID string) (*ncm.Lyric, error)
	HotComments(ctx context.Context, songID string, limit int) ([]ncm.HotComment, error)
}

type Syncer struct {
	Store            *store.DB
	NCM              Client
	SourcePlaylistID string
	EvidenceDelay    time.Duration
	Log              io.Writer
	Now              func() time.Time
}

type Options struct {
	WithEvidence  bool
	EvidenceLimit int
	EvidenceDelay time.Duration
}

type Stats struct {
	SourcePlaylistID string `json:"source_playlist_id"`
	TotalTracks      int    `json:"total_tracks"`
	PlayableTracks   int    `json:"playable_tracks"`
	GrayTracks       int    `json:"gray_tracks"`
	CloudTracks      int    `json:"cloud_tracks"`
	RankAllHits      int    `json:"rank_all_hits"`
	RankWeekHits     int    `json:"rank_week_hits"`
	HistoryHits      int    `json:"history_hits"`
	EvidenceFetched  int    `json:"evidence_fetched"`
	EvidenceTotal    int    `json:"evidence_total"`
	EvidencePending  int    `json:"evidence_pending"`
	StartedAt        string `json:"started_at"`
	FinishedAt       string `json:"finished_at"`
}

func (s *Syncer) Run(ctx context.Context, opts Options) (*Stats, error) {
	if s == nil || s.Store == nil {
		return nil, fmt.Errorf("同步器未绑定数据库")
	}
	if s.NCM == nil {
		return nil, fmt.Errorf("同步器未绑定 ncm 客户端")
	}
	sourceID := strings.TrimSpace(s.SourcePlaylistID)
	if sourceID == "" {
		return nil, fmt.Errorf("缺少源歌单 ID，请设置 SOURCE_PLAYLIST_ID 或传 --source-playlist-id")
	}

	started := s.now()
	stats := &Stats{SourcePlaylistID: sourceID, StartedAt: started.UTC().Format(time.RFC3339Nano)}
	defer func() {
		if stats.FinishedAt == "" {
			stats.FinishedAt = s.now().UTC().Format(time.RFC3339Nano)
		}
	}()

	login, err := s.NCM.LoginCheck(ctx)
	if err != nil {
		return stats, fmt.Errorf("检查 ncm-cli 登录状态失败: %w", err)
	}
	if login == nil || !login.Success {
		return stats, fmt.Errorf("ncm-cli 未登录，请先在终端运行 ncm-cli login")
	}

	sourceTracks, err := s.NCM.PlaylistTracksAll(ctx, sourceID)
	if err != nil {
		return stats, fmt.Errorf("拉取源歌单失败: %w", err)
	}
	sourceTracks = uniqueTracks(sourceTracks)
	now := s.now().UTC().Format(time.RFC3339Nano)
	sourceRecords := make([]store.TrackRecord, 0, len(sourceTracks))
	for index, track := range sourceTracks {
		position := index
		sourceRecords = append(sourceRecords, trackRecord(track, &position, false, now))
	}
	if err := s.Store.ReplaceSourceTracks(ctx, sourceRecords); err != nil {
		return stats, fmt.Errorf("写入源歌单失败: %w", err)
	}

	cloudTracks, err := s.NCM.CloudTracksAll(ctx)
	if err != nil {
		return stats, fmt.Errorf("拉取云盘列表失败: %w", err)
	}
	cloudTracks = uniqueTracks(cloudTracks)
	cloudRecords := make([]store.TrackRecord, 0, len(cloudTracks))
	cloudIDs := make([]string, 0, len(cloudTracks))
	for _, track := range cloudTracks {
		cloudRecords = append(cloudRecords, trackRecord(track, nil, true, now))
		cloudIDs = append(cloudIDs, track.ID)
	}
	if err := s.Store.UpsertTracks(ctx, cloudRecords); err != nil {
		return stats, fmt.Errorf("写入云盘曲目失败: %w", err)
	}
	if err := s.Store.ReplaceCloudFlags(ctx, cloudIDs); err != nil {
		return stats, fmt.Errorf("更新云盘标记失败: %w", err)
	}
	stats.CloudTracks = len(cloudTracks)

	if err := s.Store.ResetSnapshotStats(ctx); err != nil {
		return stats, fmt.Errorf("重置排行榜快照失败: %w", err)
	}

	rankAll, err := s.NCM.ListenRanking(ctx, 0, 0, 100)
	if err != nil {
		return stats, fmt.Errorf("拉取总听歌排行失败: %w", err)
	}
	stats.RankAllHits = len(uniqueRanking(rankAll))
	if err := s.writeRanking(ctx, 0, rankAll, now); err != nil {
		return stats, err
	}

	rankWeek, err := s.NCM.ListenRanking(ctx, 1, 0, 100)
	if err != nil {
		return stats, fmt.Errorf("拉取周听歌排行失败: %w", err)
	}
	stats.RankWeekHits = len(uniqueRanking(rankWeek))
	if err := s.writeRanking(ctx, 1, rankWeek, now); err != nil {
		return stats, err
	}

	history, err := s.NCM.UserHistory(ctx, 300)
	if err != nil {
		return stats, fmt.Errorf("拉取最近播放失败: %w", err)
	}
	history = uniqueTracks(history)
	stats.HistoryHits = len(history)
	historyRecords := make([]store.TrackRecord, 0, len(history))
	for _, track := range history {
		historyRecords = append(historyRecords, trackRecord(track, nil, false, now))
	}
	if err := s.Store.UpsertTracks(ctx, historyRecords); err != nil {
		return stats, fmt.Errorf("写入最近播放曲目失败: %w", err)
	}
	for index, track := range history {
		if err := s.Store.UpsertHistoryRank(ctx, track.ID, index+1); err != nil {
			return stats, fmt.Errorf("写入最近播放排名失败: %w", err)
		}
	}

	if opts.WithEvidence || opts.EvidenceLimit > 0 {
		fetched, err := s.fetchEvidence(ctx, opts)
		stats.EvidenceFetched = fetched
		if err != nil {
			return stats, err
		}
	}

	summary, err := s.Store.SourceSummary(ctx)
	if err != nil {
		return stats, fmt.Errorf("汇总源歌单失败: %w", err)
	}
	stats.TotalTracks = summary.Total
	stats.PlayableTracks = summary.Playable
	stats.GrayTracks = summary.Gray
	fetchedEvidence, pendingEvidence, err := s.Store.EvidenceCoverage(ctx)
	if err != nil {
		return stats, fmt.Errorf("汇总证据覆盖失败: %w", err)
	}
	stats.EvidenceTotal = fetchedEvidence
	stats.EvidencePending = pendingEvidence

	finished := s.now().UTC().Format(time.RFC3339Nano)
	stats.FinishedAt = finished
	if err := s.Store.SetSyncMeta(ctx, "last_sync_at", finished); err != nil {
		return stats, fmt.Errorf("写入同步时间失败: %w", err)
	}
	snapshot := map[string]any{
		"playlist_id":      sourceID,
		"track_count":      stats.TotalTracks,
		"playable_count":   stats.PlayableTracks,
		"cloud_count":      stats.CloudTracks,
		"rank_all_hits":    stats.RankAllHits,
		"rank_week_hits":   stats.RankWeekHits,
		"history_hits":     stats.HistoryHits,
		"evidence_total":   stats.EvidenceTotal,
		"evidence_pending": stats.EvidencePending,
		"synced_at":        finished,
	}
	if err := s.Store.SetSyncMetaJSON(ctx, "source_playlist_snapshot", snapshot); err != nil {
		return stats, fmt.Errorf("写入源歌单快照失败: %w", err)
	}
	return stats, nil
}

func (s *Syncer) writeRanking(ctx context.Context, rankingType int, entries []ncm.RankingEntry, seenAt string) error {
	records := make([]store.TrackRecord, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.Song.ID) == "" {
			continue
		}
		records = append(records, trackRecord(entry.Song, nil, false, seenAt))
	}
	if err := s.Store.UpsertTracks(ctx, records); err != nil {
		return fmt.Errorf("写入排行曲目失败: %w", err)
	}
	for _, entry := range entries {
		if strings.TrimSpace(entry.Song.ID) == "" {
			continue
		}
		if err := s.Store.UpsertRanking(ctx, entry.Song.ID, rankingType, entry.PlayCount, entry.Score); err != nil {
			return fmt.Errorf("写入听歌排行失败: %w", err)
		}
	}
	return nil
}

func (s *Syncer) fetchEvidence(ctx context.Context, opts Options) (int, error) {
	limit := opts.EvidenceLimit
	if opts.WithEvidence && limit <= 0 {
		limit = 0
	}
	ids, err := s.Store.ListTracksNeedingEvidence(ctx, limit)
	if err != nil {
		return 0, fmt.Errorf("读取待抓证据列表失败: %w", err)
	}
	delay := opts.EvidenceDelay
	if delay <= 0 {
		delay = s.EvidenceDelay
	}
	if delay <= 0 {
		delay = defaultEvidenceDelay
	}

	fetched := 0
	for _, songID := range ids {
		if err := ctx.Err(); err != nil {
			return fetched, err
		}
		lyric, lyricErr := s.NCM.SongLyric(ctx, songID)
		comments, commentErr := s.NCM.HotComments(ctx, songID, 10)
		if lyricErr != nil && commentErr != nil {
			s.logf("证据抓取失败 %s: 歌词=%v; 热评=%v", songID, lyricErr, commentErr)
			if err := sleepContext(ctx, delay); err != nil {
				return fetched, err
			}
			continue
		}
		if lyricErr != nil {
			s.logf("歌词抓取失败 %s: %v（继续保存热评）", songID, lyricErr)
		}
		if commentErr != nil {
			s.logf("热评抓取失败 %s: %v（继续保存歌词）", songID, commentErr)
		}
		record := evidenceRecord(songID, lyric, comments, s.now())
		if err := s.Store.UpsertEvidence(ctx, record); err != nil {
			return fetched, fmt.Errorf("写入曲目证据 %s 失败: %w", songID, err)
		}
		fetched++
		if err := sleepContext(ctx, delay); err != nil {
			return fetched, err
		}
	}
	return fetched, nil
}

func evidenceRecord(songID string, lyric *ncm.Lyric, comments []ncm.HotComment, at time.Time) store.EvidenceRecord {
	record := store.EvidenceRecord{
		SongID:        songID,
		EvidenceLevel: evidenceLevel(lyric, comments),
		FetchedAt:     at.UTC().Format(time.RFC3339Nano),
	}
	if lyric != nil {
		record.LyricText = lyric.Lyric
		record.TransLyric = lyric.TransLyric
		record.PureMusic = lyric.PureMusic
		record.NoLyric = lyric.NoLyric
	}
	if comments == nil {
		comments = []ncm.HotComment{}
	}
	if data, err := json.Marshal(comments); err == nil {
		record.HotCommentsJSON = string(data)
	} else {
		record.HotCommentsJSON = "[]"
	}
	return record
}

func evidenceLevel(lyric *ncm.Lyric, comments []ncm.HotComment) string {
	hasLyric := lyric != nil && strings.TrimSpace(lyric.Lyric) != ""
	hasTrans := lyric != nil && strings.TrimSpace(lyric.TransLyric) != ""
	hasComments := len(comments) > 0
	if (hasLyric || hasTrans) && hasComments {
		return "rich"
	}
	if hasLyric || hasTrans || hasComments || (lyric != nil && (lyric.NoLyric || lyric.PureMusic)) {
		return "partial"
	}
	return "metadata_only"
}

func trackRecord(track ncm.Track, position *int, forceCloud bool, seenAt string) store.TrackRecord {
	return store.TrackRecord{
		SongID:         track.ID,
		OriginalID:     track.OriginalID,
		Title:          track.Name,
		ArtistsJSON:    track.ArtistsJSON(),
		Album:          track.AlbumName(),
		DurationMS:     track.Duration,
		IsCloud:        forceCloud || track.PrivateCloudSong,
		PlayFlag:       track.PlayFlag,
		Visible:        track.Visible,
		VIPFlag:        track.VIPFlag,
		Liked:          track.Liked,
		SourcePosition: position,
		FirstSeenAt:    seenAt,
		LastSeenAt:     seenAt,
	}
}

func uniqueTracks(tracks []ncm.Track) []ncm.Track {
	seen := map[string]bool{}
	out := make([]ncm.Track, 0, len(tracks))
	for _, track := range tracks {
		if strings.TrimSpace(track.ID) == "" || seen[track.ID] {
			continue
		}
		seen[track.ID] = true
		out = append(out, track)
	}
	return out
}

func uniqueRanking(entries []ncm.RankingEntry) []ncm.RankingEntry {
	seen := map[string]bool{}
	out := make([]ncm.RankingEntry, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.Song.ID) == "" || seen[entry.Song.ID] {
			continue
		}
		seen[entry.Song.ID] = true
		out = append(out, entry)
	}
	return out
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Syncer) logf(format string, args ...any) {
	if s.Log == nil {
		return
	}
	fmt.Fprintf(s.Log, format+"\n", args...)
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

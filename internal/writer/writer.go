package writer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Lip-Z/motes/internal/ncm"
	"github.com/Lip-Z/motes/internal/store"
)

// 网易云歌单名实测上限约 58 字节，留 2 字节余量。
const maxPlaylistNameBytes = 56

type NCM interface {
	PlaylistGet(ctx context.Context, playlistID string) (*ncm.Playlist, error)
	PlaylistTracksAll(ctx context.Context, playlistID string) ([]ncm.Track, error)
	PlaylistsCreated(ctx context.Context, limit, offset int) (*ncm.PlaylistsPage, error)
	CreatePlaylist(ctx context.Context, name string) (*ncm.CreatedPlaylist, error)
	AddTracks(ctx context.Context, playlistID string, songIDs []string) error
	RemoveTracks(ctx context.Context, playlistID string, songIDs []string) error
	ReorderTracks(ctx context.Context, playlistID string, trackIDs []string) error
	UpdatePlaylistName(ctx context.Context, playlistID, name string) error
	UpdatePlaylistDesc(ctx context.Context, playlistID, desc string) error
}

type Writer struct {
	Store            *store.DB
	NCM              NCM
	SourcePlaylistID string
	TargetPlaylistID string
	TargetNamePrefix string
	SnapshotDir      string
	CooldownDays     int
	Now              func() time.Time
	Log              io.Writer
}

type Options struct {
	SetlistID        int64
	TargetPlaylistID string
	Create           bool
	Confirm          bool
	CooldownDays     int
}

type Plan struct {
	SetlistID         int64  `json:"setlist_id"`
	Operation         string `json:"operation"`
	TargetPlaylistID  string `json:"target_playlist_id"`
	TargetPlaylist    string `json:"target_playlist_name"`
	CurrentTrackCount int    `json:"current_track_count"`
	RemoveCount       int    `json:"remove_count"`
	AddCount          int    `json:"add_count"`
	NewTitle          string `json:"new_title"`
	Description       string `json:"description_preview"`
	SnapshotPath      string `json:"snapshot_path,omitempty"`
}

type snapshotTrack struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Artists []string `json:"artists"`
	Album   string   `json:"album"`
}

type snapshotFile struct {
	CreatedAt        string          `json:"created_at"`
	Operation        string          `json:"operation"`
	SetlistID        int64           `json:"setlist_id"`
	TargetPlaylistID string          `json:"target_playlist_id"`
	TargetName       string          `json:"target_name"`
	NewTitle         string          `json:"new_title"`
	Description      string          `json:"description"`
	PreviousTracks   []snapshotTrack `json:"previous_tracks"`
	NewOrder         []string        `json:"new_order"`
}

func (w *Writer) Run(ctx context.Context, opts Options) (*Plan, error) {
	if w == nil || w.Store == nil {
		return nil, fmt.Errorf("写入器未绑定数据库")
	}
	if w.NCM == nil {
		return nil, fmt.Errorf("写入器未绑定 ncm 客户端")
	}
	setlist, err := w.resolveSetlist(ctx, opts.SetlistID)
	if err != nil {
		return nil, err
	}
	ids, err := setlistOrder(setlist)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSpace(w.TargetNamePrefix)
	if prefix == "" {
		prefix = "Motes"
	}
	title := ensurePrefix(setlist.DisplayTitle(), prefix)
	if title == "" {
		return nil, fmt.Errorf("setlist 标题为空")
	}
	if err := validatePlaylistName(title); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("setlist 没有曲目，拒绝写入")
	}
	if err := w.verifyPlayable(ctx, ids); err != nil {
		return nil, err
	}

	operation := "refresh"
	if opts.Create {
		operation = "create"
	}
	plan := &Plan{
		SetlistID:   setlist.ID,
		Operation:   operation,
		AddCount:    len(ids),
		NewTitle:    title,
		Description: setlist.Description,
	}
	if opts.Create {
		if !opts.Confirm {
			return plan, nil
		}
		return w.executeCreate(ctx, setlist, ids, title, plan, opts)
	}

	targetID := strings.TrimSpace(opts.TargetPlaylistID)
	if targetID == "" {
		targetID = strings.TrimSpace(w.TargetPlaylistID)
	}
	playlist, current, err := w.verifyRefreshTarget(ctx, targetID, prefix)
	if err != nil {
		return nil, err
	}
	plan.TargetPlaylistID = strings.TrimSpace(targetID)
	plan.TargetPlaylist = playlist.Name
	plan.CurrentTrackCount = len(current)
	plan.RemoveCount = len(current)
	if !opts.Confirm {
		return plan, nil
	}
	return w.executeRefresh(ctx, setlist, ids, title, playlist, current, plan, opts)
}

func (w *Writer) resolveSetlist(ctx context.Context, id int64) (*store.Setlist, error) {
	if id > 0 {
		setlist, err := w.Store.GetSetlist(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("读取 setlist #%d 失败: %w", id, err)
		}
		return setlist, nil
	}
	setlist, err := w.Store.GetLatestSetlist(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取最新 setlist 失败，请先运行 curate: %w", err)
	}
	return setlist, nil
}

// verifyPlayable 拒绝写入已变灰、已下架或不在本地曲库中的曲目。
func (w *Writer) verifyPlayable(ctx context.Context, ids []string) error {
	for _, id := range ids {
		track, err := w.Store.GetTrack(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("setlist 中的曲目 %s 不在本地曲库，请先运行 sync", id)
		}
		if err != nil {
			return fmt.Errorf("读取曲目 %s 失败: %w", id, err)
		}
		if !track.Playable() {
			return fmt.Errorf("曲目 %s（%s）当前不可播，拒绝写入；请先 sync，或重新 curate 生成草稿", id, track.Title)
		}
	}
	return nil
}

func setlistOrder(setlist *store.Setlist) ([]string, error) {
	if setlist == nil || len(setlist.Items) == 0 {
		return nil, fmt.Errorf("setlist 没有曲目")
	}
	items := append([]store.SetlistItem(nil), setlist.Items...)
	seen := map[string]bool{}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		id := strings.TrimSpace(item.SongID)
		if id == "" {
			return nil, fmt.Errorf("setlist 中存在空 song_id")
		}
		if seen[id] {
			return nil, fmt.Errorf("setlist 中存在重复 song_id: %s", id)
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

// verifyRefreshTarget 执行刷新模式的前三重护栏，并读取当前歌曲。
func (w *Writer) verifyRefreshTarget(ctx context.Context, targetID, prefix string) (*ncm.Playlist, []ncm.Track, error) {
	targetID = strings.TrimSpace(targetID)
	sourceID := strings.TrimSpace(w.SourcePlaylistID)
	if targetID == "" {
		return nil, nil, fmt.Errorf("护栏 1/4 阻断：目标歌单 ID 为空")
	}
	if sourceID != "" && targetID == sourceID {
		return nil, nil, fmt.Errorf("护栏 1/4 阻断：目标歌单不能等于源歌单（%s）", targetID)
	}
	playlist, err := w.findCreatedPlaylist(ctx, targetID)
	if err != nil {
		return nil, nil, err
	}
	if playlist.SpecialType == 5 {
		return nil, nil, fmt.Errorf("护栏 2/4 阻断：目标 %s 是红心歌单，拒绝刷新", targetID)
	}
	detail, err := w.NCM.PlaylistGet(ctx, targetID)
	if err != nil {
		return nil, nil, fmt.Errorf("读取目标歌单详情失败: %w", err)
	}
	if !strings.Contains(strings.TrimSpace(detail.Name), prefix) {
		return nil, nil, fmt.Errorf("护栏 3/4 阻断：目标歌单名称 %q 不含前缀 %q", detail.Name, prefix)
	}
	current, err := w.NCM.PlaylistTracksAll(ctx, targetID)
	if err != nil {
		return nil, nil, fmt.Errorf("读取目标歌单曲目失败: %w", err)
	}
	return detail, current, nil
}

func (w *Writer) findCreatedPlaylist(ctx context.Context, targetID string) (*ncm.Playlist, error) {
	const pageSize = 100
	for pageIndex := 0; pageIndex < 100; pageIndex++ {
		offset := pageIndex * pageSize
		page, err := w.NCM.PlaylistsCreated(ctx, pageSize, offset)
		if err != nil {
			return nil, fmt.Errorf("核验目标歌单失败: %w", err)
		}
		if page == nil {
			break
		}
		for index := range page.Records {
			if strings.TrimSpace(page.Records[index].ID) == targetID {
				record := page.Records[index]
				return &record, nil
			}
		}
		if len(page.Records) < pageSize {
			break
		}
		if page.RecordCount > 0 && offset+len(page.Records) >= page.RecordCount {
			break
		}
	}
	return nil, fmt.Errorf("护栏 2/4 阻断：目标歌单 %s 不在当前账号创建的歌单列表中", targetID)
}

func (w *Writer) executeRefresh(ctx context.Context, setlist *store.Setlist,
	ids []string, title string, playlist *ncm.Playlist, current []ncm.Track, plan *Plan, opts Options) (*Plan, error) {
	snapshotPath, err := w.saveSnapshot(plan.Operation, setlist, title, playlist.ID, playlist.Name, current, ids)
	if err != nil {
		return nil, err
	}
	plan.SnapshotPath = snapshotPath
	started := w.now()
	run := store.ApplyRunRecord{
		SetlistID:        &setlist.ID,
		TargetPlaylistID: playlist.ID,
		Operation:        plan.Operation,
		Status:           "failed",
		AddedCount:       len(ids),
		RemovedCount:     len(current),
		StartedAt:        started,
	}
	details := map[string]any{
		"snapshot_path":  snapshotPath,
		"target_name":    playlist.Name,
		"new_title":      title,
		"expected_order": ids,
	}
	detailsJSON, _ := json.Marshal(details)
	run.DetailsJSON = string(detailsJSON)

	finishFailed := func(cause error) error {
		run.Error = cause.Error()
		run.FinishedAt = w.now()
		if _, recordErr := w.Store.RecordApplyRun(ctx, run); recordErr != nil {
			w.logf("记录失败 apply_run 失败: %v", recordErr)
		}
		return cause
	}

	if len(current) > 0 {
		removeIDs := make([]string, 0, len(current))
		for _, track := range current {
			if strings.TrimSpace(track.ID) != "" {
				removeIDs = append(removeIDs, track.ID)
			}
		}
		if err := w.NCM.RemoveTracks(ctx, playlist.ID, removeIDs); err != nil {
			return nil, finishFailed(fmt.Errorf("清空目标歌单失败: %w", err))
		}
	}
	if err := w.NCM.AddTracks(ctx, playlist.ID, ids); err != nil {
		return nil, finishFailed(fmt.Errorf("写入目标歌单失败: %w", err))
	}
	if err := w.NCM.ReorderTracks(ctx, playlist.ID, ids); err != nil {
		return nil, finishFailed(fmt.Errorf("精确重排失败: %w", err))
	}
	if err := w.NCM.UpdatePlaylistName(ctx, playlist.ID, title); err != nil {
		return nil, finishFailed(fmt.Errorf("更新歌单标题失败: %w", err))
	}
	if err := w.NCM.UpdatePlaylistDesc(ctx, playlist.ID, setlist.Description); err != nil {
		return nil, finishFailed(fmt.Errorf("更新歌单简介失败: %w", err))
	}
	if err := w.verifyReadback(ctx, playlist.ID, title, ids); err != nil {
		return nil, finishFailed(err)
	}

	finished := w.now()
	if err := w.Store.MarkSetlistApplied(ctx, setlist.ID, finished); err != nil {
		return nil, fmt.Errorf("歌单已写入成功，但标记 setlist 应用状态失败: %w", err)
	}
	run.Status = "success"
	run.Error = ""
	run.FinishedAt = finished
	if _, err := w.Store.RecordApplyRun(ctx, run); err != nil {
		return nil, fmt.Errorf("歌单已写入成功，但记录 apply_run 失败: %w", err)
	}
	days := w.cooldownDays(opts)
	if err := w.Store.RecordServedTracksWithCooldown(ctx, ids, finished, days); err != nil {
		return nil, fmt.Errorf("歌单已写入成功，但更新曝光账本失败: %w", err)
	}
	return plan, nil
}

func (w *Writer) executeCreate(ctx context.Context, setlist *store.Setlist,
	ids []string, title string, plan *Plan, opts Options) (*Plan, error) {
	snapshotPath, err := w.saveSnapshot("create", setlist, title, "", "", nil, ids)
	if err != nil {
		return nil, err
	}
	plan.SnapshotPath = snapshotPath
	started := w.now()
	run := store.ApplyRunRecord{
		SetlistID:   &setlist.ID,
		Operation:   "create",
		Status:      "failed",
		AddedCount:  len(ids),
		StartedAt:   started,
		DetailsJSON: `{}`,
	}
	details := map[string]any{
		"snapshot_path":  snapshotPath,
		"new_title":      title,
		"expected_order": ids,
	}
	if detailsJSON, err := json.Marshal(details); err == nil {
		run.DetailsJSON = string(detailsJSON)
	}
	finishFailed := func(cause error) error {
		run.Error = cause.Error()
		run.FinishedAt = w.now()
		if _, recordErr := w.Store.RecordApplyRun(ctx, run); recordErr != nil {
			w.logf("记录失败 apply_run 失败: %v", recordErr)
		}
		return cause
	}
	created, err := w.NCM.CreatePlaylist(ctx, title)
	if err != nil {
		return nil, finishFailed(fmt.Errorf("新建歌单失败: %w", err))
	}
	targetID := strings.TrimSpace(created.ID)
	if targetID == "" {
		return nil, finishFailed(fmt.Errorf("新建歌单成功但未返回歌单 ID"))
	}
	plan.TargetPlaylistID = targetID
	plan.TargetPlaylist = title
	run.TargetPlaylistID = targetID
	if err := w.NCM.AddTracks(ctx, targetID, ids); err != nil {
		return nil, finishFailed(fmt.Errorf("写入新歌单失败: %w", err))
	}
	if err := w.NCM.ReorderTracks(ctx, targetID, ids); err != nil {
		return nil, finishFailed(fmt.Errorf("新歌单精确重排失败: %w", err))
	}
	if err := w.NCM.UpdatePlaylistName(ctx, targetID, title); err != nil {
		return nil, finishFailed(fmt.Errorf("更新新歌单标题失败: %w", err))
	}
	if err := w.NCM.UpdatePlaylistDesc(ctx, targetID, setlist.Description); err != nil {
		return nil, finishFailed(fmt.Errorf("更新新歌单简介失败: %w", err))
	}
	if err := w.verifyReadback(ctx, targetID, title, ids); err != nil {
		return nil, finishFailed(err)
	}
	finished := w.now()
	if err := w.Store.MarkSetlistApplied(ctx, setlist.ID, finished); err != nil {
		return nil, fmt.Errorf("新歌单已写入成功，但标记 setlist 应用状态失败: %w", err)
	}
	run.Status = "success"
	run.Error = ""
	run.FinishedAt = finished
	run.AddedCount = len(ids)
	run.TargetPlaylistID = targetID
	if _, err := w.Store.RecordApplyRun(ctx, run); err != nil {
		return nil, fmt.Errorf("新歌单已写入成功，但记录 apply_run 失败: %w", err)
	}
	if err := w.Store.RecordServedTracksWithCooldown(ctx, ids, finished, w.cooldownDays(opts)); err != nil {
		return nil, fmt.Errorf("新歌单已写入成功，但更新曝光账本失败: %w", err)
	}
	return plan, nil
}

func (w *Writer) verifyReadback(ctx context.Context, playlistID, title string, expected []string) error {
	tracks, err := w.NCM.PlaylistTracksAll(ctx, playlistID)
	if err != nil {
		return fmt.Errorf("读回歌单曲目失败: %w", err)
	}
	if len(tracks) != len(expected) {
		return fmt.Errorf("读回校验失败：期望 %d 首，实际 %d 首", len(expected), len(tracks))
	}
	for index, track := range tracks {
		if strings.TrimSpace(track.ID) != expected[index] {
			return fmt.Errorf("读回校验失败：第 %d 首期望 %s，实际 %s", index+1, expected[index], track.ID)
		}
	}
	playlist, err := w.NCM.PlaylistGet(ctx, playlistID)
	if err != nil {
		return fmt.Errorf("读回歌单详情失败: %w", err)
	}
	prefix := strings.TrimSpace(w.TargetNamePrefix)
	if prefix != "" && !strings.Contains(strings.TrimSpace(playlist.Name), prefix) {
		return fmt.Errorf("读回校验失败：歌单名称 %q 不含前缀 %q", playlist.Name, prefix)
	}
	if got := strings.TrimSpace(playlist.Name); got != strings.TrimSpace(title) {
		return fmt.Errorf("读回校验失败：歌单标题期望 %q，实际 %q", title, playlist.Name)
	}
	return nil
}

func (w *Writer) saveSnapshot(operation string, setlist *store.Setlist, title, targetID, targetName string,
	previous []ncm.Track, ids []string) (string, error) {
	dir := strings.TrimSpace(w.SnapshotDir)
	if dir == "" {
		dir = filepath.Join("data", "apply-snapshots")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("创建快照目录失败: %w", err)
	}
	now := w.now()
	previousTracks := make([]snapshotTrack, 0, len(previous))
	for _, track := range previous {
		previousTracks = append(previousTracks, snapshotTrack{
			ID:      track.ID,
			Name:    track.Name,
			Artists: track.ArtistNames(),
			Album:   track.AlbumName(),
		})
	}
	payload, err := json.MarshalIndent(snapshotFile{
		CreatedAt:        now.UTC().Format(time.RFC3339Nano),
		Operation:        operation,
		SetlistID:        setlist.ID,
		TargetPlaylistID: targetID,
		TargetName:       targetName,
		NewTitle:         title,
		Description:      setlist.Description,
		PreviousTracks:   previousTracks,
		NewOrder:         ids,
	}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("序列化写前快照失败: %w", err)
	}
	name := fmt.Sprintf("%s-%d.json", now.UTC().Format("20060102T150405.000000000Z"), setlist.ID)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		return "", fmt.Errorf("写入写前快照失败: %w", err)
	}
	return path, nil
}

func (w *Writer) cooldownDays(opts Options) int {
	days := opts.CooldownDays
	if days < 0 {
		days = w.CooldownDays
	}
	if days < 0 {
		days = 14
	}
	return days
}

func ensurePrefix(title, prefix string) string {
	title = strings.TrimSpace(title)
	prefix = strings.TrimSpace(prefix)
	if prefix == "" || strings.Contains(title, prefix) {
		return title
	}
	return prefix + " · " + title
}

func validatePlaylistName(title string) error {
	if size := len([]byte(title)); size > maxPlaylistNameBytes {
		return fmt.Errorf("标题过长：%d 字节（网易云歌单名上限约 %d 字节），请缩短后再写入", size, maxPlaylistNameBytes)
	}
	return nil
}

func (w *Writer) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Writer) logf(format string, args ...any) {
	if w.Log == nil {
		return
	}
	fmt.Fprintf(w.Log, format+"\n", args...)
}

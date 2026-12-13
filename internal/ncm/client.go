package ncm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

const trackPageSize = 200

type Client struct {
	runner Runner
}

func NewClient(runner Runner) *Client {
	return &Client{runner: runner}
}

type APIError struct {
	Command string
	Code    int
	SubCode string
	Message string
	Output  string
}

func (e *APIError) Error() string {
	message := strings.TrimSpace(e.Message)
	if message == "" {
		message = "服务端返回非成功状态"
	}
	base := fmt.Sprintf("ncm-cli %s 返回 code=%d: %s", e.Command, e.Code, message)
	if strings.TrimSpace(e.SubCode) != "" && e.SubCode != "null" {
		base += " subCode=" + e.SubCode
	}
	if strings.TrimSpace(e.Output) != "" {
		base += "\n输出: " + e.Output
	}
	return base
}

type envelope struct {
	Code    int             `json:"code"`
	SubCode json.RawMessage `json:"subCode"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (c *Client) LoginCheck(ctx context.Context) (*LoginStatus, error) {
	stdout, stderr, runErr := c.invoke(ctx, "login", "--check")
	raw, parseErr := extractJSONObject(stdout)
	if parseErr != nil {
		return nil, commandError([]string{"login", "--check"}, stdout, stderr, runErr, parseErr)
	}
	var status LoginStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, fmt.Errorf("解析 login --check 响应失败: %w", err)
	}
	return &status, nil
}

func (c *Client) PlaylistsCreated(ctx context.Context, limit, offset int) (*PlaylistsPage, error) {
	if limit <= 0 {
		limit = 50
	}
	var page PlaylistsPage
	if err := c.call(ctx, &page, "playlist", "created", "--limit", strconv.Itoa(limit), "--offset", strconv.Itoa(offset)); err != nil {
		return nil, err
	}
	return &page, nil
}

func (c *Client) PlaylistGet(ctx context.Context, playlistID string) (*Playlist, error) {
	var playlist Playlist
	if err := c.call(ctx, &playlist, "playlist", "get", "--playlistId", playlistID); err != nil {
		return nil, err
	}
	return &playlist, nil
}

func (c *Client) PlaylistTracksPage(ctx context.Context, playlistID string, limit, offset int) ([]Track, error) {
	var tracks []Track
	if err := c.call(ctx, &tracks,
		"playlist", "tracks",
		"--playlistId", playlistID,
		"--limit", strconv.Itoa(limit),
		"--offset", strconv.Itoa(offset),
	); err != nil {
		return nil, err
	}
	return tracks, nil
}

func (c *Client) PlaylistTracksAll(ctx context.Context, playlistID string) ([]Track, error) {
	offset := 0
	seen := map[string]bool{}
	var all []Track
	for {
		batch, err := c.PlaylistTracksPage(ctx, playlistID, trackPageSize, offset)
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		newTracks := 0
		for _, track := range batch {
			if track.ID == "" || seen[track.ID] {
				continue
			}
			seen[track.ID] = true
			newTracks++
			all = append(all, track)
		}
		if newTracks == 0 {
			return nil, fmt.Errorf("playlist tracks 分页未推进（offset=%d，本页 %d 首均重复），已停止以避免死循环", offset, len(batch))
		}
		offset += len(batch)
		if len(batch) < trackPageSize {
			break
		}
	}
	return all, nil
}

func (c *Client) CloudTracksAll(ctx context.Context) ([]Track, error) {
	cursor := ""
	seenCursors := map[string]bool{}
	seenTracks := map[string]bool{}
	var all []Track

	for {
		args := []string{"cloud", "list", "--limit", "100"}
		if cursor != "" {
			args = append(args, "--cursor", cursor)
		}
		var page CloudPage
		if err := c.call(ctx, &page, args...); err != nil {
			return nil, err
		}
		for _, track := range page.List {
			if track.ID == "" || seenTracks[track.ID] {
				continue
			}
			seenTracks[track.ID] = true
			all = append(all, track)
		}
		if !page.HasMore || strings.TrimSpace(page.Cursor) == "" || len(page.List) == 0 {
			break
		}
		next := strings.TrimSpace(page.Cursor)
		if next == cursor || seenCursors[next] {
			return all, fmt.Errorf("cloud list 游标未推进或出现循环（%q），已停止以避免死循环", next)
		}
		seenCursors[next] = true
		cursor = next
	}
	return all, nil
}

func (c *Client) UserHistory(ctx context.Context, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = 300
	}
	var data struct {
		SongListVo []Track `json:"songListVo"`
	}
	if err := c.call(ctx, &data, "user", "history", "--limit", strconv.Itoa(limit)); err != nil {
		return nil, err
	}
	return data.SongListVo, nil
}

func (c *Client) ListenRanking(ctx context.Context, rankingType, offset, limit int) ([]RankingEntry, error) {
	if rankingType != 0 && rankingType != 1 {
		return nil, fmt.Errorf("listen-ranking type 只能是 0（总排行）或 1（周排行）")
	}
	if limit <= 0 {
		limit = 100
	}
	var entries []RankingEntry
	if err := c.call(ctx, &entries,
		"user", "listen-ranking",
		"--type", strconv.Itoa(rankingType),
		"--offset", strconv.Itoa(offset),
		"--limit", strconv.Itoa(limit),
	); err != nil {
		return nil, err
	}
	return entries, nil
}

func (c *Client) SongLyric(ctx context.Context, songID string) (*Lyric, error) {
	var lyric Lyric
	if err := c.call(ctx, &lyric, "song", "lyric", "--songId", songID); err != nil {
		return nil, err
	}
	return &lyric, nil
}

func (c *Client) HotComments(ctx context.Context, songID string, limit int) ([]HotComment, error) {
	if limit <= 0 {
		limit = 10
	}
	var page HotCommentsPage
	if err := c.call(ctx, &page,
		"comment", "list-hot",
		"--type", "song",
		"--resourceId", songID,
		"--limit", strconv.Itoa(limit),
		"--offset", "0",
	); err != nil {
		return nil, err
	}
	return page.Records, nil
}

func (c *Client) CreatePlaylist(ctx context.Context, name string) (*CreatedPlaylist, error) {
	var created CreatedPlaylist
	if err := c.call(ctx, &created, "playlist", "create", "--playlistName", name); err != nil {
		return nil, err
	}
	return &created, nil
}

func (c *Client) AddTracks(ctx context.Context, playlistID string, songIDs []string) error {
	ids, err := marshalIDList(songIDs)
	if err != nil {
		return err
	}
	return c.call(ctx, nil, "playlist", "add", "--playlistId", playlistID, "--songIdList", ids)
}

func (c *Client) RemoveTracks(ctx context.Context, playlistID string, songIDs []string) error {
	const batchSize = 500
	for start := 0; start < len(songIDs); start += batchSize {
		end := start + batchSize
		if end > len(songIDs) {
			end = len(songIDs)
		}
		ids, err := marshalIDList(songIDs[start:end])
		if err != nil {
			return err
		}
		if err := c.call(ctx, nil, "playlist", "remove", "--playlistId", playlistID, "--songIdList", ids); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) ReorderTracks(ctx context.Context, playlistID string, trackIDs []string) error {
	ids, err := marshalIDList(trackIDs)
	if err != nil {
		return err
	}
	return c.call(ctx, nil, "playlist", "reorder", "--playlistId", playlistID, "--trackIds", ids)
}

func (c *Client) UpdatePlaylistName(ctx context.Context, playlistID, name string) error {
	return c.call(ctx, nil, "playlist", "updateName", "--playlistId", playlistID, "--name", name)
}

func (c *Client) UpdatePlaylistDesc(ctx context.Context, playlistID, desc string) error {
	return c.call(ctx, nil, "playlist", "updateDesc", "--playlistId", playlistID, "--desc", desc)
}

func marshalIDList(ids []string) (string, error) {
	if ids == nil {
		ids = []string{}
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return "", fmt.Errorf("序列化歌曲 ID 列表失败: %w", err)
	}
	return string(data), nil
}

func (c *Client) call(ctx context.Context, data any, args ...string) error {
	stdout, stderr, runErr := c.invoke(ctx, args...)
	raw, parseErr := extractJSONObject(stdout)
	if parseErr != nil {
		return commandError(args, stdout, stderr, runErr, parseErr)
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("解析 ncm-cli JSON 响应失败: %w", err)
	}
	if env.Code != 200 {
		return &APIError{
			Command: strings.Join(args, " "),
			Code:    env.Code,
			SubCode: string(env.SubCode),
			Message: env.Message,
			Output:  truncate(strings.TrimSpace(string(stdout)), 4096),
		}
	}
	if data == nil {
		return nil
	}
	if len(env.Data) == 0 || string(bytes.TrimSpace(env.Data)) == "null" {
		return nil
	}
	if err := json.Unmarshal(env.Data, data); err != nil {
		return fmt.Errorf("解析 ncm-cli data 字段失败: %w", err)
	}
	return nil
}

func (c *Client) invoke(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if c == nil || c.runner == nil {
		return nil, nil, fmt.Errorf("ncm-cli runner 未初始化")
	}
	return c.runner.Run(ctx, args...)
}

func extractJSONObject(raw []byte) (json.RawMessage, error) {
	text := strings.TrimPrefix(string(raw), "\ufeff")
	for i := 0; i < len(text); i++ {
		if text[i] != '{' {
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(text[i:]))
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			continue
		}
		trimmed := bytes.TrimSpace(value)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			return value, nil
		}
	}
	return nil, fmt.Errorf("stdout 中没有可解析的 JSON 对象")
}

func commandError(args []string, stdout, stderr []byte, runErr, parseErr error) error {
	parts := []string{fmt.Sprintf("ncm-cli %s 执行失败", strings.Join(args, " "))}
	if runErr != nil {
		parts = append(parts, runErr.Error())
	}
	if parseErr != nil {
		parts = append(parts, parseErr.Error())
	}
	if text := strings.TrimSpace(string(stdout)); text != "" {
		parts = append(parts, "stdout: "+truncate(text, 4096))
	}
	if text := strings.TrimSpace(string(stderr)); text != "" {
		parts = append(parts, "stderr: "+truncate(text, 4096))
	}
	return fmt.Errorf("%s", strings.Join(parts, "\n"))
}

func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[:limit] + "...(已截断)"
}

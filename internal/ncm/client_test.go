package ncm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

type fakeReply struct {
	stdout string
	stderr string
	err    error
}

type scriptedRunner struct {
	replies []fakeReply
	calls   [][]string
}

func (r *scriptedRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	r.calls = append(r.calls, append([]string(nil), args...))
	if len(r.replies) == 0 {
		return nil, nil, fmt.Errorf("unexpected ncm-cli call: %v", args)
	}
	reply := r.replies[0]
	r.replies = r.replies[1:]
	return []byte(reply.stdout), []byte(reply.stderr), reply.err
}

func okData(t *testing.T, data any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"code": 200, "subCode": nil, "message": nil, "data": data})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func track(id string) Track {
	return Track{
		ID:         id,
		OriginalID: 100,
		Name:       "song-" + id,
		Duration:   180000,
		PlayFlag:   true,
		Visible:    true,
		Album:      Album{ID: "album", Name: "album-name"},
		Artists:    []Artist{{ID: "artist", Name: "artist-name"}},
	}
}

func TestPlaylistTracksAllPaginatesAndDeduplicates(t *testing.T) {
	page1 := make([]Track, 0, trackPageSize)
	for i := 0; i < trackPageSize; i++ {
		page1 = append(page1, track(fmt.Sprintf("s%03d", i)))
	}
	page2 := []Track{track("s199"), track("s200")}
	runner := &scriptedRunner{replies: []fakeReply{
		{stdout: okData(t, page1)},
		{stdout: okData(t, page2)},
	}}
	client := NewClient(runner)

	tracks, err := client.PlaylistTracksAll(context.Background(), "enc-playlist")
	if err != nil {
		t.Fatalf("PlaylistTracksAll: %v", err)
	}
	if len(tracks) != 201 {
		t.Fatalf("len(tracks) = %d, want 201", len(tracks))
	}
	if len(runner.calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(runner.calls))
	}
	wantFirst := []string{"playlist", "tracks", "--playlistId", "enc-playlist", "--limit", "200", "--offset", "0"}
	if strings.Join(runner.calls[0], "|") != strings.Join(wantFirst, "|") {
		t.Fatalf("first call = %#v", runner.calls[0])
	}
	if runner.calls[1][len(runner.calls[1])-1] != "200" {
		t.Fatalf("second offset call = %#v", runner.calls[1])
	}
}

func TestPlaylistTracksAllRejectsStalledPagination(t *testing.T) {
	page := make([]Track, 0, trackPageSize)
	for i := 0; i < trackPageSize; i++ {
		page = append(page, track(fmt.Sprintf("s%03d", i)))
	}
	runner := &scriptedRunner{replies: []fakeReply{
		{stdout: okData(t, page)},
		{stdout: okData(t, page)},
	}}

	_, err := NewClient(runner).PlaylistTracksAll(context.Background(), "loop-playlist")
	if err == nil || !strings.Contains(err.Error(), "分页未推进") {
		t.Fatalf("expected stalled pagination error, got %v", err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(runner.calls))
	}
}

func TestCloudTracksAllFollowsCursorAndStopsOnEmpty(t *testing.T) {
	runner := &scriptedRunner{replies: []fakeReply{
		{stdout: okData(t, CloudPage{List: []Track{track("c1"), track("c2")}, Cursor: "cursor-1", HasMore: true})},
		{stdout: okData(t, CloudPage{List: []Track{track("c3")}, Cursor: "cursor-2", HasMore: true})},
		{stdout: okData(t, CloudPage{List: []Track{}, Cursor: "cursor-3", HasMore: true})},
	}}
	client := NewClient(runner)

	tracks, err := client.CloudTracksAll(context.Background())
	if err != nil {
		t.Fatalf("CloudTracksAll: %v", err)
	}
	if len(tracks) != 3 {
		t.Fatalf("len(tracks) = %d, want 3", len(tracks))
	}
	if len(runner.calls) != 3 {
		t.Fatalf("calls = %d, want 3", len(runner.calls))
	}
	if !containsPair(runner.calls[1], "--cursor", "cursor-1") {
		t.Fatalf("second call missing cursor-1: %#v", runner.calls[1])
	}
	if !containsPair(runner.calls[2], "--cursor", "cursor-2") {
		t.Fatalf("third call missing cursor-2: %#v", runner.calls[2])
	}
}

func TestCloudTracksAllRejectsRepeatedCursor(t *testing.T) {
	runner := &scriptedRunner{replies: []fakeReply{
		{stdout: okData(t, CloudPage{List: []Track{track("c1")}, Cursor: "cursor-1", HasMore: true})},
		{stdout: okData(t, CloudPage{List: []Track{track("c2")}, Cursor: "cursor-1", HasMore: true})},
	}}
	client := NewClient(runner)

	_, err := client.CloudTracksAll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "游标") {
		t.Fatalf("expected cursor loop error, got %v", err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(runner.calls))
	}
}

func TestUserHistoryAndListenRankingParsing(t *testing.T) {
	runner := &scriptedRunner{replies: []fakeReply{
		{stdout: okData(t, map[string]any{"songListVo": []Track{track("h1"), track("h2")}})},
		{stdout: okData(t, []RankingEntry{{PlayCount: 129, Score: 100, Song: track("r1")}})},
	}}
	client := NewClient(runner)

	history, err := client.UserHistory(context.Background(), 300)
	if err != nil {
		t.Fatalf("UserHistory: %v", err)
	}
	if len(history) != 2 || history[1].ID != "h2" {
		t.Fatalf("history = %#v", history)
	}
	ranking, err := client.ListenRanking(context.Background(), 0, 0, 100)
	if err != nil {
		t.Fatalf("ListenRanking: %v", err)
	}
	if len(ranking) != 1 || ranking[0].PlayCount != 129 || ranking[0].Song.ID != "r1" {
		t.Fatalf("ranking = %#v", ranking)
	}
}

func TestWriterArgumentsPreserveJSONAndNewlines(t *testing.T) {
	runner := &scriptedRunner{replies: []fakeReply{
		{stdout: okData(t, []any{})},
		{stdout: okData(t, []any{})},
		{stdout: okData(t, nil)},
	}}
	client := NewClient(runner)

	if err := client.AddTracks(context.Background(), "pl-1", []string{"a1", "a2"}); err != nil {
		t.Fatal(err)
	}
	if err := client.ReorderTracks(context.Background(), "pl-1", []string{"r1", "r2"}); err != nil {
		t.Fatal(err)
	}
	desc := "第一行\n第二行 \"quoted\""
	if err := client.UpdatePlaylistDesc(context.Background(), "pl-1", desc); err != nil {
		t.Fatal(err)
	}

	if !containsPair(runner.calls[0], "--songIdList", `["a1","a2"]`) {
		t.Fatalf("add call = %#v", runner.calls[0])
	}
	if !containsPair(runner.calls[1], "--trackIds", `["r1","r2"]`) {
		t.Fatalf("reorder call = %#v", runner.calls[1])
	}
	if !containsPair(runner.calls[2], "--desc", desc) {
		t.Fatalf("desc call = %#v", runner.calls[2])
	}
}

func TestRemoveTracksBatchesAtFiveHundred(t *testing.T) {
	runner := &scriptedRunner{replies: []fakeReply{
		{stdout: okData(t, []any{})},
		{stdout: okData(t, []any{})},
	}}
	client := NewClient(runner)
	ids := make([]string, 0, 501)
	for i := 0; i < 501; i++ {
		ids = append(ids, fmt.Sprintf("id-%03d", i))
	}
	if err := client.RemoveTracks(context.Background(), "pl-2", ids); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(runner.calls))
	}
	first := runner.calls[0][len(runner.calls[0])-1]
	second := runner.calls[1][len(runner.calls[1])-1]
	var firstBatch, secondBatch []string
	if err := json.Unmarshal([]byte(first), &firstBatch); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(second), &secondBatch); err != nil {
		t.Fatal(err)
	}
	if len(firstBatch) != 500 || len(secondBatch) != 1 {
		t.Fatalf("batch sizes = %d/%d", len(firstBatch), len(secondBatch))
	}
}

func TestExtractJSONObjectFromNoisyStdout(t *testing.T) {
	runner := &scriptedRunner{replies: []fakeReply{{
		stdout: "提示: 正在读取\n" + okData(t, PlaylistsPage{RecordCount: 1, Records: []Playlist{{ID: "p1", Name: "liked", SpecialType: 5}}}) + "\n完成\n",
	}}}
	client := NewClient(runner)
	page, err := client.PlaylistsCreated(context.Background(), 50, 0)
	if err != nil {
		t.Fatalf("PlaylistsCreated: %v", err)
	}
	if page.RecordCount != 1 || page.Records[0].ID != "p1" {
		t.Fatalf("page = %#v", page)
	}
}

// 回归：真机 song lyric 返回的 id 是数字，romalrc/pureMusic 可能为 null。
func TestSongLyricAcceptsNumericIDAndNulls(t *testing.T) {
	runner := &scriptedRunner{replies: []fakeReply{{
		stdout: `{"code":200,"subCode":null,"message":null,"data":{"originalId":28737747,"id":0,"songId":"D1A5FDA50564B325E68B889D4AFE41D9","lyric":"[00:01.00]hello","noLyric":false,"transLyric":"你好","txtLyric":"hello","romalrc":null,"pureMusic":null}}`,
	}}}
	lyric, err := NewClient(runner).SongLyric(context.Background(), "D1A5FDA50564B325E68B889D4AFE41D9")
	if err != nil {
		t.Fatalf("SongLyric: %v", err)
	}
	if lyric.Lyric != "[00:01.00]hello" || lyric.TransLyric != "你好" || lyric.PureMusic || lyric.NoLyric {
		t.Fatalf("lyric = %#v", lyric)
	}
}

func TestLoginCheckStatus(t *testing.T) {
	runner := &scriptedRunner{replies: []fakeReply{{
		stdout: `{"success": true, "message": "已登录实名账号"}`,
	}}}
	status, err := NewClient(runner).LoginCheck(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !status.Success || status.Message != "已登录实名账号" {
		t.Fatalf("status = %#v", status)
	}
}

func TestAPIErrorCarriesMessageAndCommand(t *testing.T) {
	runner := &scriptedRunner{replies: []fakeReply{{
		stdout: `{"code": 301, "subCode": "x", "message": "not logged in", "data": null}`,
	}}}
	_, err := NewClient(runner).PlaylistTracksAll(context.Background(), "p")
	if err == nil {
		t.Fatal("expected API error")
	}
	var apiErr *APIError
	if !asAPIError(err, &apiErr) {
		t.Fatalf("error type = %T", err)
	}
	if apiErr.Code != 301 || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("err = %v", err)
	}
}

func TestAppendOutputJSONDoesNotDuplicate(t *testing.T) {
	got := appendOutputJSON([]string{"playlist", "created"})
	if strings.Join(got, " ") != "playlist created --output json" {
		t.Fatalf("args = %#v", got)
	}
	got = appendOutputJSON([]string{"playlist", "created", "--output", "json"})
	if strings.Join(got, " ") != "playlist created --output json" {
		t.Fatalf("args = %#v", got)
	}
}

func containsPair(args []string, key, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key && args[i+1] == value {
			return true
		}
	}
	return false
}

func asAPIError(err error, target **APIError) bool {
	for err != nil {
		if apiErr, ok := err.(*APIError); ok {
			*target = apiErr
			return true
		}
		type unwrapper interface{ Unwrap() error }
		wrapped, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = wrapped.Unwrap()
	}
	return false
}

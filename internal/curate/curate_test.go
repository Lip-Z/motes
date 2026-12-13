package curate

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Lip-Z/motes/internal/llm"
	"github.com/Lip-Z/motes/internal/store"
)

type fakeCurateChat struct {
	mu      sync.Mutex
	calls   int
	prompts []string
	handler func(call int, prompt string) (string, error)
}

func (f *fakeCurateChat) ChatJSON(ctx context.Context, model, systemPrompt, userPrompt string, temperature float64) (*llm.Response, error) {
	f.mu.Lock()
	call := f.calls
	f.calls++
	f.prompts = append(f.prompts, userPrompt)
	f.mu.Unlock()
	content, err := f.handler(call, userPrompt)
	if err != nil {
		return nil, err
	}
	return &llm.Response{Content: content}, nil
}

func seedCurateTrack(t *testing.T, db *store.DB, id string, position int, artist string) {
	t.Helper()
	pos := position
	artists, _ := json.Marshal([]string{artist})
	if err := db.UpsertTracks(context.Background(), []store.TrackRecord{{
		SongID:         id,
		Title:          "title-" + id,
		ArtistsJSON:    string(artists),
		Album:          "album-" + id,
		DurationMS:     200000,
		PlayFlag:       true,
		Visible:        true,
		SourcePosition: &pos,
	}}); err != nil {
		t.Fatalf("seed track: %v", err)
	}
}

func TestScorePenalizesExposureAndRewardsRediscovery(t *testing.T) {
	now := time.Date(2026, 3, 1, 22, 0, 0, 0, time.UTC)
	base := Candidate{Track: store.TrackRecord{SongID: "song-a"}}
	recent := base
	recent.Stats = &store.StatsRecord{RecentHistoryRank: 1}
	weekly := base
	weekly.Stats = &store.StatsRecord{RankWeekPlayCount: 12}
	rediscovery := base
	rediscovery.IsRediscovery = true

	baseScore := scoreCandidate(base, ModeNormal, 42, now, 100)
	recentScore := scoreCandidate(recent, ModeNormal, 42, now, 100)
	weeklyScore := scoreCandidate(weekly, ModeNormal, 42, now, 100)
	rediscoveryScore := scoreCandidate(rediscovery, ModeNormal, 42, now, 100)
	if recentScore >= baseScore {
		t.Fatalf("recent history should be penalized: base=%.3f recent=%.3f", baseScore, recentScore)
	}
	if weeklyScore >= baseScore {
		t.Fatalf("weekly play should be penalized: base=%.3f weekly=%.3f", baseScore, weeklyScore)
	}
	if rediscoveryScore <= baseScore {
		t.Fatalf("rediscovery should get a bonus: base=%.3f rediscovery=%.3f", baseScore, rediscoveryScore)
	}
	if again := scoreCandidate(base, ModeNormal, 42, now, 100); again != baseScore {
		t.Fatalf("score should be reproducible: %.6f vs %.6f", baseScore, again)
	}
}

func TestRecallProducesDiversePoolWithArtistLimit(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/music.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for index := 0; index < 120; index++ {
		id := fmt.Sprintf("song-%03d", index)
		seedCurateTrack(t, db, id, index, fmt.Sprintf("artist-%03d", index))
		if index%3 == 0 {
			if err := db.UpsertRanking(ctx, id, 0, 50+index, 500); err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertHistoryRank(ctx, id, index%15+1); err != nil {
				t.Fatal(err)
			}
		}
	}
	result, err := Recall(ctx, db, RecallOptions{
		Mood: "夜晚 安静", Mode: ModeNormal, Seed: 7,
		Now: time.Date(2026, 3, 1, 22, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(result.Candidates) < 60 || len(result.Candidates) > 90 {
		t.Fatalf("recall size = %d", len(result.Candidates))
	}
	artistCount := map[string]int{}
	anchor, rediscovery := 0, 0
	for _, candidate := range result.Candidates {
		artistCount[candidate.PrimaryArtist]++
		if candidate.IsAnchor {
			anchor++
		}
		if candidate.IsRediscovery {
			rediscovery++
		}
	}
	for artist, count := range artistCount {
		if count > 2 {
			t.Fatalf("artist %s selected %d times", artist, count)
		}
	}
	if anchor == 0 || rediscovery == 0 {
		t.Fatalf("expected anchor and rediscovery candidates, got anchor=%d rediscovery=%d", anchor, rediscovery)
	}
}

func TestRecallRelaxesCooldownWhenPoolTooSmall(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/music.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Date(2026, 3, 1, 22, 0, 0, 0, time.UTC)
	var ids []string
	for index := 0; index < 70; index++ {
		id := fmt.Sprintf("song-%03d", index)
		seedCurateTrack(t, db, id, index, fmt.Sprintf("artist-%03d", index))
		ids = append(ids, id)
	}
	if err := db.RecordServedTracksWithCooldown(ctx, ids, now, 14); err != nil {
		t.Fatal(err)
	}
	result, err := Recall(ctx, db, RecallOptions{Mode: ModeNormal, Seed: 1, Now: now})
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if !result.RelaxedCooldown {
		t.Fatal("expected cooldown to be relaxed")
	}
	if len(result.Candidates) != 70 {
		t.Fatalf("relaxed recall size = %d", len(result.Candidates))
	}
}

var promptSongIDPattern = regexp.MustCompile(`"song_id":"([^"]+)"`)

func promptCandidateIDs(prompt string) []string {
	if index := strings.Index(prompt, "硬性要求"); index >= 0 {
		prompt = prompt[:index]
	}
	seen := map[string]bool{}
	var ids []string
	for _, match := range promptSongIDPattern.FindAllStringSubmatch(prompt, -1) {
		id := match[1]
		if id == "..." || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

func curatePlanJSON(ids []string, prefix string) string {
	items := make([]map[string]any, 0, len(ids))
	for index, id := range ids {
		act := "起"
		switch {
		case index >= len(ids)/4 && index < len(ids)/2:
			act = "承"
		case index >= len(ids)/2 && index < len(ids)*3/4:
			act = "转"
		case index >= len(ids)*3/4:
			act = "合"
		}
		items = append(items, map[string]any{
			"song_id":        id,
			"act":            act,
			"role":           "build",
			"reason":         fmt.Sprintf("第 %d 首的衔接理由", index+1),
			"narration":      fmt.Sprintf("第 %d 首的电台导赏", index+1),
			"is_rediscovery": true,
		})
	}
	data, _ := json.Marshal(map[string]any{
		"title":       prefix + " Vol.01 · 夜班回家的十二首歌",
		"description": "夜里收工后的十二首歌。01-03 起：先把速度降下来；04-06 承：让呼吸变长；07-09 转：一点旧歌的折光；10-12 合：回家。这里没有报幕腔，只有几段真实的衔接。",
		"items":       items,
	})
	return string(data)
}

func TestCuratorRepairsInvalidIDAndPersistsDraft(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/music.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for index := 0; index < 30; index++ {
		seedCurateTrack(t, db, fmt.Sprintf("song-%03d", index), index, fmt.Sprintf("artist-%03d", index))
	}
	fake := &fakeCurateChat{}
	fake.handler = func(call int, prompt string) (string, error) {
		ids := promptCandidateIDs(prompt)
		if len(ids) < 12 {
			return "", fmt.Errorf("not enough candidates: %d", len(ids))
		}
		ids = ids[:12]
		if call == 0 {
			ids[0] = "ghost-id"
		}
		return curatePlanJSON(ids, "AI"), nil
	}
	curator := &Curator{
		Store:  db,
		LLM:    fake,
		Model:  "curate-model",
		Prefix: "AI",
		Now: func() time.Time {
			return time.Date(2026, 3, 1, 22, 0, 0, 0, time.UTC)
		},
	}
	setlist, err := curator.Run(ctx, CurateOptions{Mood: "夜里收工", Mode: "normal", Size: 12, Seed: 42})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if fake.calls != 2 {
		t.Fatalf("calls = %d, want 2", fake.calls)
	}
	if !strings.Contains(fake.prompts[1], "不在候选池内") || !strings.Contains(fake.prompts[1], "ghost-id") {
		t.Fatal("repair prompt should contain concrete violation")
	}
	if !strings.HasPrefix(setlist.DisplayTitle(), "AI") {
		t.Fatalf("title = %q", setlist.DisplayTitle())
	}
	if len([]rune(setlist.Description)) > 950 || setlist.Description == "" {
		t.Fatalf("description length = %d", len([]rune(setlist.Description)))
	}
	if len(setlist.Items) != 12 || setlist.Status != "draft" {
		t.Fatalf("setlist = %#v", setlist)
	}
	acts := map[string]bool{}
	rediscovery := 0
	for _, item := range setlist.Items {
		acts[item.Act] = true
		if item.Narration == "" || item.Reason == "" {
			t.Fatalf("missing reason/narration: %#v", item)
		}
		if item.IsRediscovery {
			rediscovery++
		}
	}
	for _, act := range []string{"起", "承", "转", "合"} {
		if !acts[act] {
			t.Fatalf("missing act %s: %#v", act, acts)
		}
	}
	if rediscovery < 4 {
		t.Fatalf("rediscovery items = %d", rediscovery)
	}
	count, err := db.CountSetlists(ctx)
	if err != nil || count != 1 {
		t.Fatalf("CountSetlists = %d, err=%v", count, err)
	}
}

func TestValidatePlanRejectsBadTitleDescriptionAndCount(t *testing.T) {
	plan := &planResponse{
		Title:       strings.Repeat("长", 41),
		Description: strings.Repeat("长", 951) + "亲爱的听众",
		Items:       nil,
	}
	violations := validatePlan(plan, map[string]Candidate{}, 10, "AI")
	joined := strings.Join(violations, "\n")
	for _, want := range []string{"标题必须以", "标题超过 56 字节", "简介超过 950 字", "工业报幕套话", "曲目数量必须是 10"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing violation %q in %s", want, joined)
		}
	}
}

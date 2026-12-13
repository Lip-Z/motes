package enrich

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Lip-Z/motes/internal/llm"
	"github.com/Lip-Z/motes/internal/store"
)

type fakeChat struct {
	mu      sync.Mutex
	calls   int
	prompts []string
	handler func(call int, prompt string) (string, error)
}

func (f *fakeChat) ChatJSON(ctx context.Context, model, systemPrompt, userPrompt string, temperature float64) (*llm.Response, error) {
	f.mu.Lock()
	call := f.calls
	f.calls++
	f.prompts = append(f.prompts, userPrompt)
	f.mu.Unlock()
	content, err := f.handler(call, userPrompt)
	if err != nil {
		return nil, err
	}
	return &llm.Response{Content: content, TotalTokens: 10}, nil
}

func (f *fakeChat) promptText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.prompts, "\n---\n")
}

var cardIDPattern = regexp.MustCompile(`"song_id":"([^"]+)"`)

func promptIDs(prompt string) []string {
	if index := strings.Index(prompt, "只返回一个 JSON"); index >= 0 {
		prompt = prompt[:index]
	}
	seen := map[string]bool{}
	var ids []string
	for _, match := range cardIDPattern.FindAllStringSubmatch(prompt, -1) {
		id := match[1]
		if id == "..." || id == "原样返回输入中的 song_id" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

func profileJSON(ids []string) string {
	items := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		items = append(items, map[string]any{
			"song_id":    id,
			"energy":     3,
			"valence":    3,
			"tempo":      "mid",
			"language":   "zh",
			"era":        "10s",
			"genres":     []string{"流行"},
			"moods":      []string{"平静"},
			"scenes":     []string{"夜晚"},
			"roles":      []string{"build"},
			"summary":    "一首安静的测试曲目",
			"confidence": 0.8,
		})
	}
	data, _ := json.Marshal(map[string]any{"items": items})
	return string(data)
}

func seedEnrichTrack(t *testing.T, db *store.DB, id string, position int, cloud bool) {
	t.Helper()
	pos := position
	if err := db.UpsertTracks(context.Background(), []store.TrackRecord{{
		SongID:         id,
		Title:          "title-" + id,
		ArtistsJSON:    `["artist"]`,
		Album:          "album",
		DurationMS:     180000,
		IsCloud:        cloud,
		PlayFlag:       true,
		Visible:        true,
		SourcePosition: &pos,
	}}); err != nil {
		t.Fatalf("seed track: %v", err)
	}
}

func TestEnrichBatchesSkipsExistingAndManualOverride(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/music.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for index := 1; index <= 25; index++ {
		seedEnrichTrack(t, db, fmt.Sprintf("song-%02d", index), index-1, index == 25)
	}
	for _, id := range []string{"song-01", "song-02"} {
		if err := db.UpsertProfile(ctx, store.ProfileRecord{
			SongID: id, Energy: 2, Valence: 2, Summary: "existing", Confidence: 0.7,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpsertProfile(ctx, store.ProfileRecord{
		SongID: "song-03", Energy: 5, Valence: 5, Summary: "manual", Confidence: 1, ManualOverride: true,
	}); err != nil {
		t.Fatal(err)
	}

	fake := &fakeChat{}
	fake.handler = func(call int, prompt string) (string, error) {
		return profileJSON(promptIDs(prompt)), nil
	}
	enricher := &Enricher{
		Store: db, LLM: fake, Model: "enrich-model", BatchSize: 10, Concurrency: 2,
	}
	stats, err := enricher.Run(ctx)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stats.Total != 22 || stats.Succeeded != 22 || stats.Failed != 0 {
		t.Fatalf("stats = %#v", stats)
	}
	if fake.calls != 3 {
		t.Fatalf("calls = %d, want 3", fake.calls)
	}
	profile, err := db.GetProfile(ctx, "song-04")
	if err != nil || profile == nil || profile.Summary == "" {
		t.Fatalf("song-04 profile = %#v, err=%v", profile, err)
	}
	manual, err := db.GetProfile(ctx, "song-03")
	if err != nil || manual.Summary != "manual" || !manual.ManualOverride {
		t.Fatalf("manual override changed: %#v", manual)
	}
	cloud, err := db.GetProfile(ctx, "song-25")
	if err != nil {
		t.Fatal(err)
	}
	if cloud.Confidence > 0.4 {
		t.Fatalf("cloud/no-lyric confidence = %v, want <=0.4", cloud.Confidence)
	}
	prompts := fake.promptText()
	if strings.Contains(prompts, `"song_id":"song-01"`) || strings.Contains(prompts, `"song_id":"song-03"`) {
		t.Fatal("prompt should not contain existing/manual-override tracks")
	}
}

func TestEnrichBatchFailureDoesNotAbortAndResumes(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/music.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for index := 1; index <= 12; index++ {
		seedEnrichTrack(t, db, fmt.Sprintf("song-%02d", index), index-1, false)
	}

	var phase int32
	fake := &fakeChat{}
	fake.handler = func(call int, prompt string) (string, error) {
		if atomic.LoadInt32(&phase) == 0 && call == 0 {
			return "", errors.New("mock upstream failure")
		}
		ids := promptIDs(prompt)
		if atomic.LoadInt32(&phase) == 0 && len(ids) > 3 {
			ids = ids[:3]
		}
		return profileJSON(ids), nil
	}
	enricher := &Enricher{Store: db, LLM: fake, Model: "m", BatchSize: 5, Concurrency: 1}
	stats, err := enricher.Run(ctx)
	if err != nil {
		t.Fatalf("first Run should tolerate batch failure: %v", err)
	}
	if stats.Failed == 0 || stats.Succeeded == 0 {
		t.Fatalf("first run stats = %#v", stats)
	}
	remaining, err := db.ListEnrichCandidates(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) == 0 {
		t.Fatal("expected some tracks to remain for resume")
	}

	atomic.StoreInt32(&phase, 1)
	second := &Enricher{Store: db, LLM: fake, Model: "m", BatchSize: 10, Concurrency: 1}
	resumeStats, err := second.Run(ctx)
	if err != nil {
		t.Fatalf("resume Run: %v", err)
	}
	if resumeStats.Total != len(remaining) || resumeStats.Succeeded != len(remaining) || resumeStats.Failed != 0 {
		t.Fatalf("resume stats = %#v, remaining=%d", resumeStats, len(remaining))
	}
	left, err := db.ListEnrichCandidates(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("resume left %d unprofiled tracks", len(left))
	}
}

func TestProfileRecordClampsAndCapsCloudConfidence(t *testing.T) {
	enricher := &Enricher{Model: "m"}
	record := enricher.profileRecord(profileItem{
		Energy: 9, Valence: 0, Tempo: "warp", Language: "xx", Era: "1900s",
		Genres:     []string{"a", "b", "c", "d"},
		Moods:      []string{"m"},
		Scenes:     []string{"s"},
		Roles:      []string{"opener"},
		Summary:    strings.Repeat("长", 60),
		Confidence: 0.95,
	}, store.TrackRecord{SongID: "cloud-1", IsCloud: true}, true)
	if record.Energy != 5 || record.Valence != 1 {
		t.Fatalf("energy/valence = %d/%d", record.Energy, record.Valence)
	}
	if record.Tempo != "mid" || record.Language != "other" || record.Era != "unknown" {
		t.Fatalf("enums = %#v", record)
	}
	if len(record.GenresJSON) == 0 || record.Confidence != 0.4 {
		t.Fatalf("record = %#v", record)
	}
	if len([]rune(record.Summary)) > 40 {
		t.Fatalf("summary too long: %d", len([]rune(record.Summary)))
	}
}

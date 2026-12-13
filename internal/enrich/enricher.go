package enrich

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Lip-Z/motes/internal/llm"
	"github.com/Lip-Z/motes/internal/store"
)

const PromptVersion = "enrich-v1"

type ChatClient interface {
	ChatJSON(ctx context.Context, model, systemPrompt, userPrompt string, temperature float64) (*llm.Response, error)
}

type Enricher struct {
	Store         *store.DB
	LLM           ChatClient
	Model         string
	BatchSize     int
	Concurrency   int
	Limit         int
	Force         bool
	Log           io.Writer
	PromptVersion string
}

type Stats struct {
	Total            int `json:"total"`
	Succeeded        int `json:"succeeded"`
	Failed           int `json:"failed"`
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type batchResult struct {
	succeeded int
	failed    int
	response  *llm.Response
	err       error
	canceled  bool
}

type songCard struct {
	SongID         string   `json:"song_id"`
	Title          string   `json:"title"`
	Artists        []string `json:"artists"`
	Album          string   `json:"album"`
	DurationSec    int      `json:"duration_sec"`
	IsCloud        bool     `json:"is_cloud"`
	SourcePosition *int     `json:"source_position"`
	PureMusic      bool     `json:"pure_music"`
	LyricExcerpt   string   `json:"lyric_excerpt,omitempty"`
	HotComments    []string `json:"hot_comments,omitempty"`
}

type flexID string

func (f *flexID) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if text == "" || text == "null" {
		*f = ""
		return nil
	}
	if text[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		*f = flexID(strings.TrimSpace(value))
		return nil
	}
	*f = flexID(text)
	return nil
}

type profileItem struct {
	SongID     flexID   `json:"song_id"`
	Energy     int      `json:"energy"`
	Valence    int      `json:"valence"`
	Tempo      string   `json:"tempo"`
	Language   string   `json:"language"`
	Era        string   `json:"era"`
	Genres     []string `json:"genres"`
	Moods      []string `json:"moods"`
	Scenes     []string `json:"scenes"`
	Roles      []string `json:"roles"`
	Summary    string   `json:"summary"`
	Confidence float64  `json:"confidence"`
}

type profileEnvelope struct {
	Items []profileItem `json:"items"`
}

const systemPrompt = `你是严谨的中文音乐资料编辑，为私人曲库做结构化打标。
只依据用户提供的元数据、歌词片段和热评判断，不得编造艺人背景、创作故事或不存在的曲风。
对于信息不足的云盘冷门歌、文件名音频，必须降低 confidence（<=0.4），宁可保守也不要猜测。
只输出严格 JSON，不要 Markdown 代码块，不要额外解释。`

func (e *Enricher) Run(ctx context.Context) (*Stats, error) {
	if e == nil || e.Store == nil {
		return nil, fmt.Errorf("打标器未绑定数据库")
	}
	if e.LLM == nil {
		return nil, fmt.Errorf("打标器未绑定 LLM 客户端")
	}
	if strings.TrimSpace(e.Model) == "" {
		return nil, fmt.Errorf("LLM_ENRICH_MODEL 未配置")
	}
	batchSize := e.BatchSize
	if batchSize <= 0 {
		batchSize = 10
	}
	concurrency := e.Concurrency
	if concurrency <= 0 {
		concurrency = 2
	}

	candidates, err := e.Store.ListEnrichCandidates(ctx, e.Force, e.Limit)
	if err != nil {
		return nil, fmt.Errorf("读取待打标曲目失败: %w", err)
	}
	stats := &Stats{Total: len(candidates)}
	if len(candidates) == 0 {
		e.logf("没有待打标曲目。")
		return stats, nil
	}
	e.logf("待打标 %d 首，batch=%d concurrency=%d force=%v", len(candidates), batchSize, concurrency, e.Force)

	jobs := make(chan []store.TrackRecord)
	results := make(chan batchResult, concurrency)
	var wg sync.WaitGroup

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for batch := range jobs {
				result := e.processBatch(ctx, batch)
				results <- result
			}
		}()
	}

	go func() {
		defer close(jobs)
		for start := 0; start < len(candidates); start += batchSize {
			end := start + batchSize
			if end > len(candidates) {
				end = len(candidates)
			}
			select {
			case <-ctx.Done():
				return
			case jobs <- candidates[start:end]:
			}
		}
	}()

	go func() {
		wg.Wait()
		close(results)
	}()

	processed := 0
	for result := range results {
		processed += result.succeeded + result.failed
		stats.Succeeded += result.succeeded
		stats.Failed += result.failed
		if result.response != nil {
			stats.PromptTokens += result.response.PromptTokens
			stats.CompletionTokens += result.response.CompletionTokens
			stats.TotalTokens += result.response.TotalTokens
		}
		if result.err != nil {
			e.logf("批次失败（%d 首）: %v", result.failed, result.err)
		}
		e.logf("进度 %d/%d：成功=%d 失败=%d tokens=%d",
			processed, len(candidates), stats.Succeeded, stats.Failed, stats.TotalTokens)
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	return stats, nil
}

func (e *Enricher) processBatch(ctx context.Context, batch []store.TrackRecord) (result batchResult) {
	if err := ctx.Err(); err != nil {
		result.failed = len(batch)
		result.err = err
		result.canceled = true
		return result
	}
	cards := make([]songCard, 0, len(batch))
	sources := make(map[string]store.TrackRecord, len(batch))
	var noLyric = make(map[string]bool, len(batch))
	for _, track := range batch {
		card := songCard{
			SongID:         track.SongID,
			Title:          track.Title,
			Artists:        parseStringArray(track.ArtistsJSON),
			Album:          track.Album,
			DurationSec:    int(track.DurationMS / 1000),
			IsCloud:        track.IsCloud,
			SourcePosition: track.SourcePosition,
		}
		evidence, err := e.Store.GetEvidence(ctx, track.SongID)
		if err == nil {
			card.PureMusic = evidence.PureMusic
			card.LyricExcerpt = cleanLyricExcerpt(evidence.LyricText, 300)
			card.HotComments = hotCommentExcerpts(evidence.HotCommentsJSON, 3)
			noLyric[track.SongID] = card.LyricExcerpt == ""
		} else {
			noLyric[track.SongID] = true
		}
		cards = append(cards, card)
		sources[track.SongID] = track
	}
	payload, err := json.Marshal(cards)
	if err != nil {
		result.failed = len(batch)
		result.err = fmt.Errorf("序列化曲目卡片失败: %w", err)
		return result
	}
	userPrompt := buildUserPrompt(payload)
	response, err := e.LLM.ChatJSON(ctx, e.Model, systemPrompt, userPrompt, 0.3)
	if err != nil {
		result.failed = len(batch)
		result.err = err
		result.canceled = ctx.Err() != nil
		return result
	}
	result.response = response

	var envelope profileEnvelope
	if err := json.Unmarshal([]byte(response.Content), &envelope); err != nil {
		result.failed = len(batch)
		result.err = fmt.Errorf("解析打标 JSON 失败: %w", err)
		return result
	}
	seen := make(map[string]bool, len(envelope.Items))
	for _, item := range envelope.Items {
		songID := strings.TrimSpace(string(item.SongID))
		track, ok := sources[songID]
		if !ok || seen[songID] {
			continue
		}
		seen[songID] = true
		record := e.profileRecord(item, track, noLyric[songID])
		if err := e.Store.UpsertProfile(ctx, record); err != nil {
			result.failed++
			result.err = fmt.Errorf("写入画像 %s 失败: %w", songID, err)
			continue
		}
		result.succeeded++
	}
	if missing := len(batch) - len(seen); missing > 0 {
		result.failed += missing
		if result.err == nil {
			result.err = fmt.Errorf("批次缺少 %d 首曲目的打标结果", missing)
		}
	}
	return result
}

func (e *Enricher) profileRecord(item profileItem, track store.TrackRecord, noLyric bool) store.ProfileRecord {
	energy := clampInt(item.Energy, 1, 5)
	valence := clampInt(item.Valence, 1, 5)
	tempo := enumValue(item.Tempo, []string{"slow", "mid", "fast"}, "mid")
	language := enumValue(item.Language, []string{"zh", "en", "jp", "kr", "instrumental", "other"}, "other")
	era := enumValue(item.Era, []string{"80s", "90s", "00s", "10s", "20s", "unknown"}, "unknown")
	genres := cleanList(item.Genres, 3)
	if len(genres) == 0 {
		genres = []string{"其他"}
	}
	moods := cleanList(item.Moods, 3)
	if len(moods) == 0 {
		moods = []string{"未分类"}
	}
	scenes := cleanList(item.Scenes, 3)
	if len(scenes) == 0 {
		scenes = []string{"日常"}
	}
	roles := cleanList(item.Roles, 3)
	confidence := item.Confidence
	if confidence < 0.1 {
		confidence = 0.1
	}
	if confidence > 1 {
		confidence = 1
	}
	if track.IsCloud && noLyric && confidence > 0.4 {
		confidence = 0.4
	}
	version := strings.TrimSpace(e.PromptVersion)
	if version == "" {
		version = PromptVersion
	}
	return store.ProfileRecord{
		SongID:        track.SongID,
		Energy:        energy,
		Valence:       valence,
		Tempo:         tempo,
		Language:      language,
		Era:           era,
		GenresJSON:    jsonList(genres),
		MoodsJSON:     jsonList(moods),
		ScenesJSON:    jsonList(scenes),
		RolesJSON:     jsonList(roles),
		Summary:       truncateRunes(strings.TrimSpace(item.Summary), 40),
		Confidence:    confidence,
		Model:         e.Model,
		PromptVersion: version,
	}
}

func buildUserPrompt(cards []byte) string {
	return fmt.Sprintf(`请为下面的曲目逐首打标。输入是 JSON 数组：
%s

只返回一个 JSON 对象，结构必须严格为：
{"items":[{"song_id":"原样返回输入中的 song_id","energy":1,"valence":1,"tempo":"slow|mid|fast","language":"zh|en|jp|kr|instrumental|other","era":"80s|90s|00s|10s|20s|unknown","genres":["1-3项"],"moods":["1-3项"],"scenes":["1-3项"],"roles":["opener|anchor|build|peak|twist|closer 中 1-3 项"],"summary":"<=40字中文质感简评","confidence":0.1}]}

约束：
1. song_id 必须原样返回，不能改写、不能遗漏。
2. energy/valence 为 1..5；confidence 为 0.1..1.0。
3. genres/moods/scenes/roles 各 1-3 项，用中文短词，避免空泛套话。
4. 无歌词且不熟悉的云盘冷门歌、文件名音频，confidence 必须 <=0.4。
5. 只根据给定信息判断；信息不足时保守描述，严禁编造曲风、艺人经历或创作背景。
6. 不要输出任何解释或 Markdown。`, cards)
}

var timestampPattern = regexp.MustCompile(`\[[0-9]{1,2}:[0-9]{1,2}(?:[.:][0-9]{1,3})?\]`)
var metaTagPattern = regexp.MustCompile(`\[(?:ti|ar|al|by|offset|re|ve):[^\]]*\]`)

func cleanLyricExcerpt(lyric string, limit int) string {
	text := strings.TrimPrefix(lyric, "\ufeff")
	text = timestampPattern.ReplaceAllString(text, "")
	text = metaTagPattern.ReplaceAllString(text, "")
	lines := strings.Split(text, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			cleaned = append(cleaned, line)
		}
	}
	text = strings.Join(cleaned, " / ")
	return truncateRunes(text, limit)
}

func hotCommentExcerpts(raw string, limit int) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var comments []struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(raw), &comments); err != nil {
		return nil
	}
	var out []string
	for _, comment := range comments {
		content := strings.Join(strings.Fields(comment.Content), " ")
		if content == "" {
			continue
		}
		out = append(out, truncateRunes(content, 90))
		if len(out) >= limit {
			break
		}
	}
	return out
}

func parseStringArray(raw string) []string {
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil
	}
	return cleanList(values, 0)
}

func cleanList(values []string, limit int) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func jsonList(values []string) string {
	if values == nil {
		values = []string{}
	}
	data, err := json.Marshal(values)
	if err != nil {
		return "[]"
	}
	return string(data)
}

func enumValue(value string, allowed []string, fallback string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, item := range allowed {
		if value == item {
			return value
		}
	}
	return fallback
}

func clampInt(value, min, max int) int {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func truncateRunes(text string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	if limit == 1 {
		return "…"
	}
	return string(runes[:limit-1]) + "…"
}

func (e *Enricher) logf(format string, args ...any) {
	if e.Log == nil {
		return
	}
	fmt.Fprintf(e.Log, format+"\n", args...)
}

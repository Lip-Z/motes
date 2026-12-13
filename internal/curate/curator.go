package curate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Lip-Z/motes/internal/llm"
	"github.com/Lip-Z/motes/internal/store"
)

const CuratePromptVersion = "curate-v1"

// 网易云歌单名实测约 58 字节封顶，留 2 字节余量。
const maxPlaylistNameBytes = 56

type ChatClient interface {
	ChatJSON(ctx context.Context, model, systemPrompt, userPrompt string, temperature float64) (*llm.Response, error)
}

type Curator struct {
	Store  *store.DB
	LLM    ChatClient
	Model  string
	Prefix string
	RawDir string
	Log    io.Writer
	Now    func() time.Time
}

type CurateOptions struct {
	Mood string
	Mode string
	Size int
	Seed int64
}

type planItem struct {
	SongID        string `json:"song_id"`
	Act           string `json:"act"`
	Role          string `json:"role"`
	Reason        string `json:"reason"`
	Narration     string `json:"narration"`
	IsRediscovery bool   `json:"is_rediscovery"`
}

type planResponse struct {
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Items       []planItem `json:"items"`
}

type candidateCard struct {
	SongID         string            `json:"song_id"`
	IsRediscovery  bool              `json:"is_rediscovery"`
	Title          string            `json:"title"`
	Artists        []string          `json:"artists"`
	Album          string            `json:"album"`
	DurationSec    int               `json:"duration_sec"`
	IsCloud        bool              `json:"is_cloud"`
	SourcePosition *int              `json:"source_position"`
	Profile        *profileCard      `json:"profile,omitempty"`
	Stats          *statsCard        `json:"stats,omitempty"`
	Evidence       map[string]string `json:"evidence,omitempty"`
}

type profileCard struct {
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

type statsCard struct {
	RecentHistoryRank int `json:"recent_history_rank"`
	RankWeekPlayCount int `json:"rank_week_play_count"`
	RankAllPlayCount  int `json:"rank_all_play_count"`
	ServedCount       int `json:"served_count"`
}

func (c *Curator) Run(ctx context.Context, opts CurateOptions) (*store.Setlist, error) {
	if c == nil || c.Store == nil {
		return nil, fmt.Errorf("排单器未绑定数据库")
	}
	if c.LLM == nil {
		return nil, fmt.Errorf("排单器未绑定 LLM 客户端")
	}
	if strings.TrimSpace(c.Model) == "" {
		return nil, fmt.Errorf("LLM_CURATE_MODEL 未配置（也可回退 LLM_ENRICH_MODEL）")
	}
	mode, err := ParseMode(opts.Mode)
	if err != nil {
		return nil, err
	}
	size := opts.Size
	if size == 0 {
		size = 25
	}
	if size < 10 {
		size = 10
	}
	if size > 50 {
		size = 50
	}
	now := c.now()
	if opts.Seed == 0 {
		opts.Seed = now.UnixNano()
	}
	mood := strings.TrimSpace(opts.Mood)
	if mood == "" {
		mood = MoodForTime(now)
	}
	prefix := strings.TrimSpace(c.Prefix)
	if prefix == "" {
		prefix = "Motes"
	}

	recall, err := Recall(ctx, c.Store, RecallOptions{
		Mood: mood,
		Mode: mode,
		Seed: opts.Seed,
		Now:  now,
	})
	if err != nil {
		return nil, err
	}
	if len(recall.Candidates) == 0 {
		return nil, fmt.Errorf("召回结果为空")
	}
	if recall.MissingProfiles > 0 {
		c.logf("提醒：候选池有 %d 首尚未生成画像，本次会靠元数据与曝光统计降级召回；先跑 enrich 效果更好。",
			recall.MissingProfiles)
	}
	if recall.RelaxedCooldown {
		c.logf("提醒：可用候选不足 60 首，已自动放宽冷却期；本轮可能包含近期出现过的曲目。")
	}

	setlistCount, err := c.Store.CountSetlists(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取历史歌单计数失败: %w", err)
	}
	volume := fmt.Sprintf("Vol.%02d", setlistCount+1)
	candidates := make(map[string]Candidate, len(recall.Candidates))
	cards := make([]candidateCard, 0, len(recall.Candidates))
	for _, candidate := range recall.Candidates {
		candidates[candidate.Track.SongID] = candidate
		cards = append(cards, cardFor(candidate))
	}
	cardsJSON, err := json.Marshal(cards)
	if err != nil {
		return nil, fmt.Errorf("序列化候选卡片失败: %w", err)
	}

	userPrompt := buildCuratePrompt(cardsJSON, mood, mode, size, volume, prefix)
	response, err := c.LLM.ChatJSON(ctx, c.Model, curateSystemPrompt, userPrompt, 0.55)
	if err != nil {
		return nil, fmt.Errorf("LLM 精排失败: %w", err)
	}
	plan, violations := parseAndValidate(response.Content, candidates, size, prefix)
	rawResponse := response.Content
	if len(violations) > 0 {
		c.logf("LLM 首次排单未通过校验，发起一次自动修复：%s", strings.Join(violations, "；"))
		repairPrompt := userPrompt + "\n\n你上一版输出如下：\n" + rawResponse +
			"\n\n上一版存在以下硬性违例：\n- " + strings.Join(violations, "\n- ") +
			"\n\n请完整重写并只返回修正后的 JSON 对象，保持歌单规模不变。"
		repairResponse, repairErr := c.LLM.ChatJSON(ctx, c.Model, curateSystemPrompt, repairPrompt, 0.4)
		if repairErr != nil {
			return nil, fmt.Errorf("LLM 自动修复失败: %w；原始响应已保留：%.1200s", repairErr, rawResponse)
		}
		rawResponse = repairResponse.Content
		plan, violations = parseAndValidate(rawResponse, candidates, size, prefix)
	}
	if len(violations) > 0 {
		path := c.saveRaw(rawResponse, violations)
		if path != "" {
			c.logf("原始 LLM 响应已保存: %s", path)
		}
		return nil, fmt.Errorf("LLM 排单两次校验失败：%s\n原始响应：%.2000s", strings.Join(violations, "；"), rawResponse)
	}

	items := make([]store.SetlistItem, 0, len(plan.Items))
	for index, item := range plan.Items {
		candidate := candidates[strings.TrimSpace(item.SongID)]
		items = append(items, store.SetlistItem{
			SongID:        candidate.Track.SongID,
			Position:      index,
			Act:           normalizeAct(item.Act, index, size),
			Reason:        strings.TrimSpace(item.Reason),
			Narration:     strings.TrimSpace(item.Narration),
			Score:         candidate.Score,
			Role:          strings.TrimSpace(item.Role),
			IsRediscovery: candidate.IsRediscovery,
		})
	}
	criteria, _ := json.Marshal(map[string]any{
		"mood":             mood,
		"mode":             mode,
		"size":             size,
		"seed":             opts.Seed,
		"volume":           volume,
		"candidate_count":  len(recall.Candidates),
		"pool_size":        recall.PoolSize,
		"missing_profiles": recall.MissingProfiles,
		"relaxed_cooldown": recall.RelaxedCooldown,
		"rediscovery_pool": recall.RediscoveryCount,
		"anchor_pool":      recall.AnchorCount,
	})
	id, err := c.Store.CreateSetlist(ctx, store.CreateSetlistInput{
		Name:          plan.Title,
		Description:   plan.Description,
		Source:        "llm-curate",
		Model:         c.Model,
		PromptVersion: CuratePromptVersion,
		CriteriaJSON:  string(criteria),
		Status:        "draft",
		Items:         items,
	})
	if err != nil {
		return nil, fmt.Errorf("保存排单草稿失败: %w", err)
	}
	return c.Store.GetSetlist(ctx, id)
}

const curateSystemPrompt = `你是中文独立电台主理人，也是实体黑胶内页手记的作者。
你选歌有判断、有留白，不堆砌热歌，不写工业报幕套话。你只输出严格 JSON，不输出 Markdown 或解释。`

func buildCuratePrompt(cardsJSON []byte, mood string, mode Mode, size int, volume, prefix string) string {
	return fmt.Sprintf(`请从下面的候选池中选 %d 首，编排成有呼吸感的四幕歌单。

本期编号：%s
用户意图：%s
排单模式：%s
歌单名前缀（必须原样放在标题最前面）：%s

候选池（只能从中选，song_id 必须原样返回）：
%s

硬性要求：
1. 四幕结构：起、承、转、合。每首的 act 只能是 起/承/转/合，四幕都要有。
2. 同一艺人最多 2 首；前 4 首不重复艺人。
3. 前 2-3 首优先“熟歌锚点”（stats 里 recent_history_rank / rank_week_play_count / rank_all_play_count 有值，或用户熟悉度更高的歌）。
4. 整张歌单至少 1/3 必须来自 is_rediscovery=true 的吃灰曲，并在 items 里如实标为 true。
5. 歌单标题：必须以“%s”开头，UTF-8 总字节 <= 56（约 18 个汉字以内）；自然、有画面，不要“精选集”“必听”这类模板词。例如：%s %s · 晚高峰后慢慢降速的%d首歌
6. 歌单简介：总长严格 <= 850 字符。写成克制、有温度、像深夜电台主理人或黑胶内页手记的导赏：
   - 一句主题定调；
   - 用 01-05、06-10 这类曲目编号写出四幕情绪脉络；
   - 放 2-3 处真实有趣的衔接或“考古彩蛋”，只依据候选卡信息，严禁捏造事实；
   - 禁止“亲爱的听众”“希望能带给你好心情”“让我们一起”等工业报幕套话。
7. 每首给出 1-2 句精炼 reason（为什么放在这里）和 1-2 句 narration（像电台口播的导赏），都要具体，不写空话。
8. 不要选候选池以外的 song_id，不要重复选同一首。
9. 只返回一个 JSON 对象，不要 Markdown：
{"title":"%s %s · ...","description":"...","items":[{"song_id":"...","act":"起","role":"opener|anchor|build|peak|twist|closer","reason":"...","narration":"...","is_rediscovery":true}]}

请特别注意简介长度，宁短勿长。`,
		size, volume, mood, mode, prefix, string(cardsJSON),
		prefix, prefix, volume, size, prefix, volume)
}

func parseAndValidate(raw string, candidates map[string]Candidate, size int, prefix string) (*planResponse, []string) {
	var plan planResponse
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		return nil, []string{fmt.Sprintf("响应不是有效 JSON：%v", err)}
	}
	plan.Title = strings.TrimSpace(plan.Title)
	plan.Description = strings.TrimSpace(plan.Description)
	for index := range plan.Items {
		plan.Items[index].SongID = strings.TrimSpace(plan.Items[index].SongID)
		plan.Items[index].Act = normalizeAct(plan.Items[index].Act, index, size)
		plan.Items[index].Reason = strings.TrimSpace(plan.Items[index].Reason)
		plan.Items[index].Narration = strings.TrimSpace(plan.Items[index].Narration)
		plan.Items[index].Role = strings.TrimSpace(plan.Items[index].Role)
	}
	return &plan, validatePlan(&plan, candidates, size, prefix)
}

func validatePlan(plan *planResponse, candidates map[string]Candidate, size int, prefix string) []string {
	var violations []string
	if !strings.HasPrefix(plan.Title, prefix) {
		violations = append(violations, fmt.Sprintf("标题必须以 %q 开头，当前为 %q", prefix, plan.Title))
	}
	if len([]byte(plan.Title)) > maxPlaylistNameBytes {
		violations = append(violations, fmt.Sprintf("标题超过 %d 字节（当前 %d 字节，约 %d 个汉字）", maxPlaylistNameBytes, len([]byte(plan.Title)), utf8.RuneCountInString(plan.Title)))
	}
	if strings.TrimSpace(plan.Description) == "" {
		violations = append(violations, "简介不能为空")
	}
	if utf8.RuneCountInString(plan.Description) > 950 {
		violations = append(violations, fmt.Sprintf("简介超过 950 字（当前 %d 字）", utf8.RuneCountInString(plan.Description)))
	}
	for _, phrase := range []string{"亲爱的听众", "希望能带给你好心情", "让我们一起"} {
		if strings.Contains(plan.Description, phrase) {
			violations = append(violations, fmt.Sprintf("简介出现工业报幕套话：%q", phrase))
		}
	}
	if len(plan.Items) != size {
		violations = append(violations, fmt.Sprintf("曲目数量必须是 %d，当前 %d", size, len(plan.Items)))
	}
	seen := map[string]bool{}
	artistCount := map[string]int{}
	rediscovery := 0
	availableRediscovery := 0
	availableAnchor := 0
	actSeen := map[string]bool{}
	actOrder := map[string]int{"起": 0, "承": 1, "转": 2, "合": 3}
	lastAct := -1
	for _, candidate := range candidates {
		if candidate.IsRediscovery {
			availableRediscovery++
		}
		if candidate.IsAnchor {
			availableAnchor++
		}
	}
	for index, item := range plan.Items {
		candidate, ok := candidates[item.SongID]
		if !ok {
			violations = append(violations, fmt.Sprintf("第 %d 首 song_id=%q 不在候选池内", index+1, item.SongID))
			continue
		}
		if seen[item.SongID] {
			violations = append(violations, fmt.Sprintf("song_id=%q 重复出现", item.SongID))
		}
		seen[item.SongID] = true
		artistCount[candidate.PrimaryArtist]++
		if candidate.IsRediscovery {
			rediscovery++
		}
		if order, ok := actOrder[item.Act]; ok {
			if order < lastAct {
				violations = append(violations, fmt.Sprintf("第 %d 首 act=%q 顺序倒退", index+1, item.Act))
			}
			lastAct = order
			actSeen[item.Act] = true
		} else {
			violations = append(violations, fmt.Sprintf("第 %d 首 act=%q 非法", index+1, item.Act))
		}
	}
	for _, act := range []string{"起", "承", "转", "合"} {
		if !actSeen[act] {
			violations = append(violations, fmt.Sprintf("四幕结构缺少“%s”", act))
		}
	}
	for artist, count := range artistCount {
		if count > 2 {
			violations = append(violations, fmt.Sprintf("艺人 %q 出现 %d 首，超过 2 首上限", artist, count))
		}
	}
	firstArtists := map[string]bool{}
	firstCount := len(plan.Items)
	if firstCount > 4 {
		firstCount = 4
	}
	for index := 0; index < firstCount; index++ {
		candidate, ok := candidates[plan.Items[index].SongID]
		if !ok {
			continue
		}
		if firstArtists[candidate.PrimaryArtist] {
			violations = append(violations, fmt.Sprintf("前 4 首艺人重复：%q", candidate.PrimaryArtist))
		}
		firstArtists[candidate.PrimaryArtist] = true
	}
	if availableRediscovery > 0 {
		required := int(math.Ceil(float64(size) / 3))
		if availableRediscovery < required {
			required = availableRediscovery
		}
		if rediscovery < required {
			violations = append(violations, fmt.Sprintf("吃灰打捞曲不足：至少 %d 首，当前 %d 首", required, rediscovery))
		}
	}
	if availableAnchor > 0 {
		anchorInFront := false
		front := len(plan.Items)
		if front > 3 {
			front = 3
		}
		for index := 0; index < front; index++ {
			if candidate, ok := candidates[plan.Items[index].SongID]; ok && candidate.IsAnchor {
				anchorInFront = true
				break
			}
		}
		if !anchorInFront {
			violations = append(violations, "前 3 首没有熟歌锚点")
		}
	}
	return violations
}

func normalizeAct(act string, index, size int) string {
	act = strings.TrimSpace(act)
	runes := []rune(act)
	if len(runes) > 0 {
		switch runes[0] {
		case '起', '承', '转', '合':
			return string(runes[0])
		}
	}
	switch {
	case index < size/4:
		return "起"
	case index < size/2:
		return "承"
	case index < size*3/4:
		return "转"
	default:
		return "合"
	}
}

func cardFor(candidate Candidate) candidateCard {
	card := candidateCard{
		SongID:         candidate.Track.SongID,
		IsRediscovery:  candidate.IsRediscovery,
		Title:          candidate.Track.Title,
		Artists:        candidate.Artists,
		Album:          candidate.Track.Album,
		DurationSec:    int(candidate.Track.DurationMS / 1000),
		IsCloud:        candidate.Track.IsCloud,
		SourcePosition: candidate.Track.SourcePosition,
	}
	if candidate.Profile != nil {
		card.Profile = &profileCard{
			Energy:     candidate.Profile.Energy,
			Valence:    candidate.Profile.Valence,
			Tempo:      candidate.Profile.Tempo,
			Language:   candidate.Profile.Language,
			Era:        candidate.Profile.Era,
			Genres:     jsonStrings(candidate.Profile.GenresJSON),
			Moods:      jsonStrings(candidate.Profile.MoodsJSON),
			Scenes:     jsonStrings(candidate.Profile.ScenesJSON),
			Roles:      jsonStrings(candidate.Profile.RolesJSON),
			Summary:    candidate.Profile.Summary,
			Confidence: candidate.Profile.Confidence,
		}
	}
	if candidate.Stats != nil {
		card.Stats = &statsCard{
			RecentHistoryRank: candidate.Stats.RecentHistoryRank,
			RankWeekPlayCount: candidate.Stats.RankWeekPlayCount,
			RankAllPlayCount:  candidate.Stats.RankAllPlayCount,
			ServedCount:       candidate.Stats.ServedCount,
		}
	}
	if candidate.Evidence != nil {
		card.Evidence = map[string]string{
			"level":      candidate.Evidence.EvidenceLevel,
			"lyric_hint": truncateRunes(strings.Join(strings.Fields(candidate.Evidence.LyricText), " "), 80),
		}
	}
	return card
}

// MoodForTime 根据本地时段给出自然的默认语境。
func MoodForTime(now time.Time) string {
	hour := now.Hour()
	switch {
	case hour >= 5 && hour < 8:
		return "清晨刚醒、城市还没完全启动"
	case hour >= 8 && hour < 11:
		return "上午专注但不紧绷"
	case hour >= 11 && hour < 14:
		return "午后光线里慢慢松下来"
	case hour >= 14 && hour < 17:
		return "下午后半段，适合透气"
	case hour >= 17 && hour < 19:
		return "晚高峰后慢慢降速"
	case hour >= 19 && hour < 23:
		return "晚间收工，留一点余温"
	default:
		return "深夜独处，声音要近"
	}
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

func (c *Curator) saveRaw(raw string, violations []string) string {
	if strings.TrimSpace(c.RawDir) == "" {
		return ""
	}
	if err := os.MkdirAll(c.RawDir, 0o700); err != nil {
		return ""
	}
	payload, err := json.MarshalIndent(map[string]any{
		"saved_at":   c.now().UTC().Format(time.RFC3339Nano),
		"violations": violations,
		"raw":        raw,
	}, "", "  ")
	if err != nil {
		return ""
	}
	name := fmt.Sprintf("%s-curate-error.json", c.now().UTC().Format("20060102T150405"))
	path := filepath.Join(c.RawDir, name)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		return ""
	}
	return path
}

func (c *Curator) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Curator) logf(format string, args ...any) {
	if c.Log == nil {
		return
	}
	fmt.Fprintf(c.Log, format+"\n", args...)
}

var _ ChatClient = (*llm.Client)(nil)

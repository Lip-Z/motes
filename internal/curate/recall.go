package curate

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Lip-Z/motes/internal/store"
)

type Mode string

const (
	ModeNormal      Mode = "normal"
	ModeRediscover  Mode = "rediscover"
	ModeArchaeology Mode = "archaeology"
)

func ParseMode(value string) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(value))) {
	case "", ModeNormal:
		return ModeNormal, nil
	case ModeRediscover:
		return ModeRediscover, nil
	case ModeArchaeology:
		return ModeArchaeology, nil
	default:
		return "", fmt.Errorf("--mode 只能是 normal、rediscover 或 archaeology，收到 %q", value)
	}
}

type Bucket string

const (
	BucketAnchor      Bucket = "anchor"
	BucketTheme       Bucket = "theme"
	BucketRediscovery Bucket = "rediscovery"
	BucketArchaeology Bucket = "archaeology"
	BucketContrast    Bucket = "contrast"
	BucketCloser      Bucket = "closer"
)

type Candidate struct {
	Track         store.TrackRecord
	Profile       *store.ProfileRecord
	Stats         *store.StatsRecord
	Evidence      *store.EvidenceRecord
	Artists       []string
	PrimaryArtist string
	Score         float64
	MoodMatch     float64
	IsAnchor      bool
	IsTheme       bool
	IsRediscovery bool
	IsArchaeology bool
	IsContrast    bool
	IsCloser      bool
}

type RecallOptions struct {
	Mood  string
	Mode  Mode
	Seed  int64
	Now   time.Time
	Limit int
}

type RecallResult struct {
	Candidates       []Candidate
	PoolSize         int
	RelaxedCooldown  bool
	MissingProfiles  int
	RediscoveryCount int
	AnchorCount      int
}

type bucketWeight struct {
	Bucket Bucket
	Weight float64
}

// Recall 从 SQLite 候选池做曝光感知分桶召回。
func Recall(ctx context.Context, db *store.DB, opts RecallOptions) (*RecallResult, error) {
	if db == nil {
		return nil, fmt.Errorf("召回器未绑定数据库")
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	if opts.Mode == "" {
		opts.Mode = ModeNormal
	}
	raw, err := db.ListCandidateTracks(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取候选池失败: %w", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("候选池为空：请先运行 sync，并确认源歌单里有可播曲目")
	}

	now := opts.Now
	eligible := make([]store.CandidateTrack, 0, len(raw))
	cooling := make([]store.CandidateTrack, 0)
	for _, item := range raw {
		if inCooldown(item.Stats, now) {
			cooling = append(cooling, item)
			continue
		}
		eligible = append(eligible, item)
	}
	result := &RecallResult{PoolSize: len(raw)}
	if len(eligible) < 60 && len(cooling) > 0 {
		eligible = raw
		result.RelaxedCooldown = true
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 80
	}
	if limit < 60 && len(eligible) >= limit {
		limit = 60
	}
	if limit > 90 {
		limit = 90
	}
	if limit > len(eligible) {
		limit = len(eligible)
	}

	candidates := make([]Candidate, 0, len(eligible))
	maxPosition := 0
	for _, item := range eligible {
		if item.Profile == nil {
			result.MissingProfiles++
		}
		if item.Track.SourcePosition != nil && *item.Track.SourcePosition > maxPosition {
			maxPosition = *item.Track.SourcePosition
		}
	}

	moodTokens := intentTokens(opts.Mood)
	for _, item := range eligible {
		candidate := buildCandidate(item, opts.Mode, opts.Mood, moodTokens, opts.Seed, now, maxPosition)
		candidates = append(candidates, candidate)
		if candidate.IsRediscovery {
			result.RediscoveryCount++
		}
		if candidate.IsAnchor {
			result.AnchorCount++
		}
	}

	selected := selectBuckets(candidates, opts.Mode, limit)
	selected = ensureRediscoveryShare(selected, candidates, limit)
	result.Candidates = selected
	return result, nil
}

func buildCandidate(item store.CandidateTrack, mode Mode, mood string, moodTokens []string,
	seed int64, now time.Time, maxPosition int) Candidate {
	artists := jsonStrings(item.Track.ArtistsJSON)
	primary := "未知艺人"
	if len(artists) > 0 {
		primary = artists[0]
	}
	candidate := Candidate{
		Track:         item.Track,
		Profile:       item.Profile,
		Stats:         item.Stats,
		Evidence:      item.Evidence,
		Artists:       artists,
		PrimaryArtist: primary,
	}
	matchScore, matched := moodMatch(candidate, moodTokens)
	candidate.MoodMatch = matchScore
	candidate.IsAnchor = isAnchor(item.Stats)
	candidate.IsRediscovery = isRediscovery(item.Stats, now)
	candidate.IsTheme = matched
	candidate.IsContrast = isContrast(item.Profile)
	candidate.IsCloser = isCloser(item.Profile)
	candidate.IsArchaeology = isArchaeology(item.Track, maxPosition)
	candidate.Score = scoreCandidate(candidate, mode, seed, now, maxPosition)
	return candidate
}

func scoreCandidate(candidate Candidate, mode Mode, seed int64, now time.Time, maxPosition int) float64 {
	score := 1.0
	if stats := candidate.Stats; stats != nil {
		if stats.RecentHistoryRank > 0 {
			score -= 3.2 + math.Min(float64(stats.RecentHistoryRank), 100)/80
		}
		if stats.RankWeekPlayCount > 0 {
			score -= 2.4 + math.Min(math.Log1p(float64(stats.RankWeekPlayCount)), 2.5)
		}
		if stats.ServedCount > 0 {
			last := parseTime(stats.LastServedAt)
			if last.IsZero() {
				score -= 1.2
			} else {
				days := now.Sub(last).Hours() / 24
				if days < 0 {
					days = 0
				}
				score -= 2.0 * math.Exp(-days/35)
				if days >= 35 {
					score += 0.6
				}
			}
		}
		if inCooldown(stats, now) {
			score -= 4.5
		}
	}
	if candidate.Profile != nil {
		score += candidate.Profile.Confidence * 0.8
	}
	score += candidate.MoodMatch * 1.4
	if candidate.IsRediscovery {
		score += 2.2
	}
	if candidate.IsAnchor {
		score += 0.35
	}
	if mode == ModeRediscover && candidate.IsRediscovery {
		score += 0.8
	}
	if mode == ModeArchaeology && candidate.IsArchaeology {
		score += 2.8
		if candidate.Track.SourcePosition != nil && maxPosition > 0 {
			score += 1.8 * float64(*candidate.Track.SourcePosition) / float64(maxPosition)
		}
	}
	score += jitter(seed, candidate.Track.SongID) * 0.9
	return score
}

func selectBuckets(candidates []Candidate, mode Mode, target int) []Candidate {
	sorted := append([]Candidate(nil), candidates...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Score == sorted[j].Score {
			return sorted[i].Track.SongID < sorted[j].Track.SongID
		}
		return sorted[i].Score > sorted[j].Score
	})

	selected := make([]Candidate, 0, target)
	selectedIDs := map[string]bool{}
	artistCount := map[string]int{}
	weights := bucketWeights(mode)
	for _, item := range weights {
		quota := int(math.Floor(item.Weight * float64(target)))
		if quota < 1 {
			quota = 1
		}
		taken := 0
		for _, candidate := range sorted {
			if taken >= quota || len(selected) >= target {
				break
			}
			if selectedIDs[candidate.Track.SongID] || !hasBucket(candidate, item.Bucket) {
				continue
			}
			if artistCount[candidate.PrimaryArtist] >= 2 {
				continue
			}
			selected = append(selected, candidate)
			selectedIDs[candidate.Track.SongID] = true
			artistCount[candidate.PrimaryArtist]++
			taken++
		}
	}

	for _, maxPerArtist := range []int{2, 3, 0} {
		for _, candidate := range sorted {
			if len(selected) >= target {
				break
			}
			if selectedIDs[candidate.Track.SongID] {
				continue
			}
			if maxPerArtist > 0 && artistCount[candidate.PrimaryArtist] >= maxPerArtist {
				continue
			}
			selected = append(selected, candidate)
			selectedIDs[candidate.Track.SongID] = true
			artistCount[candidate.PrimaryArtist]++
		}
		if len(selected) >= target {
			break
		}
	}
	return selected
}

func ensureRediscoveryShare(selected []Candidate, all []Candidate, target int) []Candidate {
	required := int(math.Ceil(float64(target) / 3))
	available := 0
	for _, candidate := range all {
		if candidate.IsRediscovery {
			available++
		}
	}
	if available < required {
		required = available
	}
	current := 0
	for _, candidate := range selected {
		if candidate.IsRediscovery {
			current++
		}
	}
	if current >= required {
		return selected
	}
	selectedIDs := map[string]bool{}
	for _, candidate := range selected {
		selectedIDs[candidate.Track.SongID] = true
	}
	var extras []Candidate
	for _, candidate := range all {
		if candidate.IsRediscovery && !selectedIDs[candidate.Track.SongID] {
			extras = append(extras, candidate)
		}
	}
	sort.SliceStable(extras, func(i, j int) bool { return extras[i].Score > extras[j].Score })
	extraIndex := 0
	for i := len(selected) - 1; i >= 0 && current < required && extraIndex < len(extras); i-- {
		if selected[i].IsRediscovery {
			continue
		}
		selected[i] = extras[extraIndex]
		extraIndex++
		current++
	}
	return selected
}

func bucketWeights(mode Mode) []bucketWeight {
	switch mode {
	case ModeRediscover:
		return []bucketWeight{
			{BucketAnchor, 0.10},
			{BucketTheme, 0.20},
			{BucketRediscovery, 0.55},
			{BucketContrast, 0.10},
			{BucketCloser, 0.05},
		}
	case ModeArchaeology:
		return []bucketWeight{
			{BucketAnchor, 0.10},
			{BucketTheme, 0.20},
			{BucketArchaeology, 0.55},
			{BucketContrast, 0.10},
			{BucketCloser, 0.05},
		}
	default:
		return []bucketWeight{
			{BucketAnchor, 0.20},
			{BucketTheme, 0.30},
			{BucketRediscovery, 0.30},
			{BucketContrast, 0.10},
			{BucketCloser, 0.10},
		}
	}
}

func hasBucket(candidate Candidate, bucket Bucket) bool {
	switch bucket {
	case BucketAnchor:
		return candidate.IsAnchor
	case BucketTheme:
		return candidate.IsTheme
	case BucketRediscovery:
		return candidate.IsRediscovery
	case BucketArchaeology:
		return candidate.IsArchaeology
	case BucketContrast:
		return candidate.IsContrast
	case BucketCloser:
		return candidate.IsCloser
	default:
		return false
	}
}

func isAnchor(stats *store.StatsRecord) bool {
	if stats == nil {
		return false
	}
	return stats.RankAllPlayCount > 0 || stats.RankWeekPlayCount > 0 || stats.RecentHistoryRank > 0
}

func isRediscovery(stats *store.StatsRecord, now time.Time) bool {
	if stats == nil {
		return true
	}
	if stats.RecentHistoryRank > 0 || stats.RankWeekPlayCount > 0 {
		return false
	}
	if stats.ServedCount == 0 {
		return true
	}
	last := parseTime(stats.LastServedAt)
	if last.IsZero() {
		return true
	}
	return now.Sub(last) >= 30*24*time.Hour
}

func isContrast(profile *store.ProfileRecord) bool {
	if profile == nil {
		return false
	}
	roles := jsonStrings(profile.RolesJSON)
	for _, role := range roles {
		if strings.EqualFold(role, "twist") {
			return true
		}
	}
	return profile.Energy >= 4 && profile.Valence <= 2
}

func isCloser(profile *store.ProfileRecord) bool {
	if profile == nil {
		return false
	}
	for _, role := range jsonStrings(profile.RolesJSON) {
		if strings.EqualFold(role, "closer") {
			return true
		}
	}
	return profile.Energy > 0 && profile.Energy <= 2
}

func isArchaeology(track store.TrackRecord, maxPosition int) bool {
	if track.SourcePosition == nil || maxPosition <= 0 {
		return false
	}
	threshold := int(math.Floor(float64(maxPosition) * 0.6))
	return *track.SourcePosition >= threshold
}

func inCooldown(stats *store.StatsRecord, now time.Time) bool {
	if stats == nil || strings.TrimSpace(stats.CooldownUntil) == "" {
		return false
	}
	until := parseTime(stats.CooldownUntil)
	return !until.IsZero() && until.After(now)
}

func parseTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func moodMatch(candidate Candidate, tokens []string) (float64, bool) {
	if len(tokens) == 0 {
		return 0, false
	}
	parts := []string{candidate.Track.Title, candidate.Track.Album, strings.Join(candidate.Artists, " ")}
	if candidate.Profile != nil {
		parts = append(parts,
			candidate.Profile.Summary,
			strings.Join(jsonStrings(candidate.Profile.GenresJSON), " "),
			strings.Join(jsonStrings(candidate.Profile.MoodsJSON), " "),
			strings.Join(jsonStrings(candidate.Profile.ScenesJSON), " "),
		)
	}
	text := strings.ToLower(strings.Join(parts, " "))
	matches := 0
	for _, token := range tokens {
		if strings.Contains(text, token) {
			matches++
		}
	}
	if matches == 0 {
		return 0, false
	}
	score := math.Min(float64(matches), 3) * 0.4
	return score, true
}

func intentTokens(mood string) []string {
	mood = strings.ToLower(strings.TrimSpace(mood))
	if mood == "" {
		return nil
	}
	seen := map[string]bool{}
	var tokens []string
	add := func(token string) {
		token = strings.TrimSpace(token)
		if utf8.RuneCountInString(token) < 2 || seen[token] {
			return
		}
		seen[token] = true
		tokens = append(tokens, token)
	}
	add(mood)
	fields := strings.FieldsFunc(mood, func(r rune) bool {
		return r == ' ' || r == '，' || r == ',' || r == '/' || r == '|' ||
			r == '、' || r == '。' || r == '-' || r == '—' || r == '+'
	})
	for _, field := range fields {
		add(field)
		runes := []rune(field)
		for i := 0; i+1 < len(runes); i++ {
			add(string(runes[i : i+2]))
		}
	}
	return tokens
}

func jsonStrings(raw string) []string {
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func jitter(seed int64, songID string) float64 {
	hash := fnv.New64a()
	fmt.Fprintf(hash, "%d|%s", seed, songID)
	return float64(hash.Sum64()%10000) / 10000
}

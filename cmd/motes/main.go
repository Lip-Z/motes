package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Lip-Z/motes/internal/config"
	"github.com/Lip-Z/motes/internal/curate"
	"github.com/Lip-Z/motes/internal/enrich"
	"github.com/Lip-Z/motes/internal/llm"
	"github.com/Lip-Z/motes/internal/ncm"
	"github.com/Lip-Z/motes/internal/store"
	syncengine "github.com/Lip-Z/motes/internal/sync"
	"github.com/Lip-Z/motes/internal/writer"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "已中断。已完成的数据库写入和证据抓取均已保存，可重新运行继续。")
			os.Exit(130)
		}
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printHelp(stdout)
		return nil
	}
	switch args[0] {
	case "help", "--help", "-h":
		printHelp(stdout)
		return nil
	case "version", "--version":
		fmt.Fprintf(stdout, "Motes %s (%s/%s, %s)\n", version, runtime.GOOS, runtime.GOARCH, runtime.Version())
		return nil
	case "status":
		return runStatus(ctx, args[1:], stdout, stderr)
	case "playlists":
		return runPlaylists(ctx, args[1:], stdout, stderr)
	case "sync":
		return runSync(ctx, args[1:], stdout, stderr)
	case "enrich":
		return runEnrich(ctx, args[1:], stdout, stderr)
	case "curate":
		return runCurate(ctx, args[1:], stdout, stderr)
	case "show":
		return runShow(ctx, args[1:], stdout, stderr)
	case "apply":
		return runApply(ctx, args[1:], stdout, stderr)
	default:
		printHelp(stderr)
		return fmt.Errorf("未知命令: %s", args[0])
	}
}

func printHelp(w io.Writer) {
	fmt.Fprint(w, `Motes：本地曲库画像 + 曝光感知排单 + 固定刷新网易云歌单

用法:
  motes <command> [flags]

命令:
  status       查看配置、数据库和 ncm-cli 登录状态
  playlists    列出当前账号创建的歌单（红心歌单会标记）
  sync         同步源歌单、云盘、听歌排行、最近播放和可选证据
  enrich       调用 LLM 批量补全可播曲目的画像标签（断点续跑）
  curate       曝光感知召回 + LLM 精排，生成四幕歌单草稿
  show         查看最新或指定 setlist 的标题、简介与单曲导赏
  apply        把草稿写入固定托管歌单；默认 dry-run
  version      输出版本信息

日常工作流:
  motes status
  motes sync --with-evidence
  motes enrich --batch-size 10 --concurrency 2
  motes curate --mood "晚高峰后慢慢降速" --size 25
  motes show
  motes apply --confirm

子命令帮助:
  motes enrich --help
  motes curate --help
  motes show --help
  motes apply --help

所有命令都支持 --env-file <path>（默认读取 .env，环境变量优先）。
`)
}

type statusReport struct {
	Config      map[string]string `json:"config"`
	DBPath      string            `json:"db_path"`
	Overview    store.Overview    `json:"overview"`
	LastSyncAt  string            `json:"last_sync_at"`
	NCMEntry    string            `json:"ncm_cli_entry"`
	NCMEntryErr string            `json:"ncm_cli_entry_error"`
	NCMLogin    string            `json:"ncm_login"`
	NCMMessage  string            `json:"ncm_message"`
}

func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	envFile := fs.String("env-file", "", "配置文件路径（默认 .env）")
	asJSON := fs.Bool("json", false, "以 JSON 输出（密钥保持脱敏）")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	cfg, err := config.Load(*envFile)
	if err != nil {
		return err
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer db.Close()
	overview, err := db.Overview(ctx)
	if err != nil {
		return err
	}
	lastSync, _, err := db.GetSyncMeta(ctx, "last_sync_at")
	if err != nil {
		return err
	}

	report := statusReport{
		Config:     cfg.Redacted(),
		DBPath:     cfg.DBPath,
		Overview:   overview,
		LastSyncAt: lastSync,
		NCMEntry:   cfg.NCMCLIEntry,
	}
	entry, entryErr := ncm.ResolveEntry(ctx, cfg.NCMCLIEntry)
	if entryErr != nil {
		report.NCMEntryErr = entryErr.Error()
		report.NCMLogin = "unavailable"
	} else {
		report.NCMEntry = entry
		checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		status, loginErr := ncm.NewClient(&ncm.ProcessRunner{NodeBin: cfg.NodeBin, EntryJS: entry}).LoginCheck(checkCtx)
		cancel()
		switch {
		case loginErr != nil:
			report.NCMLogin = "unavailable"
			report.NCMMessage = loginErr.Error()
		case status.Success:
			report.NCMLogin = "logged_in"
			report.NCMMessage = status.Message
		default:
			report.NCMLogin = "not_logged_in"
			report.NCMMessage = status.Message
		}
	}

	if *asJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(report)
	}

	fmt.Fprintln(stdout, "Motes 状态")
	fmt.Fprintf(stdout, "配置文件: %s\n", display(cfg.EnvFile))
	fmt.Fprintf(stdout, "源歌单: %s\n", display(cfg.SourcePlaylistID))
	fmt.Fprintf(stdout, "目标歌单: %s\n", display(cfg.TargetPlaylistID))
	fmt.Fprintf(stdout, "目标名前缀: %s\n", display(cfg.TargetNamePrefix))
	fmt.Fprintf(stdout, "数据库: %s\n", cfg.DBPath)
	fmt.Fprintf(stdout, "  曲目=%d 源歌单=%d 可播=%d 云盘=%d 证据=%d 画像=%d 统计=%d 歌单=%d\n",
		overview.Tracks, overview.SourceTracks, overview.PlayableSource, overview.CloudTracks,
		overview.Evidence, overview.Profiles, overview.Stats, overview.Setlists)
	fmt.Fprintf(stdout, "上次同步: %s\n", display(lastSync))
	fmt.Fprintf(stdout, "Node: %s\n", cfg.NodeBin)
	if entryErr != nil {
		fmt.Fprintf(stdout, "ncm-cli: 不可用：%v\n", entryErr)
	} else {
		fmt.Fprintf(stdout, "ncm-cli: %s\n", entry)
		switch report.NCMLogin {
		case "logged_in":
			fmt.Fprintf(stdout, "登录状态: 已登录（%s）\n", display(report.NCMMessage))
		case "not_logged_in":
			fmt.Fprintf(stdout, "登录状态: 未登录（%s），请先运行 ncm-cli login\n", display(report.NCMMessage))
		default:
			fmt.Fprintf(stdout, "登录状态: 无法检查（%s）\n", display(report.NCMMessage))
		}
	}
	fmt.Fprintf(stdout, "LLM: %s（API Key: %s）\n", display(cfg.LLMBaseURL), configuredText(cfg.LLMAPIKey))
	return nil
}

func runPlaylists(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("playlists", flag.ContinueOnError)
	fs.SetOutput(stderr)
	envFile := fs.String("env-file", "", "配置文件路径（默认 .env）")
	limit := fs.Int("limit", 50, "单页数量")
	offset := fs.Int("offset", 0, "偏移量")
	asJSON := fs.Bool("json", false, "以 JSON 输出")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	cfg, err := config.Load(*envFile)
	if err != nil {
		return err
	}
	entry, err := ncm.ResolveEntry(ctx, cfg.NCMCLIEntry)
	if err != nil {
		return err
	}
	client := ncm.NewClient(&ncm.ProcessRunner{NodeBin: cfg.NodeBin, EntryJS: entry})
	page, err := client.PlaylistsCreated(ctx, *limit, *offset)
	if err != nil {
		return err
	}
	if *asJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(page)
	}
	fmt.Fprintf(stdout, "共 %d 个歌单（limit=%d offset=%d）\n", page.RecordCount, *limit, *offset)
	for _, playlist := range page.Records {
		marker := "  "
		if playlist.SpecialType == 5 {
			marker = "♥ "
		}
		fmt.Fprintf(stdout, "%s%s  id=%s  originalId=%d  曲目=%d\n",
			marker, playlist.Name, playlist.ID, playlist.OriginalID, playlist.TrackCount)
	}
	return nil
}

func runSync(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(stderr)
	envFile := fs.String("env-file", "", "配置文件路径（默认 .env）")
	sourcePlaylistID := fs.String("source-playlist-id", "", "覆盖 SOURCE_PLAYLIST_ID")
	dbPath := fs.String("db-path", "", "覆盖 DB_PATH")
	withEvidence := fs.Bool("with-evidence", false, "为所有尚未抓取的可播曲目补抓歌词/热评")
	evidenceLimit := fs.Int("evidence-limit", 0, "本次最多增量抓取 N 首证据（>0 时自动启用证据抓取）")
	evidenceDelay := fs.Duration("evidence-delay", 250*time.Millisecond, "证据抓取之间的礼貌间隔")
	asJSON := fs.Bool("json", false, "以 JSON 输出同步摘要")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	cfg, err := config.Load(*envFile)
	if err != nil {
		return err
	}
	sourceID := strings.TrimSpace(*sourcePlaylistID)
	if sourceID == "" {
		sourceID = cfg.SourcePlaylistID
	}
	if strings.TrimSpace(*dbPath) != "" {
		cfg.DBPath = strings.TrimSpace(*dbPath)
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer db.Close()

	entry, err := ncm.ResolveEntry(ctx, cfg.NCMCLIEntry)
	if err != nil {
		return err
	}
	client := ncm.NewClient(&ncm.ProcessRunner{NodeBin: cfg.NodeBin, EntryJS: entry})
	syncer := &syncengine.Syncer{
		Store:            db,
		NCM:              client,
		SourcePlaylistID: sourceID,
		EvidenceDelay:    *evidenceDelay,
		Log:              stderr,
	}
	stats, err := syncer.Run(ctx, syncengine.Options{
		WithEvidence:  *withEvidence,
		EvidenceLimit: *evidenceLimit,
		EvidenceDelay: *evidenceDelay,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return fmt.Errorf("同步已中断，已抓取的证据已保存，可重新运行断点续跑: %w", err)
		}
		return err
	}
	if *asJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(stats)
	}
	fmt.Fprintln(stdout, "同步完成")
	fmt.Fprintf(stdout, "源歌单: %s\n", stats.SourcePlaylistID)
	fmt.Fprintf(stdout, "总曲目: %d  可播: %d  灰歌: %d\n", stats.TotalTracks, stats.PlayableTracks, stats.GrayTracks)
	fmt.Fprintf(stdout, "云盘曲目: %d\n", stats.CloudTracks)
	fmt.Fprintf(stdout, "排行命中: 总排行=%d 周排行=%d  最近播放=%d\n", stats.RankAllHits, stats.RankWeekHits, stats.HistoryHits)
	fmt.Fprintf(stdout, "证据: 本次抓取=%d  已抓=%d  待抓=%d\n", stats.EvidenceFetched, stats.EvidenceTotal, stats.EvidencePending)
	fmt.Fprintf(stdout, "完成时间: %s\n", stats.FinishedAt)
	return nil
}

func runEnrich(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("enrich", flag.ContinueOnError)
	fs.SetOutput(stderr)
	envFile := fs.String("env-file", "", "配置文件路径（默认 .env）")
	batchSize := fs.Int("batch-size", 10, "每批送给 LLM 的曲目数")
	concurrency := fs.Int("concurrency", 2, "并发批次数")
	limit := fs.Int("limit", 0, "本次最多处理 N 首；0 表示全部未打标曲目")
	force := fs.Bool("force", false, "覆盖已有非人工覆写画像")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	cfg, err := config.Load(*envFile)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.LLMBaseURL) == "" {
		return fmt.Errorf("LLM_BASE_URL 未配置，请先在 .env 中填写 OpenAI 兼容接口地址")
	}
	if strings.TrimSpace(cfg.LLMEnrichModel) == "" {
		return fmt.Errorf("LLM_ENRICH_MODEL 未配置")
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer db.Close()
	client := llm.NewClient(cfg.LLMBaseURL, cfg.LLMAPIKey, cfg.LLMTimeout)
	enricher := &enrich.Enricher{
		Store:       db,
		LLM:         client,
		Model:       cfg.LLMEnrichModel,
		BatchSize:   *batchSize,
		Concurrency: *concurrency,
		Limit:       *limit,
		Force:       *force,
		Log:         stderr,
	}
	stats, err := enricher.Run(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return fmt.Errorf("打标已中断，已写入的画像会保留，重新运行会从未打标曲目继续: %w", err)
		}
		return err
	}
	fmt.Fprintln(stdout, "打标完成")
	fmt.Fprintf(stdout, "待处理: %d  成功: %d  失败: %d\n", stats.Total, stats.Succeeded, stats.Failed)
	fmt.Fprintf(stdout, "Token: prompt=%d completion=%d total=%d\n",
		stats.PromptTokens, stats.CompletionTokens, stats.TotalTokens)
	return nil
}

func runCurate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("curate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	envFile := fs.String("env-file", "", "配置文件路径（默认 .env）")
	mood := fs.String("mood", "", "听歌意图；留空按当前本地时段自动生成")
	mode := fs.String("mode", "normal", "normal | rediscover | archaeology")
	size := fs.Int("size", 25, "歌单曲目数（10..50）")
	seed := fs.Int64("seed", 0, "可复现抖动种子；0 表示按当前时间随机")
	asJSON := fs.Bool("json", false, "以 JSON 输出 setlist")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if _, err := curate.ParseMode(*mode); err != nil {
		return err
	}
	cfg, err := config.Load(*envFile)
	if err != nil {
		return err
	}
	model := strings.TrimSpace(cfg.LLMCurateModel)
	if model == "" {
		model = strings.TrimSpace(cfg.LLMEnrichModel)
	}
	if model == "" {
		return fmt.Errorf("LLM_CURATE_MODEL 与 LLM_ENRICH_MODEL 都未配置")
	}
	if strings.TrimSpace(cfg.LLMBaseURL) == "" {
		return fmt.Errorf("LLM_BASE_URL 未配置")
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer db.Close()
	client := llm.NewClient(cfg.LLMBaseURL, cfg.LLMAPIKey, cfg.LLMTimeout)
	curator := &curate.Curator{
		Store:  db,
		LLM:    client,
		Model:  model,
		Prefix: cfg.TargetNamePrefix,
		RawDir: filepath.Join(filepath.Dir(cfg.DBPath), "curate-errors"),
		Log:    stderr,
	}
	setlist, err := curator.Run(ctx, curate.CurateOptions{
		Mood: *mood,
		Mode: *mode,
		Size: *size,
		Seed: *seed,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(setlist)
	}
	fmt.Fprintf(stdout, "已生成草稿 #%d\n\n", setlist.ID)
	return printSetlist(ctx, stdout, db, setlist)
}

func runShow(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	envFile := fs.String("env-file", "", "配置文件路径（默认 .env）")
	id := fs.Int64("id", 0, "setlist ID；0 表示最新")
	asJSON := fs.Bool("json", false, "以 JSON 输出")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	cfg, err := config.Load(*envFile)
	if err != nil {
		return err
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer db.Close()
	var setlist *store.Setlist
	if *id > 0 {
		setlist, err = db.GetSetlist(ctx, *id)
	} else {
		setlist, err = db.GetLatestSetlist(ctx)
	}
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("还没有 setlist，请先运行 motes curate")
	}
	if err != nil {
		return err
	}
	if *asJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(setlist)
	}
	return printSetlist(ctx, stdout, db, setlist)
}

func printSetlist(ctx context.Context, w io.Writer, db *store.DB, setlist *store.Setlist) error {
	title := setlist.DisplayTitle()
	fmt.Fprintf(w, "Setlist #%d  %s\n", setlist.ID, title)
	fmt.Fprintf(w, "状态: %s  模型: %s  创建: %s", setlist.Status, display(setlist.Model), setlist.CreatedAt)
	if setlist.AppliedAt != "" {
		fmt.Fprintf(w, "  应用: %s", setlist.AppliedAt)
	}
	fmt.Fprintln(w)
	if setlist.TargetPlaylistID != "" {
		fmt.Fprintf(w, "目标歌单: %s\n", setlist.TargetPlaylistID)
	}
	fmt.Fprintf(w, "简介（%d 字）:\n%s\n", len([]rune(setlist.Description)), display(setlist.Description))
	currentAct := ""
	for index, item := range setlist.Items {
		if item.Act != "" && item.Act != currentAct {
			currentAct = item.Act
			fmt.Fprintf(w, "\n【%s】\n", currentAct)
		}
		track, err := db.GetTrack(ctx, item.SongID)
		name := item.SongID
		artist := ""
		if err == nil {
			name = track.Title
			var artists []string
			if json.Unmarshal([]byte(track.ArtistsJSON), &artists) == nil && len(artists) > 0 {
				artist = strings.Join(artists, " / ")
			}
		}
		line := fmt.Sprintf("%02d. %s", index+1, name)
		if artist != "" {
			line += " — " + artist
		}
		if item.IsRediscovery {
			line += "  [吃灰打捞]"
		}
		if item.Role != "" {
			line += "  [" + item.Role + "]"
		}
		fmt.Fprintln(w, line)
		if item.Reason != "" {
			fmt.Fprintf(w, "    安排: %s\n", item.Reason)
		}
		if item.Narration != "" {
			fmt.Fprintf(w, "    导赏: %s\n", item.Narration)
		}
	}
	return nil
}

func runApply(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("apply", flag.ContinueOnError)
	fs.SetOutput(stderr)
	envFile := fs.String("env-file", "", "配置文件路径（默认 .env）")
	id := fs.Int64("id", 0, "setlist ID；0 表示最新草稿")
	targetID := fs.String("target-playlist-id", "", "覆盖 TARGET_PLAYLIST_ID")
	create := fs.Bool("create", false, "新建一个以前缀开头的歌单再写入")
	confirm := fs.Bool("confirm", false, "确认执行写操作；不传则只展示 diff")
	cooldownDays := fs.Int("cooldown-days", -1, "曝光冷却天数；默认取 COOLDOWN_DAYS（通常 14），0 表示不设冷却")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	cfg, err := config.Load(*envFile)
	if err != nil {
		return err
	}
	cooldownSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "cooldown-days" {
			cooldownSet = true
		}
	})
	if !cooldownSet {
		*cooldownDays = cfg.CooldownDays
	}
	if *cooldownDays < 0 {
		return fmt.Errorf("--cooldown-days 必须是非负整数")
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer db.Close()
	entry, err := ncm.ResolveEntry(ctx, cfg.NCMCLIEntry)
	if err != nil {
		return err
	}
	client := ncm.NewClient(&ncm.ProcessRunner{NodeBin: cfg.NodeBin, EntryJS: entry})
	w := &writer.Writer{
		Store:            db,
		NCM:              client,
		SourcePlaylistID: cfg.SourcePlaylistID,
		TargetPlaylistID: cfg.TargetPlaylistID,
		TargetNamePrefix: cfg.TargetNamePrefix,
		SnapshotDir:      filepath.Join(filepath.Dir(cfg.DBPath), "apply-snapshots"),
		CooldownDays:     *cooldownDays,
		Log:              stderr,
	}
	plan, err := w.Run(ctx, writer.Options{
		SetlistID:        *id,
		TargetPlaylistID: *targetID,
		Create:           *create,
		Confirm:          *confirm,
		CooldownDays:     *cooldownDays,
	})
	if err != nil {
		return err
	}
	if !*confirm {
		fmt.Fprintln(stdout, "DRY-RUN：未传入 --confirm，不会调用任何写接口。")
		fmt.Fprintf(stdout, "setlist: #%d  %s\n", plan.SetlistID, plan.NewTitle)
		if plan.Operation == "create" {
			fmt.Fprintln(stdout, "动作: 新建歌单")
		} else {
			fmt.Fprintf(stdout, "目标歌单: %s  id=%s\n", display(plan.TargetPlaylist), plan.TargetPlaylistID)
			fmt.Fprintf(stdout, "将移出: %d 首\n", plan.RemoveCount)
		}
		fmt.Fprintf(stdout, "将写入: %d 首\n", plan.AddCount)
		fmt.Fprintf(stdout, "新标题: %s\n", plan.NewTitle)
		fmt.Fprintf(stdout, "新简介预览:\n%s\n", previewText(plan.Description, 240))
		fmt.Fprintln(stdout, "确认后请追加 --confirm。")
		return nil
	}
	fmt.Fprintln(stdout, "写入完成，读回校验通过。")
	fmt.Fprintf(stdout, "目标歌单: %s  id=%s\n", display(plan.TargetPlaylist), plan.TargetPlaylistID)
	fmt.Fprintf(stdout, "标题: %s\n", plan.NewTitle)
	if *cooldownDays == 0 {
		fmt.Fprintf(stdout, "曲目: %d 首  冷却: 不设冷却\n", plan.AddCount)
	} else {
		fmt.Fprintf(stdout, "曲目: %d 首  冷却: %d 天\n", plan.AddCount, *cooldownDays)
	}
	if plan.SnapshotPath != "" {
		fmt.Fprintf(stdout, "写前快照: %s\n", plan.SnapshotPath)
	}
	return nil
}

func previewText(text string, limit int) string {
	text = strings.TrimSpace(text)
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}

func display(value string) string {
	if strings.TrimSpace(value) == "" {
		return "(未设置)"
	}
	return value
}

func configuredText(value string) string {
	if strings.TrimSpace(value) == "" {
		return "未配置"
	}
	return "已配置（已脱敏）"
}

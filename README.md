# Motes

> 把吃灰的歌重新放回光里。

Motes 是光柱里漂浮的尘埃，也是曲库里那些沉下去很久、还没被重新看见的歌。它是一个跑在本机的私人音乐工作流：同步网易云曲库与听歌曝光，用 LLM 给可播曲目做离线画像，按“曝光感知 + 吃灰打捞”生成四幕歌单，再安全地刷新到一个固定托管的网易云歌单。

Go 正式版只依赖标准库与 `modernc.org/sqlite`。所有写操作默认 dry-run；没有 `--confirm` 不会调用任何网易云写接口。

![tests](https://github.com/Lip-Z/motes/actions/workflows/test.yml/badge.svg)

## 能力概览

- `sync`：同步源歌单、云盘、总/周听歌排行、最近播放，可选抓取源歌单可播曲目的歌词与热评证据。
- `enrich`：批量调用 OpenAI 兼容模型，为源歌单与云盘中的可播曲目生成 energy、valence、tempo、language、era、genres、moods、scenes、roles、summary、confidence 画像。
- `curate`：曝光感知分桶召回 60~90 首，LLM 精排为 10~50 首的四幕歌单，生成克制有品位的标题、简介、单曲 reason 与 narration。
- `show`：查看最新或指定 setlist 的标题、简介、四幕曲目与单曲导赏。
- `apply`：四重护栏下刷新固定歌单；写前快照、remove、add、reorder、updateName、updateDesc、读回校验、曝光账本一次完成。

## 环境要求

- Windows / macOS / Linux，Go 1.26+。
- `node` 与 `@music163/ncm-cli`，并且已完成 `ncm-cli login`。
- 一个 OpenAI 兼容的 `/chat/completions` 服务；本地 LM Studio、Ollama 网关或云端 API 均可。

```powershell
npm install -g @music163/ncm-cli
ncm-cli login
```

## 安装与配置

```powershell
Copy-Item .env.example .env
go build -o bin/motes.exe ./cmd/motes
```

需要把版本号写进二进制时：

```powershell
go build -ldflags "-X main.version=v0.1.0" -o bin/motes.exe ./cmd/motes
```

编辑 `.env`：

| 变量 | 说明 |
| --- | --- |
| `SOURCE_PLAYLIST_ID` | 只读源歌单加密 ID，日常同步和考古都依赖它 |
| `TARGET_PLAYLIST_ID` | 固定刷新的托管歌单 ID；绝不能等于源歌单 |
| `TARGET_NAME_PREFIX` | 歌单名前缀，默认 `Motes`，例如 `MM·` 也可以 |
| `DB_PATH` | SQLite 路径，默认 `data/motes.db` |
| `NCM_CLI_ENTRY` | `ncm-cli` 的 `dist/index.js` 路径；留空自动探测 |
| `NODE_BIN` | Node 可执行文件，默认 `node` |
| `LLM_BASE_URL` | 可填 `https://api.example.com/v1` 或完整的 `/v1/chat/completions` |
| `LLM_API_KEY` | API Key；本地无鉴权服务可留空 |
| `LLM_ENRICH_MODEL` | 打标模型 |
| `LLM_CURATE_MODEL` | 排单/导赏模型；留空回退打标模型 |
| `LLM_TIMEOUT_SECONDS` | LLM 单次超时，默认 120 秒 |
| `COOLDOWN_DAYS` | 写入后的曝光冷却天数，默认 14；`0` 表示不设冷却 |

进程环境变量优先于 `.env`。所有命令都支持 `--env-file <path>`。

## 日常工作流

```powershell
# 1. 检查配置、登录与本地库存
.\bin\motes.exe status

# 2. 同步源歌单、云盘、排行、最近播放，并抓取歌词/热评证据
.\bin\motes.exe sync --with-evidence

# 3. 离线打标；中断后重新运行会自动从未打标曲目继续
.\bin\motes.exe enrich --batch-size 10 --concurrency 2

# 4. 生成歌单草稿
.\bin\motes.exe curate --mood "晚高峰后慢慢降速" --mode normal --size 25

# 5. 查看标题、简介和单曲导赏
.\bin\motes.exe show

# 6. 先看 diff（不会写任何东西）
.\bin\motes.exe apply

# 7. 确认刷新固定托管歌单
.\bin\motes.exe apply --confirm
```

## 命令说明

### `status` / `playlists` / `sync`

```powershell
.\bin\motes.exe status
.\bin\motes.exe status --json
.\bin\motes.exe playlists --limit 50 --offset 0
.\bin\motes.exe sync
.\bin\motes.exe sync --with-evidence
.\bin\motes.exe sync --evidence-limit 50 --evidence-delay 250ms
```

`sync` 会重建源歌单位置、刷新云盘标记与排行快照。`--with-evidence` 抓取源歌单内所有尚未抓取的可播曲目；`--evidence-limit N` 适合分批慢慢补。云盘曲目没有可靠的歌词/热评来源，因此证据抓取只覆盖源歌单。

### `enrich`

```powershell
.\bin\motes.exe enrich
.\bin\motes.exe enrich --batch-size 10 --concurrency 2 --limit 100
.\bin\motes.exe enrich --force
```

- 只处理源歌单与云盘中的 `play_flag = 1 AND visible = 1` 曲目；只在排行/最近播放里出现、但不在源歌单或云盘中的曲目不会浪费 LLM 调用。
- 默认跳过已有画像和 `manual_override = 1` 的曲目；`--force` 只覆盖非人工画像。
- 每批最多 10 首（可调），并发送 `song_id/title/artists/album/duration/is_cloud/source_position/纯音乐/歌词摘要/热评摘要`。
- 对无歌词且不熟悉的云盘冷门歌，代码会把 `confidence` 上限压到 `0.4`，避免模型编造曲风或背景。
- 单批失败不会中断整个任务；失败的曲目下次运行会自动重试。
- 中断后已写入的画像均保留，重新运行即断点续跑。

### `curate`

```powershell
.\bin\motes.exe curate
.\bin\motes.exe curate --mood "深夜独处，声音要近" --size 25
.\bin\motes.exe curate --mode rediscover --seed 42
.\bin\motes.exe curate --mode archaeology --size 30
```

- `normal`：熟歌锚点 20% + 主题匹配 30% + 吃灰打捞 30% + 反差 10% + 收尾 10%。
- `rediscover`：吃灰打捞提升到 55%，适合救回长期没出现的歌。
- `archaeology`：按 `source_position` 越靠后越早收藏，优先早期压箱底曲目。
- 硬过滤 `play_flag=1 AND visible=1 AND manual_block=0`；冷却期默认排除，候选不足 60 首时自动放宽并告警。
- 最近播放、本周常听、近期已排会降权；久未出现、意图匹配、画像置信度高会加分。
- 候选池按艺人限流，避免单个歌手霸屏。
- 没有画像也能降级召回，但会提醒先跑 `enrich` 效果更好。

生成规则：

- 四幕：起 / 承 / 转 / 合。
- 同一艺人最多 2 首，前 4 首不重复艺人。
- 至少 1/3 来自吃灰打捞。
- 标题必须以 `TARGET_NAME_PREFIX` 开头，UTF-8 总字节 ≤ 56（约 18 个汉字以内）；网易云歌单名实测约 58 字节封顶。
- 简介写入网易云 `describe`，总长 ≤ 850 字符（校验上限 950），必须像电台主理人或黑胶内页手记，禁止工业报幕套话。
- 每首的 `reason` 与 `narration` 存在本地 `setlist_items`，供 `show` 查看。
- 首次输出不合法时会把具体违例反馈给 LLM 修复一次；仍失败则报错，原始响应保存到 `data/curate-errors/`。

### `show`

```powershell
.\bin\motes.exe show
.\bin\motes.exe show --id 12
.\bin\motes.exe show --json
```

打印 setlist 标题、简介、状态、四幕曲目表、吃灰标记、单曲安排理由与导赏。

### `apply`

```powershell
.\bin\motes.exe apply
.\bin\motes.exe apply --id 12
.\bin\motes.exe apply --target-playlist-id <其他托管歌单>
.\bin\motes.exe apply --create
.\bin\motes.exe apply --confirm
.\bin\motes.exe apply --confirm --cooldown-days 21
.\bin\motes.exe apply --confirm --cooldown-days 0
```

默认写入 `TARGET_PLAYLIST_ID`；`--create` 会先新建一个以前缀开头的歌单再写入。

写前会再次确认 setlist 中每首曲目仍在本地曲库且当前可播，避免把已变灰或已下架的曲目写进歌单。

刷新模式四重护栏（必须全部通过）：

1. 目标 ID 非空，且不等于 `SOURCE_PLAYLIST_ID`。
2. 目标必须出现在当前账号创建的歌单列表中，且 `specialType != 5`（不是红心歌单）。
3. 目标当前名称必须包含 `TARGET_NAME_PREFIX`。
4. 未传 `--confirm` 只展示 diff，不调用任何写接口。

`--confirm` 后执行：

1. 保存写前 JSON 快照到 `data/apply-snapshots/<时间>-<setlistId>.json`。
2. `remove` 清空旧歌。
3. `add` 写入新 setlist。
4. `reorder` 按精确顺序重排。
5. `updateName` 更新标题；若不含前缀会自动前置拼接。
6. `updateDesc` 写入 AI DJ 简介。
7. 读回歌单曲目、标题与详情，校验数量、顺序和标题一致。
8. 标记 setlist 为 applied，写 `apply_runs`，更新 `served_count`、`last_served_at`、`cooldown_until`。

新建歌单模式如果中途失败，也会写入一条失败状态的 `apply_runs`，并在错误里保留已创建的目标歌单 ID，方便排查或手动清理。

## 数据与目录

- `data/motes.db`：本地曲库、证据、画像、曝光统计、setlist、apply_runs。
- `data/apply-snapshots/`：每次写入前的歌单快照。
- `data/curate-errors/`：两次校验失败时保留的原始 LLM 响应。
- `bin/motes.exe`：构建产物。

`data/`、`.env`、`.key/`、`demo.zip` 均不应提交到版本库。程序不会主动删除这些文件。

## 安全与隐私

- 所有日志、错误信息和 `status` 输出都会对 `LLM_API_KEY`、`NCM_APP_SECRET` 脱敏。
- apply 默认 dry-run，只有 `--confirm` 才写网易云。
- 刷新模式绝不会写入源歌单或红心歌单，也不会写入名称不含前缀的普通个人歌单。
- 所有单元测试使用 `t.TempDir()` 与 mock，不接触真实数据库、`.env` 或账号。

## 常见问题

**候选池为空**

先运行 `sync`，确认 `SOURCE_PLAYLIST_ID` 正确、源歌单里有可播曲目。

**LLM 返回 400 且提示不支持 response_format**

客户端会自动去掉 `response_format` 重试一次；如果仍失败，检查模型名与接口地址。

**云盘冷门歌画像很保守**

这是刻意设计。无歌词且信息不足时 `confidence <= 0.4`，避免编造。可以给这类歌手动补画像并设置 `manual_override = 1`。

**apply 提示目标歌单名称不含前缀**

说明 `TARGET_PLAYLIST_ID` 可能指到了普通个人歌单。请先在网易云把目标歌单改名，或换回正确的托管歌单。

**apply 提示曲目当前不可播**

草稿生成后曲目可能已变灰或下架。先运行 `sync`，再重新 `curate`；`apply` 不会强行写入不可播曲目。

**候选不足导致放宽冷却**

曲库可播曲目较少或大部分都在冷却期。可继续积累 `sync`、降低 `curate --size`，或等待冷却结束。

**apply 写到一半失败**

目标歌单可能已被清空或只写入了一部分。`data/apply-snapshots/` 里保留了写前的曲目 ID 与顺序，可按快照在网易云手动恢复，或用 `ncm-cli` 按原 ID 重新添加。

## 验证

```powershell
go vet ./...
go test ./...
go build -o bin/motes.exe ./cmd/motes
.\bin\motes.exe --help
.\bin\motes.exe enrich --help
.\bin\motes.exe curate --help
.\bin\motes.exe show --help
.\bin\motes.exe apply --help
```

## 项目结构

```text
cmd/motes/            CLI 入口与子命令
internal/config/      .env 与配置解析
internal/ncm/         ncm-cli 进程驱动与读写方法
internal/store/       SQLite 迁移与查询
internal/sync/        曲库、排行、证据同步
internal/llm/         OpenAI 兼容双模型客户端
internal/enrich/      批量离线打标
internal/curate/      曝光感知召回与 LLM 精排
internal/writer/      固定刷新写入器与四重护栏
```

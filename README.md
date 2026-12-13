# Motes

![tests](https://github.com/Lip-Z/motes/actions/workflows/test.yml/badge.svg)

一个跑在本地的网易云音乐选歌工具。它会把你的源歌单、云盘和听歌记录同步到本地 SQLite，用 LLM 给歌做标签，再结合你的心情和听歌记录排出一份新歌单，写回到网易云里的固定歌单。

纯 Go 实现（只依赖标准库和 `modernc.org/sqlite`），写歌单默认只做预览，不加 `--confirm` 不会改动网易云里的任何内容。

## 为什么做这个

平台的推荐算法终究是为日活和留存服务的，作为一个听歌杂食、无明确喜好，又有点贪心的人，越攒越大的红心歌单里，沉着好多曾经很喜欢的歌，但自己打捞起来太费心了，不如让 AI 帮帮忙——给它们擦擦身上的灰，朝花夕拾，也是一种幸福。

项目叫 Motes（浮尘），也是这个意思。

## 快速开始

开始之前需要准备：

- Go 1.26+（支持 Windows / macOS / Linux）
- Node.js（用来运行网易云 CLI）
- 一个 OpenAI 兼容的 `/chat/completions` 接口（云端 API，或本地 LM Studio / Ollama 都可以）

下面命令以 `./bin/motes` 为例，Windows 下对应 `.\bin\motes.exe`。

### 1. 安装并登录 `ncm-cli`

```bash
npm install -g @music163/ncm-cli
ncm-cli login
```

### 2. 编译 `motes`

```bash
go build -o bin/motes ./cmd/motes
# Windows:
# go build -o bin/motes.exe ./cmd/motes
```

### 3. 找到你的源歌单 ID

先列出你账号下创建的歌单（带 `♥` 的是红心歌单）：

```bash
./bin/motes playlists
```

记下想用来挑歌的源歌单的 `id=`（32 位字符串）。

### 4. 配置 `.env`

复制一份 `.env.example` 为 `.env`：

```bash
cp .env.example .env
# Windows PowerShell: Copy-Item .env.example .env
```

首次运行只需先填下面几项：

```env
SOURCE_PLAYLIST_ID=<上面查到的源歌单 ID>
LLM_BASE_URL=https://api.example.com/v1
LLM_API_KEY=<你的 API Key，本地无鉴权可留空>
LLM_ENRICH_MODEL=<打标用的模型名>
```

> `TARGET_PLAYLIST_ID` 可以先留空，第 5 步直接用 `apply --create` 让程序新建一个托管歌单，建好后再把返回的 ID 填回 `.env`。

### 5. 跑通第一份歌单

```bash
# 检查配置和登录状态
./bin/motes status

# 同步源歌单、云盘和听歌记录；--with-evidence 会顺带抓取歌词和热评，让打标更准
./bin/motes sync --with-evidence

# 调用 LLM 给可播曲目打标（支持随时 Ctrl+C 中断，重新运行会接着跑）
./bin/motes enrich

# 按心情生成一份 25 首的歌单草稿
./bin/motes curate --mood "晚高峰后慢慢降速" --size 25

# 查看生成的标题、简介、曲目顺序和每首歌的导赏
./bin/motes show

# 先预览将要写入的内容（默认 dry-run，不会改动网易云）
./bin/motes apply --create

# 确认无误后正式创建并写入歌单
./bin/motes apply --create --confirm
```

写入成功后，终端会打印新建的 `目标歌单` ID。把它填进 `.env` 的 `TARGET_PLAYLIST_ID`，以后就可以一直刷新这份歌单，不用每次新建了。

## 日常使用

平时想换一份歌单时，只需要三步：

```bash
./bin/motes curate --mood "深夜独处，声音要近" --size 25
./bin/motes show
./bin/motes apply --confirm
```

最近新收藏了不少歌、或者隔了一段时间想更新听歌记录时，再补跑一次增量同步和打标就行：

```bash
./bin/motes sync --with-evidence
./bin/motes enrich
```

## 命令说明

所有命令都支持 `--env-file <path>` 指定配置文件（默认读取 `.env`，进程环境变量优先）。

### `status` / `playlists` / `sync`

```bash
./bin/motes status [--json]
./bin/motes playlists [--limit 50] [--offset 0] [--json]
./bin/motes sync [--with-evidence] [--evidence-limit 50] [--evidence-delay 250ms]
```

- `status`：查看当前配置、本地曲库数量、`ncm-cli` 路径和登录状态。
- `playlists`：列出当前账号创建的歌单和对应 ID。
- `sync`：同步源歌单曲目顺序、云盘曲目、总/周听歌排行和最近播放。
  - `--with-evidence` 会为源歌单里还没抓过的可播曲目补抓歌词与热评。
  - 曲库很大时可以用 `--evidence-limit 50` 分批抓，配合 `--evidence-delay` 控制请求间隔。
  - 云盘曲目没有稳定的歌词/热评来源，因此不会抓证据。

### `enrich`

```bash
./bin/motes enrich [--batch-size 10] [--concurrency 2] [--limit 100] [--force]
```

给源歌单和云盘中的可播曲目批量生成标签（风格、情绪、能量、年代、语种、适用场景、简介和置信度等）：

- 只处理源歌单与云盘里当前可播的歌，不会浪费 token 去打标只出现在排行/历史里的歌。
- 默认跳过已有标签和人工覆写（`manual_override = 1`）的曲目；加 `--force` 会重跑非人工标签。
- 遇到没歌词也不熟悉的云盘冷门歌，程序会把置信度上限压到 `0.4`，防止模型胡编背景。
- 单批失败不会中断整轮任务，中断后已写进数据库的结果都会保留，下次运行自动接着来。

### `curate`

```bash
./bin/motes curate [--mood "听歌意图"] [--mode normal|rediscover|archaeology] [--size 25] [--seed 42] [--json]
```

从本地曲库先按规则筛出 60~90 首候选，再交给 LLM 精排成 10~50 首（默认 25 首）的歌单草稿。`--mood` 留空时会按当前时段自动给一个方向。

三种模式：

- `normal`（默认）：熟歌 20% + 贴合主题 30% + 吃灰打捞 30% + 反差 10% + 收尾 10%。
- `rediscover`：把吃灰打捞提高到 55%，专捞很久没被听到的歌。
- `archaeology`：优先从源歌单靠后的位置挑歌，专挖早期压箱底的老收藏。

排单时的基本约束：

- 只选当前可播且未被手动拉黑的曲目；最近听过或本周常听的会降权，刚写入过且还在冷却期内的默认跳过（候选不足 60 首时会自动放宽并提示）。
- 没跑过 `enrich` 也能降级选歌，不过先打完标签效果会好很多。
- 整份歌单按「起 / 承 / 转 / 合」排顺序，至少 1/3 是吃灰打捞曲目，同一歌手最多出现 2 首且前 4 首不重复。
- 自动生成带 `TARGET_NAME_PREFIX` 前缀的标题（控制在 56 UTF-8 字节以内，适配网易云约 58 字节的上限）、歌单简介（≤ 850 字）以及每首歌的选曲理由和导赏。
- 如果 LLM 第一次输出不符合规则，程序会把具体问题反馈给它自动修一次；两次都失败时，原始响应会保存在 `data/curate-errors/` 方便排查。

### `show`

```bash
./bin/motes show [--id 12] [--json]
```

查看最新（或指定 ID）歌单草稿的标题、简介、分组曲目表、吃灰标记以及每首歌的安排理由和导赏。

### `apply`

```bash
./bin/motes apply [--id 12] [--target-playlist-id <ID>] [--create] [--confirm] [--cooldown-days 14]
```

- 不带 `--confirm` 时只会打印预览，不会调用任何网易云写接口。
- 默认刷新 `.env` 里的 `TARGET_PLAYLIST_ID`；加 `--create` 会新建一个带前缀的歌单再写入。
- `--cooldown-days` 控制这批歌写入后的冷却天数（默认读 `COOLDOWN_DAYS`，填 `0` 表示不设冷却）。
- 写入前会再次核对曲目是否依然可播，避免把已经变灰或下架的歌写进去。

## 防误写保护

为了避免误改自己的红心歌单或普通个人歌单，`apply` 在刷新模式下必须同时满足以下条件才会写入：

1. 目标歌单 ID 非空，且不等于 `SOURCE_PLAYLIST_ID`。
2. 目标歌单属于当前账号创建，且不是红心歌单。
3. 目标歌单当前名称包含 `TARGET_NAME_PREFIX`（默认 `Motes`）。
4. 命令显式传了 `--confirm`。

确认写入后，程序会先把旧歌单内容快照到 `data/apply-snapshots/`，再依次清空旧歌、写入新歌、重排顺序、更新标题和简介；写完后还会读回网易云校验数量、顺序和标题是否一致，最后把这批歌记入冷却期。新建模式如果中途失败，报错里也会给出已经创建的歌单 ID，方便清理。

另外，所有日志、报错和 `status` 输出都会对 `LLM_API_KEY` 等密钥做脱敏处理。

## 配置项（`.env`）

| 变量 | 必填 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `SOURCE_PLAYLIST_ID` | 是 | - | 只读源歌单的 32 位加密 ID，用 `motes playlists` 获取 |
| `TARGET_PLAYLIST_ID` | 刷新时必填 | - | 固定刷新的托管歌单 ID，不能和源歌单相同 |
| `TARGET_NAME_PREFIX` | 否 | `Motes` | 歌单标题前缀，也用于写入前核验目标歌单 |
| `LLM_BASE_URL` | 是 | - | OpenAI 兼容地址，填到 `/v1` 或完整的 `/v1/chat/completions` 都行 |
| `LLM_API_KEY` | 按需 | 空 | API Key；本地无鉴权模型可留空 |
| `LLM_ENRICH_MODEL` | 是 | - | 打标模型 |
| `LLM_CURATE_MODEL` | 否 | 同上 | 排单与写导赏用的模型，留空则沿用 `LLM_ENRICH_MODEL` |
| `LLM_TIMEOUT_SECONDS` | 否 | `120` | 单次 LLM 请求超时（秒） |
| `COOLDOWN_DAYS` | 否 | `14` | 写入后的默认冷却天数，`0` 表示不设冷却 |
| `DB_PATH` | 否 | `data/motes.db` | 本地 SQLite 数据库路径 |
| `NCM_CLI_ENTRY` | 否 | 自动探测 | `@music163/ncm-cli` 的 `dist/index.js` 绝对路径 |
| `NODE_BIN` | 否 | `node` | Node.js 可执行文件路径 |

## 常见问题

**提示候选池为空**

先跑一次 `sync`，确认 `SOURCE_PLAYLIST_ID` 填得对，且源歌单里有当前可播的歌。

**LLM 返回 400，提示不支持 `response_format`**

程序会自动去掉 `response_format` 重试一次；如果还是报错，检查模型名和 `LLM_BASE_URL` 是否正确。

**云盘里的冷门歌标签很保守**

这是有意为之。没有歌词又缺背景信息时，置信度会被压在 `0.4` 以下，避免模型瞎编。确实需要的话，可以在数据库里手动补标签并把 `manual_override` 设为 `1`。

**`apply` 提示目标歌单名称不含前缀**

大概率是 `TARGET_PLAYLIST_ID` 指到了普通个人歌单。去网易云给托管歌单加上前缀（默认 `Motes`），或者换回正确的 ID。

**`apply` 提示曲目当前不可播**

草稿生成后，里面有歌变灰或下架了。重新跑一次 `sync` 和 `curate` 即可。

**提示候选不足、自动放宽了冷却**

说明曲库里可播曲目偏少，或者大部分歌刚听过还在冷却期。可以调小 `curate --size`，或者过几天再排。

**`apply` 写到一半失败了**

写前快照保存在 `data/apply-snapshots/` 里，记录了原来的曲目 ID 和顺序，可以按快照恢复。

## 本地数据与开发

本地产生的文件默认都在 `data/` 下（已在 `.gitignore` 中忽略）：

- `data/motes.db`：曲库、歌词/热评证据、标签、听歌统计、歌单草稿与写入记录
- `data/apply-snapshots/`：每次刷新前的旧歌单快照
- `data/curate-errors/`：LLM 输出连续两次校验失败时的原始响应

代码结构：

```text
cmd/motes/            CLI 入口与子命令
internal/config/      .env 与配置解析
internal/ncm/         ncm-cli 调用封装
internal/store/       SQLite 迁移与查询
internal/sync/        曲库、排行、证据同步
internal/llm/         OpenAI 兼容客户端
internal/enrich/      批量打标
internal/curate/      候选召回与 LLM 排单
internal/writer/      歌单写入与防误写校验
```

运行测试或带版本号构建（所有单元测试均基于临时目录和 mock，不会碰真实数据库或账号）：

```bash
go vet ./...
go test ./...
go build -ldflags "-X main.version=v0.1.0" -o bin/motes ./cmd/motes
```

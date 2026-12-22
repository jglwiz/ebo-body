---
name: ebo_body
description: 通过本机纯 Go 后台服务与命令行客户端直接操作局域网内的 Enabot EBO SE 机器人底层身体能力，包括查询电量/电气遥测与真实开关参数、480P/1080P 画质切换、实时拍照看路、世界模型级剧集录制（机载声画硬件时钟、纯视频分段 MP4、独立无损 8 kHz 音频、线级全量控制流、事件打标、作废标记与容器校验）及离线因果帧对齐与延迟诊断、安全短时移动与平滑多段轨迹移动、避障卡死检测、自动回充/离座、唤醒休眠、切换夜视与功能开关，以及随时释放单会话给手机官方 ROLA 应用。用于底层硬件直控、排障调试或采集、校验训练剧集；不负责空间定位、房间记忆、自主探索建图与跨房间导航（此类任务使用 `ebo_brain` 技能），也不用于修改桥接源码、逆向 APK 或提取凭据。
---

# EBO SE 局域网机器人控制与世界模型采集

入口：本技能同目录下的 `bin/ebo.exe`（纯 Go 单文件，无需 Python 或 WSL2；通过同目录 `bin/ebo.config.json` 中的 `repo_root` 自动定位本机项目配置、原生桥接后台与离线脚本）。所有子命令均返回 UTF-8 JSON，包含 `ok` 字段与具体结果或报错原因。

在 Windows PowerShell 中按以下方式定位并调用入口：

```powershell
$skillDir = '<本 SKILL.md 所在目录>'
$ebo = Join-Path $skillDir 'bin\ebo.exe'
& $ebo status
```

## API 清单

### 1. CLI 子命令（`ebo.exe`，统一返回 UTF-8 JSON）

全局可选前置参数：`--repo <项目根目录>`、`--url <服务地址>`（默认自动读取同目录 `ebo.config.json` 与 `EBO_PORT`，默认 `http://127.0.0.1:18580`）。

| 子命令 | 主要参数与默认值 | 自动拉起/续期 | 用途与关键返回 |
| --- | --- | --- | --- |
| `status` | 无 | 否（纯只读） | 查询服务是否运行及设备在线/唤醒/电量/充电/电压/画质/录像/空闲倒计时 |
| `telemetry` | `--connect=false` | 可选 | 查询完整遥测（电池电压/电流、状态位、心跳、消息计数、画质、真实参数、录像状态，并标明 EBO SE 固件不上报 IMU） |
| `params` | `--refresh=true`、`--keys <逗号列表>` | 是（120s 空闲） | 通过 RDT 主动读取设备真实参数（避障/防跌落/速度/夜视/眼灯/巡逻/休眠/音量/时区等） |
| `quality` | `get` \| `set <1080p\|480p\|480p_low>`、`--output <绝对路径>` | 是（120s 空闲） | 查询或切换实时视频清晰度档位（1080P 为 1920×1080，录像期间禁止切换），可选附带新画质抓拍 |
| `speed` | `get` \| `set <1..100\|slow\|medium\|fast>` | 是（120s 空闲） | 读取或设置机载移动速度档位（`control-speed`）并读回确认值 |
| `start` | `--mode native\|wsl`（默认 `native`）、`--distro <名>`、`--idle-release <秒>`（默认 `0` 不自动释放） | 显式启动 | 启动后台服务并等待机器人连上 |
| `close` | 无 | 否 | 先安全收尾录像并释放机器人单会话，再优雅关闭后台与流媒体子进程 |
| `release` | 无 | 否 | 先安全收尾录像，再暂停桥接并释放机器人唯一客户端会话给手机 ROLA 应用 |
| `reconnect` | 无 | 是（120s 空闲） | 重新接管机器人连接并等待建连 |
| `snapshot` | `--output <绝对路径>`（或位置参数）、`--fresh=true`、`--wake=false` | 是（120s 空闲） | 抓取实时 JPEG（按当前画质为 848×480 或 1920×1080）并返回尺寸、字节、`mean_luma`、`low_light`、`monochrome` |
| `record` | `start [--dir <绝对目录>] [--tag <标签>] [--notes <备注>] [--audio=true] [--max-duration 300]` \| `stop [--discard] [--reason <原因>]` \| `status` \| `marker [--label <标签>] [--note <说明>]` \| `discard [--reason <原因>] [--undo]` \| `verify <剧集目录>` | `start` 是；其余否 | 服务端托管世界模型级剧集录制（默认输出 `<repo_root>\local\recordings\ep-YYYYMMDD-HHMMSS[-<tag>]\`），涵盖纯视频分段 MP4、默认独立无损 8 kHz WAV、逐帧硬件时间戳、线级全量控制流、未节流遥测/打标与停录自动校验；录像期间冻结空闲自动释放 |
| `move` | `--ly <-0.8..0.8>`、`--rx <-0.8..0.8>`、`--duration <0.05..2.0>`（默认 `0.4`）、`--max-speed`、`--max-duration`、`--detect-stall=false`、`--output <绝对路径>`、`--settle-ms 350` | 是（120s 空闲） | 执行受限短时移动（正 `ly` 前进，负 `rx` 左转），可选视觉卡死检测与结束后自动抓拍新帧 |
| `trajectory` | `--steps 'ly:rx:dur,...'`（PowerShell 推荐）或 `--segments '<JSON>'` / `--segments-file <路径>`、`--max-speed 0.8`、`--max-total-duration 15`、`--detect-stall=true`、`--output <绝对路径>`、`--settle-ms 350` | 是（120s 空闲） | 连续平滑执行多段速度/转向动作（段间不急停，适合边走边录），保留安全上限与 `stop` 即时中断，默认回传视觉变化度与卡死提示 |
| `stop` | 无 | 否 | 立即中断进行中的移动/轨迹并连发零速帧紧急刹车 |
| `dock` | `--wait=false`、`--timeout 45`、`--output <绝对路径>` | 是（120s 空闲） | 发送自动回充；开启 `--wait` 轮询直至确认充电（`charge > 0`）或超时 |
| `undock` | `--output <绝对路径>`、`--settle-ms 450` | 是（120s 空闲） | 从充电座轻柔前移离座，可选附带新画面 |
| `wake` | 无 | 是（120s 空闲） | 唤醒休眠中的机器人并等待恢复视频帧 |
| `sleep` | 无 | 是（120s 空闲） | 令机器人进入休眠模式 |
| `toggle` | `<eyes\|night\|avoid\|fall\|patrol> <on\|off>`、`--output <绝对路径>`、`--settle-ms`（夜视默认 `3500`，其余 `400`） | 是（120s 空闲） | 切换设备功能开关并返回机器人双向确认结果，可选附带复拍 |
| `panel` | 无 | 否 | 返回本机网页遥控面板与 RTSP 地址（绝不输出凭据） |

### 2. 底层本地 HTTP API（默认 `http://127.0.0.1:18580`，Basic 认证）

`ebo.exe` 通过以下本地接口与原生 Windows / WSL2 后台通信（除 `/sleep.svg` 外均需 Basic 认证；标注“仅原生”的扩展接口由原生 Windows 纯 Go 后端提供）：

| 方法与路径 | 说明 |
| --- | --- |
| `GET /info` | 查询后端类型、在线/唤醒/暂停状态、帧数、音频、电量/电压/电流、画质、参数缓存、录像状态、空闲倒计时与 RTSP 地址（不续期空闲计时） |
| `GET /telemetry` | （仅原生）完整结构化遥测快照（电气量、状态位、心跳、消息计数、画质、参数、录像与 IMU 支持声明） |
| `GET /params` | （仅原生）读取设备真实参数（`?refresh=1` 主动经 RDT 查询，可选 `?keys=...`） |
| `GET /events` | （仅原生）Server-Sent Events（SSE）实时遥测、控制、画质与录像事件流 |
| `GET /quality`、`POST /quality` | （仅原生）查询或切换视频画质档位（`1080p` / `480p` / `480p_low`；录像进行中返回 409） |
| `GET /speed`、`POST /speed` | （仅原生）读取或设置机载速度档位（`1..100` 或 `slow`/`medium`/`fast`） |
| `GET /snapshot.jpg` | 从内存最新关键帧解码 JPEG；原生端支持 `?fresh=1` 等待新帧 |
| `POST /record/start`、`POST /record/stop`、`GET /record/status`、`POST /record/marker`、`POST /record/discard` | （仅原生）启停、查询、实时打标与作废标记世界模型级剧集目录（独立纯视频分段 MP4、无损 8 kHz WAV、逐帧索引、全量线级控制流、未节流遥测与停录自动校验） |
| `POST /move` | 按 JSON `{ly, rx, duration, detect_stall}` 执行短时移动并自动停车 |
| `POST /trajectory` | （仅原生）按 JSON `{segments: [{ly, rx, duration}...], detect_stall}` 平滑连续执行多段运动（总时长上限 20s，可被 `/stop` 中断） |
| `POST /drive` | 连续驾驶速度帧（支持可选 `client_seq`/`client_ts_ms`，超过 350 ms 未续发自动看门狗刹车，全部线级捕获入 `controls.jsonl`） |
| `POST /stop` | 立即中断进行中的移动/轨迹并连发零速帧急停 |
| `POST /action/{name}` | 执行 `wake`、`sleep`、`dock`、`undock`、`eyes_on/off`、`night_on/off`、`avoid_on/off`、`fall_on/off`、`patrol_on/off` |
| `POST /connection/stop` | 先优雅收尾录像，再释放机器人单会话给手机 ROLA 应用（网页端录像中受保护返回 409） |
| `POST /connection/start` | 恢复机器人连接并重置空闲计时 |
| `POST /shutdown` | 优雅收尾录像、关闭原生 Windows 后台并释放会话与子进程 |
| `GET /`、`GET /sleep.svg` | 共享暗色网页与桌面遥控面板（支持连续驾驶、独立三项限速、手动保持连接、画质切换、录像健康状态条、快捷键 `M` 打标与一键作废）与休眠占位图 |
| `POST /whep`、`GET /hls/{path}` | 网页端 WebRTC SDP 协商与 HLS 分段流代理 |

## 会话生命周期与单客户端规则

EBO SE 同一时刻仅允许 **1 个** 客户端连接（桥接在线时手机端官方 ROLA 应用无法同时看图）：

- **`status` / `telemetry` / `record status` / `record verify` 只读不拉起**：服务未运行时返回 `running: false`（`record verify` 纯离线校验本地目录），不会悄悄启动后台。
- **按需自动拉起与 120 秒空闲自动释放**：调用拍照、控制、参数、画质、录像或重连命令时，若后台未运行会自动拉起原生 Windows 桥接（默认监听本地 `18580` 端口）并开启 **120 秒无操作自动释放机器人单会话**；录像或连续轨迹运行期间自动冻结空闲倒计时，不会录到一半断流。
- **后台录像进程保活提示**：在部分由 Windows 作业对象回收子进程的短命令执行器中，若需跨多条命令长时间录像，应先确保桥接已作为常驻后台运行（例如通过 `start_bridge.ps1` 或独立持久终端启动），避免自动拉起的临时子进程随单条短命令退出被连带终止。
- **手动释放与关闭**：用户明确要切回手机 ROLA 应用时调用 `release`；彻底停掉后台时调用 `close`。两者都会先优雅收尾进行中的录像以确保剧集目录完整可用。

## 世界模型级剧集录制、校验与离线帧对齐

1. **画质档位**：支持 `480p_low`（848×480 低码率）、`480p`（848×480 默认）与 `1080p`（1920×1080 高清）。**录像进行中禁止切换画质**，如需录制 1080P 须先切换画质再开始录像；任务结束后可按需切回 `480p`。
2. **剧集目录结构（`ebo.worldmodel.v1`）**：
   - 省略 `--dir` 时自动落盘到 `<repo_root>\local\recordings\ep-YYYYMMDD-HHMMSS[-<tag>]\`；显式传入 `--dir` 时必须为绝对路径。
   - 目录内包含 6 个文件：
     - `manifest.json`：统一时钟锚点、初始参数/遥测快照、作废标记（`discarded` / `discard_reason`）与停录自动 `ffprobe` 容器校验报告（`verification`）。
     - `video.mp4`：纯视频分段零重编码 H.265（以机载硬件毫秒时钟作为 90 kHz PTS，0.000 ms 漂移，抗异常断电）。
     - `audio.wav`：默认开启的独立无损 8 kHz 单声道 16-bit PCM 音频（纯 Go 解码 G.711 A-law，可用 `--audio=false` 关闭）。
     - `frames.jsonl`：逐帧机载硬件时间戳、循环帧号、机载/传输丢帧计数与宿主机单调收帧时刻。
     - `controls.jsonl`：每条真实发出 RDT 控制帧的发包/确认单调时刻、RTT、指令源、动作向量与当前机载速度/避障/防跌落上下文（完整覆盖 `/drive`、看门狗自动刹车、`move`、`trajectory`、`stop` 及功能开关）。
     - `telemetry.jsonl`：未节流 ~1 Hz 电池电气遥测、状态位、参数变化、音频硬件时钟同步点（`audio_sync`）与事件打标（`marker`）。
3. **边走边录、打标、作废与校验**：视频接收（通道 0）与控制（通道 1）完全并行。录制期间随时可用 `record marker` 写入事件标记（不中断驾驶）；若本次采集失误可在停录时传 `--discard`，或在录像中/停录后调用 `record discard [--reason ...] [--undo]` 切换作废标记；停录后可用 `record verify` 离线复核：

```powershell
# 切换至 1080P 并确认画面清晰、路径安全
& $ebo quality set 1080p --output "$env:TEMP\ebo\ebo-1080p.jpg"

# 启动剧集录制（省略 --dir 则默认存入 <repo_root>\local\recordings\ep-...）
& $ebo record start --tag "livingroom" --notes "free roam" --audio=true --max-duration 120
& $ebo trajectory --steps "0.35:0:0.8,0.25:0.35:0.8" --output "$env:TEMP\ebo\ebo-after-tour.jpg"
& $ebo record marker --label "turn_end" --note "clean corner"
& $ebo record stop

# 离线核验单个剧集目录（替换为实际输出的 episode_dir）
& $ebo record verify "<episode_dir>"
```

4. **离线批量巡检、因果帧对齐与只读延迟诊断（`scripts/ebo_dataset.py`）**：
   通过同目录 `bin\ebo.config.json` 读取 `repo_root` 定位项目内离线脚本（纯 Python 标准库，导出 `.npz` 时需 `numpy`）：

```powershell
$repoRoot = (Get-Content (Join-Path $skillDir 'bin\ebo.config.json') -Raw | ConvertFrom-Json).repo_root
$datasetPy = Join-Path $repoRoot 'scripts\ebo_dataset.py'

# 1. 核验单个剧集或整个录像根目录
python $datasetPy inspect (Join-Path $repoRoot 'local\recordings')

# 2. 逐帧因果对齐（默认 --lag-ms 0 不做时间平移，保留真实因果顺序由世界模型自行学习响应延迟）
#    自动完成滑窗下包络去抖、机载声画硬件起点校准、350ms 看门狗衰减 ZOH + 帧间均值动作与丢帧断裂标记
python $datasetPy align "<剧集目录>" --out "<剧集目录>\aligned.jsonl"

# 3. 只读诊断物理命令到画面位移的响应延迟（不修改任何采集数据）
python $datasetPy measure-lag "<剧集目录>"
```

## 拍照观察与暗光处理

抓拍图片路径与显式指定的剧集 `--dir` 路径**必须是绝对路径**（例如 `%TEMP%\ebo\ebo-<时间戳>-<用途>.jpg` 或用户指定的绝对目录，父目录不存在时自动创建），避免覆盖历史文件。

- **必须实际查看图片**：拍完后必须用图像读取工具打开并检查照片内容，不能只凭 `ok: true` 或亮度指标判断画面清晰、前方无障碍或已找到目标。
- **休眠不静默打扰**：默认 `snapshot` 与 `record start` 在机器人休眠时会返回失败并提示处于休眠状态；仅在用户明确要看画面/录像且同意唤醒时，传 `--wake` 或先执行 `& $ebo wake`。
- **新帧保证**：`snapshot` 默认开启 `--fresh=true`，确保返回请求之后新采集的画面。
- **暗光与夜视**：当 `snapshot.quality.low_light` 为 `true` 且确实需要看清暗处环境时，可开启夜视并等待曝光稳定后复拍：

```powershell
& $ebo toggle night on --output "$env:TEMP\ebo\ebo-night.jpg"
& $ebo toggle night off
```

## 移动、回充与安全规程

**所有移动操作必须遵守“先看图 -> 受限移动 -> 再看图”闭环**：

1. **移动前先拍照看路**：执行 `move`、`trajectory` 或 `undock` 前，先拍一张当前画面并实际查看，确认前方/转向方向无明显障碍、阶梯或易碰倒物品。
2. **默认安全限幅、平滑轨迹与避障卡死检测**：
   - `move` 默认速度限制 `[-0.8, 0.8]`、单次时长 `0.05..2.0` 秒；附加 `--detect-stall` 时会对比移动前后帧亮度均值差（`visual_change_mad`），低于阈值时标记 `possible_stall: true`。
   - `trajectory` 支持连续多段速度/转向指令（段间无缝衔接不急停，默认总时长上限 15 秒、硬上限 20 秒，默认开启卡死检测），随时可用 `stop` 立即中断。
   - 若画面显示机头紧贴墙面或家具腿（常见前部紫红色 ToF 红外光斑）或 `possible_stall: true`，固件避障可能同时阻止前进与近距原地转向，应先小步后退（`--ly -0.4 --duration 0.6`）拉开距离，看图确认脱困后再转向开阔区域。
3. **离座与自动回充**：`undock` 用于从充电座轻柔前移；任务完成后如机器人已离座，应引导并调用 `dock --wait` 确认回到充电座（`charge > 0`），不要在移动后任其滞留在原地耗电。
4. **功能开关与真实状态**：支持 `eyes`（眼灯）、`night`（夜视）、`avoid`（自动避障）、`fall`（防跌落）与 `patrol`（巡逻），可用 `params` 查询设备真实当前值。除用户明确要求外，不要在无人看守或夜间随意开启 `patrol on`；临时关闭 `avoid` 或 `fall` 测试后须立即恢复开启。

## 临时抓拍与录像清理

- 中间观察抓拍与临时测试录像默认保存于 `$env:TEMP\ebo\`（或用户指定的绝对路径），使用带时间戳与用途的唯一文件名。
- 仅在最终回复中展示需要给用户查看的关键图片或剧集路径，中间过程图只用于观察。
- 每次运行本技能涉及该专用临时目录时，可顺带检查其中超过 **7 天** 且符合本技能命名规则的临时文件，逐一移入 Windows 回收站（不递归、不永久删除）；若无法移入回收站则停止清理并告知用户。

## 保密与排障边界

- **严禁泄露凭据**：不得读取、打印、复述或记录任何本地设备凭据或访问密码文件（`config/bridge.env`、`config/bridge_access.json`、`config/config.json`、`config/captured_creds.json`）。`ebo.exe` 内部自行加载认证信息且从不回显。
- **排障定位**：若遇到连接超时或 HTTP 401/503，先执行 `status` 确认服务与连接状态；常见原因包括手机端 ROLA 应用正占用单会话、机器人未处于同一二层局域网（跨网段需改用 `start --mode wsl`），或机器人处于休眠态。服务日志位于项目目录的 `local/runtime/win-bridge.err.log`。

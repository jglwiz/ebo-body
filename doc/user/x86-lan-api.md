# EBO SE x86 非模拟器局域网桥接与 API 使用手册

验证日期：2026-12-21（原生 Windows 运动帧分批确认与双摇杆连续转向升级）；2026-12-20（世界模型级采集升级）；2026-11-26（WSL2 备选方案）。适用设备：Enabot EBO SE，运行主机：**Windows x86_64（原生纯 Go，默认）** 或 **Windows x86_64 WSL2（`Ubuntu-22.04`）/ x86_64 Linux**。技术选型、协议适配细节与踩坑记录见 [整体设计与排障记录](../dev/design.md) 与 [原生 Windows 纯 Go 协议验证与方案 B 实现参考](../dev/native-windows-tutk-protocol.md)。

## 选择运行方案

两套方案对外提供完全一致的网页遥控面板、HTTP 控制 API、RTSP/WebRTC/HLS 视频流与命令行工具，仅底层连接方式和运行前提不同：

| 方案 | 启动参数 | 适用场景 | 额外本地依赖 |
| --- | --- | --- | --- |
| **纯 Go · Windows 原生（默认）** | `-Mode native`（可省略） | 日常 Windows 零虚拟化直连（同局域网，满血 WebRTC/RTSP/录像） | 仅需 4 项凭据 + 本机 `ffmpeg.exe` + 可选 `local/bin/go2rtc.exe` |
| **纯 Go · WSL2 / Linux 原生** | `-Mode wsl-go` | 保持 WSL2 默认 NAT 不改配置，在 WSL2 内部非 root 独立跑纯 Go 服务端与全部新能力（Windows 侧 `127.0.0.1:18580` 同样直接可访） | 仅需 4 项凭据 + WSL2 内 `ffmpeg` + 可选 Linux 版 `go2rtc`（免闭源库、免防火墙放行） |
| **官方 TUTK 库 · 仅 WSL2（备选）** | `-Mode wsl` | 跨公网、严格 VLAN 隔离无法单播直达机器人，或需 MQTT Discovery | 需 5 项凭据 + `local/vendor/`（TUTK/bionic/`ioctl9930.bin`）+ WSL2 依赖 |

> 说明：若采用“Windows 跑 `-Mode native` 服务端、WSL2 内工具跨网关直连 Windows 宿主机”的混合模式，本机 Windows Defender / Hyper-V 防火墙默认会拦截 WSL2 到宿主机的入站 TCP；若不愿改动防火墙，直接选用 `-Mode wsl-go` 即可在 WSL2 内部与 Windows 浏览器双向免配置互通。

## 运行前提与本地文件

启动前需确保对应的本地私有材料已就位（均已被 `.gitignore` 忽略，不提交版本库）。一次性提取步骤见 [凭据与本地依赖提取指南](credential-extraction.md)：

### 通用配置（两套方案共用）

- `config/bridge.env`：机器人连接凭据与桥接服务环境变量（模板见 [config/bridge.env.example](../../config/bridge.env.example)）。原生模式仅需填写 `EBO_UID`、`EBO_AUTHKEY`、`EBO_IDENTITY`、`EBO_TOKEN` 4 项；WSL2 模式需额外填写 `EBO_LICENSE`。
- `config/bridge_access.json`：网页控制台与 RTSP 流访问凭据（模板见 [config/bridge_access.example.json](../../config/bridge_access.example.json)，供 `scripts/ebo_cli.py` 与契约测试读取）。

### 原生 Windows 模式前提（默认，零 WSL）

- **桥接二进制**：`local/bin/ebo-win-bridge.exe`（若尚未编译且本机已安装 Go 1.24+ 或配置 `EBO_GO_BIN`，首次执行 `start_bridge.ps1` 会自动编译 [bridges/windows/](../../bridges/windows/go.mod)）。
- **FFmpeg（用于实时抓拍与向 `go2rtc` 推流）**：加入系统 `PATH`，或在 `config/bridge.env` 中设置 `EBO_FFMPEG_BIN`（也会自动扫描常见本地路径与当前 Python/Conda 环境）。
- **go2rtc（可选，用于 RTSP / WebRTC / HLS）**：将原生 Windows 版 `go2rtc.exe` 放入 `local/bin/go2rtc.exe`（或加入 `PATH` / 设置 `EBO_GO2RTC_BIN`）。缺失时 HTTP 控制与 `/snapshot.jpg` 仍可正常工作，仅禁用实时视频流转发。

### WSL2 模式前提（备选，跨网段/NAT）

- `local/vendor/lib/`：4 个 32 位 ARM TUTK 4.3.9.1 动态库（`libTUTKGlobalAPIs.so`、`libIOTCAPIs.so`、`libRDTAPIs.so`、`libAVAPIs.so`）。
- `local/vendor/bionic/`：8 个 32 位 ARM Android bionic 运行库及链接器（`linker`、`libc.so`、`libm.so`、`libdl.so`、`libc++.so`、`liblog.so`、`libstdc++.so`、`libnetd_client.so`）。
- `local/vendor/ioctl9930.bin`：1016 字节机器人开流控制载荷。
- WSL2（默认 `Ubuntu-22.04`，可通过 `-Distro` 参数切换）需安装以下依赖：

```bash
sudo apt-get update && sudo apt-get install -y --no-install-recommends qemu-user ffmpeg python3-pip
sudo pip3 install fastapi "uvicorn[standard]" paho-mqtt
sudo mkdir -p /opt/ebo
curl -fsSL "https://github.com/bluenviron/mediamtx/releases/download/v1.19.0/mediamtx_v1.19.0_linux_amd64.tar.gz" | sudo tar -xz -C /opt/ebo mediamtx
sudo chmod +x /opt/ebo/mediamtx
```

## 启动、切换与停止

在仓库根目录下的 Windows PowerShell 中执行（启动任一模式前会自动停止另一模式，避免端口和机器人单会话冲突）：

```powershell
# 1. 启动默认纯 Go Windows 原生方案（零 WSL）
powershell -ExecutionPolicy Bypass -File ./scripts/start_bridge.ps1

# 如修改了 Go 源码，可强制重新编译后再启动
powershell -ExecutionPolicy Bypass -File ./scripts/start_bridge.ps1 -Rebuild

# 2. 启动纯 Go WSL2 原生方案（默认 NAT 免改配置、免闭源库、自动交叉编译并在 WSL2 非 root 运行）
powershell -ExecutionPolicy Bypass -File ./scripts/start_bridge.ps1 -Mode wsl-go
powershell -ExecutionPolicy Bypass -File ./scripts/start_bridge.ps1 -Mode wsl-go -Rebuild

# 3. 切换为 WSL2 官方 TUTK 动态库备选方案（默认发行版 Ubuntu-22.04，可用 -Distro 指定其他名称）
powershell -ExecutionPolicy Bypass -File ./scripts/start_bridge.ps1 -Mode wsl
powershell -ExecutionPolicy Bypass -File ./scripts/start_bridge.ps1 -Mode wsl -Distro Ubuntu

# 4. 停止桥接服务并释放机器人会话（默认 -Mode all，也可指定 native / wsl-go / wsl）
powershell -ExecutionPolicy Bypass -File ./scripts/stop_bridge.ps1
```

## 接口与常用操作

服务启动后在本机默认 `18580` 端口暴露以下入口（需使用 `config/bridge_access.json` 中的 Basic 认证账号密码，`/sleep.svg` 除外；如需修改端口可在 `config/bridge.env` 设置 `EBO_PORT`）：

- **网页遥控面板**. 在 [本机完整遥控页](http://127.0.0.1:18580/) 查看实时视频并驾驶. [桌面入口与操作说明](#本机桌面快捷方式)介绍连接保留、录像和紧急停止.
- **状态查询**：`GET /info`（`backend` 标识 `windows-native` 或 `wsl`，以及在线状态、唤醒状态、帧数、音频、电量/电压/电流、画质、参数缓存、录像状态、空闲自动释放倒计时、RTSP 地址）
- **详细遥测、参数同步与事件流（仅原生）**：`GET /telemetry`（电池电气量、状态位、心跳、消息计数、画质、参数与 IMU 支持声明）、`GET /params?refresh=1`（按名主动读取设备真实参数）、`GET /events`（SSE 实时遥测与控制事件流）
- **画质与速度控制（仅原生）**：`GET/POST /quality`（查询或切换 `1080p` / `480p` / `480p_low`，录像期间返回 409）、`GET/POST /speed`（读取或设置机载速度档位 `1..100` 或 `slow`/`medium`/`fast`）
- **实时抓拍**：`GET /snapshot.jpg`（直接从服务端最新 HEVC 关键帧实时解码 JPEG，随当前画质输出 848×480 或 1920×1080；原生端支持 `?fresh=1` 等待请求之后的新帧）
- **本地世界模型级剧集录制（仅原生，schema `ebo.worldmodel.v1`）**：`POST /record/start`、`POST /record/stop`、`GET /record/status`、`POST /record/marker`、`POST /record/discard`。每次录像生成独立剧集目录 `local/recordings/ep-YYYYMMDD-HHMMSS[-<tag>]/`，包含纯视频零重编码分段 HEVC MP4（`video.mp4`，以机载硬件时钟为 90 kHz PTS，0.000 ms 误差）、默认开启的独立无损 8 kHz PCM 音频（`audio.wav`）、逐帧索引（`frames.jsonl`）、线级全量控制流（`controls.jsonl`，覆盖 `/drive`、看门狗、`move`、`trajectory`、`stop` 及开关）、未节流遥测与标记流（`telemetry.jsonl`）以及停录自动 `ffprobe` 校验报告（`manifest.json`）。录像期间冻结空闲自动释放。
- **离线校验与帧对齐工具**：[scripts/ebo_dataset.py](../../scripts/ebo_dataset.py) 提供 `inspect`（单剧集或批量核验）、`align`（基于滑动下包络与机载硬件时钟将动作、动力学参数、电气遥测、音频采样与标记对齐到每一视频帧，默认 `--lag-ms 0` 不人为平移原始时间戳）与 `measure-lag`（只读物理响应延迟诊断）。
- **网页实时流代理**：`POST /whep`（WebRTC SDP 协商）、`GET /hls/ebo/index.m3u8`（HLS 备选流）
- **移动、平滑轨迹与急停**：`POST /move`（可选 `detect_stall` 视觉卡死检测）、`POST /trajectory`（仅原生，多段平滑连续运动，总时长硬上限 20 秒，可被 `/stop` 中断）、`POST /drive`（带 350 ms 断连自动急停看门狗）、`POST /stop`
- **动作与开关**：`POST /action/{name}`（支持 `wake`、`sleep`、`dock`、`undock`、`eyes_on`/`eyes_off`、`night_on`/`night_off`、`avoid_on`/`avoid_off`、`fall_on`/`fall_off`、`patrol_on`/`patrol_off`）
- **会话释放、重连与关闭**. `POST /connection/stop` 将连接交给手机. Windows 原生端在录像时拒绝浏览器的释放和休眠请求, 返回 409. 命令行明确释放会先结束录像. `POST /connection/start` 重新接管, `POST /shutdown` 结束录像并停止原生服务. `POST /viewing` 供已认证的网页在可见且正在播放时报告观看状态, 不会唤醒或重新接管设备.
- **RTSP 视频流**：`rtsp://<流账号>:<流密码>@127.0.0.1:8554/ebo`
- **交互式 API 文档（仅 WSL2 FastAPI 模式）**：`http://127.0.0.1:18580/docs`

### 纯 Go 命令行客户端与本地 Skill（推荐，零 Python 依赖）

执行一次安装脚本即可编译 `local/bin/ebo-win-bridge.exe` 与 `local/bin/ebo-cli.exe`，并将技能包部署至本机技能目录（所有命令统一输出 UTF-8 JSON，自动按需隐藏拉起后台并在 120 秒无操作后自动释放机器人单会话）：

- **凭据隔离设计**：安装后的技能目录（如 `.agents/skills/ebo_body/`）仅包含 `SKILL.md`、`bin/ebo.exe` 与记录项目根目录路径的 `bin/ebo.config.json`，**不复制、不存放任何密码或设备密钥**。调用时由 `ebo.exe` 按 `ebo.config.json` 定位回仓库根目录，仅在进程内存中按需读取：
  - 本机 HTTP Basic 认证凭据：`config/bridge_access.json`（缺失时回退至 `config/bridge.env` 中的 Web 访问项，亦支持环境变量 `EBO_ACCESS_JSON` 覆盖）。
  - 机器人设备连接凭据（由后台 `ebo-win-bridge.exe` 读取）：`config/bridge.env`（亦支持同名环境变量覆盖）。
  - 上述私有配置文件均由仓库 `.gitignore` 忽略，且 CLI 与服务端均不会在输出或日志中回显明文凭据。

```powershell
# 构建并安装为本机工作区局部 Skill（.agents/skills/ebo_body，默认 -Scope local）
powershell -ExecutionPolicy Bypass -File ./scripts/install_skill.ps1

# 部署到全局 Codex（~/.codex/skills/ebo_body 及工作区 codex/skills/ebo_body）与 AGY CLI / T3（~/.gemini/config/skills/ebo_body）
powershell -ExecutionPolicy Bypass -File ./scripts/install_skill.ps1 -Scope global

# 一键同时同步局部与全部全局目标（如二进制已编译可附加 -SkipBuild）
powershell -ExecutionPolicy Bypass -File ./scripts/install_skill.ps1 -Scope all -SkipBuild

# 常用命令（以 local/bin/ebo-cli.exe 或技能目录下 bin/ebo.exe 为例）
./local/bin/ebo-cli.exe status
./local/bin/ebo-cli.exe telemetry
./local/bin/ebo-cli.exe params --refresh
./local/bin/ebo-cli.exe quality set 1080p --output "$env:TEMP\ebo\now-1080p.jpg"
./local/bin/ebo-cli.exe record start --tag "livingroom" --audio=true --max-duration 120
./local/bin/ebo-cli.exe trajectory --steps "0.35:0:0.8,0:0.35:0.5" --output "$env:TEMP\ebo\after-tour.jpg"
./local/bin/ebo-cli.exe record marker --label "turn_done" --note "clean corner"
./local/bin/ebo-cli.exe record stop
./local/bin/ebo-cli.exe record verify ./local/recordings/<episode_dir>
python ./scripts/ebo_dataset.py inspect ./local/recordings/<episode_dir>
python ./scripts/ebo_dataset.py align ./local/recordings/<episode_dir> --out ./local/recordings/<episode_dir>/aligned.jsonl
./local/bin/ebo-cli.exe snapshot --output "$env:TEMP\ebo\now.jpg"
./local/bin/ebo-cli.exe move --ly 0.35 --rx 0 --duration 0.4 --detect-stall --output "$env:TEMP\ebo\moved.jpg"
./local/bin/ebo-cli.exe toggle night on --output "$env:TEMP\ebo\night.jpg"
./local/bin/ebo-cli.exe dock --wait --timeout 45 --output "$env:TEMP\ebo\docked.jpg"
./local/bin/ebo-cli.exe release
./local/bin/ebo-cli.exe close
```

### Python 命令行客户端（跨平台备选）

[scripts/ebo_cli.py](../../scripts/ebo_cli.py) 自动读取 `config/bridge_access.json`：

```powershell
# 查询状态与实时抓拍
python ./scripts/ebo_cli.py status
python ./scripts/ebo_cli.py snapshot ./now.jpg

# 若机器人处于休眠状态，先发送唤醒指令恢复实时画面
python ./scripts/ebo_cli.py action wake

# 短时移动、急停与自动回充
python ./scripts/ebo_cli.py move --ly 0.4 --rx 0 --duration 0.3
python ./scripts/ebo_cli.py stop
python ./scripts/ebo_cli.py action dock

# 释放给手机 ROLA 应用 / 重新接管
python ./scripts/ebo_cli.py release
python ./scripts/ebo_cli.py reconnect

# 运行跨后端统一接口契约测试（仅用 Python 标准库）
python ./test/test_http_contract.py --expect-backend windows-native --with-reconnect
python ./test/test_http_contract.py --expect-backend wsl
```

## 本机桌面快捷方式

双击 Windows 桌面的 **EBO SE 遥控** 会自动打开最大化遥控窗口. 本机入口自动登录, 原网页地址保留密码保护. 它会按需启动本机原生桥接, 已释放连接时会重新连接 EBO. 机器人只有一个客户端会话, 手机正在使用时不要同时接管.

- 看到 "休眠中" 表示登录已完成, EBO 正在休眠. 需要实时画面时点 "唤醒". 打开窗口本身不会唤醒、移动或录像.
- **Skydive 看哪里**. 保持窗口可见, 左侧是直播, 右侧是控制区. 窄窗口改为上下排列. 先确认视频左上角显示 "直播中" 和近期帧率. 顶部 "已连接" 仅说明设备会话已建立. "Skydive 全双工驾驶" 是界面用途标记, 看不到 Skydive 是否已经接管. 全屏看视频时可按 Esc 返回.
- **连续驾驶**. 按住前进, 同时按左转或右转, 松开转向后继续直行. 松开前进而保持转向则切回原地转向. 支持键盘方向键、屏幕多点触控和模拟摇杆. 右上角显示当前输入, 底部参考线随转向改变, 可关闭 "方向参考". 参考线无法识别障碍、门槛或车轮打滑.
- **调整转向幅度**. 在方向键和紧急停止之间调节三条滑块. "前进后退" 默认 40%, "原地转向" 默认 15%, "行进中转向" 默认 10%, 后退时也用行进中转向. 各项可独立调至 1% 至 80%, 加减按钮每次调 1 个百分点. 滑块获得焦点时方向键只调数值, 要用方向键驾驶请先移开焦点. 这些百分比限制网页发出的指令, 不修改机载速度. 实际转角还取决于按住时间和地面情况, 数值过低可能转不动.
- **记住设置**. 修改自动保存. 同一台电脑的桌面入口和普通浏览器分别保存, 普通浏览器还区分浏览器配置和网页地址. 可在 "更多功能" 里点 "恢复默认驾驶设置" 重置三项, 不影响设备功能开关.
- **停车**. 松开全部方向键或摇杆即请求停车. 紧急时按空格或点红色 "紧急停止". 窗口失焦、网页隐藏或画面停滞时会清除驾驶输入. 视频恢复后需重新按下. "停止回充" 会让 EBO 短暂前移, 只在回充期间且前方安全时使用.
- **画面卡住时**. 先松开摇杆或方向键. 网页会尝试自动恢复. "重连视频" 只重建当前播放器, 保留机器人连接及正在进行的录像. 确认左上角帧率和画面正常再继续驾驶.
- **仅直播**. Windows 原生面板显示 "开始录像" 时, 网页只播放摄像头画面, 不生成本地录像或时间轴文件. 直播没有 5 分钟时限. 移动和重连视频不会自动开始录像.
- **手动连接**. 已连接时打开 "保持连接". 已断开时点 "手动连接" 会一并打开. 同一桥接的所有窗口共用这项设置. 最小化或关闭窗口也会占用机器人连接, 手机接管前要点 "断开连接". 关掉开关会恢复原空闲策略, 重新计时. 主动断开或重启桥接会清除手动模式. 双击桌面快捷方式仍自动登录并连接.
- **边走边录与采集打标**. 先点 "开始录像", 确认视频左上角出现实时录制健康条 (显示已录时长、帧数、指令数、标记数; 若检测到机载/网络丢帧会变琥珀色提示) 后再驾驶. 录像期间可在不中断连续驾驶的情况下点 "打标" 或按键盘 `M` 键写入时间戳事件标记, 若本次采集出现失误可点 "作废" 切换作废标记 (仅记录在剧集清单中, 方便训练过滤). 网页录像期间不能休眠、切换画质或交还手机. 默认录 5 分钟, 到时如果摇杆、方向控制或轨迹仍在运行, 会继续录到检测到停车, 每秒检查一次, 单次最长 60 分钟. 手动停止仍立即生效. 不会因开始驾驶而自动开启录像. 明确指定录像时长的命令仍按指定时限结束. 机器人断电、无线网络中断或硬盘写入失败都可能导致缺帧.
- **普通连接**. 需要交还手机时先停止录像, 再点 "断开连接". 由快捷方式启动的桥接在空闲 120 秒后自动释放. 可见窗口正在播放新画面、录像或运动时保持连接. 已运行的桥接沿用原空闲时限.
- 私有配置放在项目的 `config/bridge_access.json`. 启动器按自己的安装位置定位它, 无需手动选择. 文件缺失、格式损坏、网页账号或密码为空以及认证失败都会阻止进入面板. 只在本机修复配置, 不要把它复制到桌面、网页目录或快捷方式参数中. 使用其他浏览器直接访问时仍需自行登录.
- 该入口只支持本机默认端口 18580 和本项目的 Windows 原生桥接. 如果提示无法核实桥接, 检查原生程序位置、端口占用及网页认证设置. 切换到 WSL 后请按下节手动登录.

安装位置为项目内 `local/bin/panel/EboPanel.exe`. 运行依赖 Windows x64、.NET 10 桌面运行时及 Edge WebView2. 已有原生桥接的电脑可用 .NET 10 SDK 运行[快捷方式安装脚本](../../scripts/install_panel.ps1), 从[启动器项目](../../scripts/panel/EboPanel.csproj)重新构建并在系统当前的桌面上创建入口. 重建前请关闭遥控窗口. 若不再使用, 关闭窗口后将桌面快捷方式移入回收站即可, 无需修改桥接密码.

## 网页登录与眼灯自检

完整遥控页和眼灯自检页用途不同.

- **看视频和控制 EBO**. 在电脑浏览器中打开 [完整遥控页](http://127.0.0.1:18580/). 如果显示 "Unauthorized", 表示本次请求没有通过网页认证. 使用本机私有桥接配置中的网页账号和密码, 不使用 ROLA 账号. 内置浏览器可能不弹出登录框, 可以在 Edge 或 Chrome 中直接打开. 登录后如显示 "已断开连接", 点 "手动连接" 或 "重新连接". 休眠时没有实时视频, 需要看画面时才点 "唤醒". 结束后可点 "休眠" 恢复休眠, 再点 "断开连接" 释放连接.
- **仅测试眼灯**. Windows 本机需有 Python 3.10 或更新版本和已构建的原生桥接及命令行客户端. 运行[本机测试服务](../../scripts/eye_check.py)会打开[眼灯测试页](http://127.0.0.1:18581/). 该服务仅监听本机, 不提供摄像头或移动控制. 打开页面只看最近一次测试结果. 点击 "测试眼灯" 才会按需连接设备, 如果眼灯原本已开则跳过. 否则开启并读回, 等待 2 秒后关闭并复核. 休眠时设置变化不保证看得到灯光. 若提示未确认关闭, 请从完整遥控页的 "更多功能" 中检查 "眼灯" 并恢复关闭.
- 眼灯测试开始后可以刷新网页, 后台仍会尝试恢复. 等待结果前不要强制结束测试进程. 服务在最后一次打开页面或开始测试约 30 分钟后退出. 退出后重启服务即可再次使用. 本机测试结果不证明 Skydive 已接管浏览器.

## 实机验证范围与限制

完整的逐次实机测试流水、时间点与排障原始记录归档于本机忽略目录 `local/cases/`，以下保留已验证的通用能力结论与限制边界：

- **运动帧分批确认与双摇杆连续转向（2026-12-21）**：将全视频帧每 8 包中途进度确认与 45 ms 补确认周期整合入原生纯 Go 桥接，并将连续控制切换为官方双摇杆模式，消除连续行进中第二次同向转向失效与原地轻点猛甩。实测 1080P 运动大 P 帧（26~55 包）拼包中位延迟降至 49.8 ms（改前 126.5~131.7 ms），原生实时到达起动延迟中位降至约 243~251 ms；连续转向与原地微调平滑收敛，离线容器校验与对齐全量通过（0 ms 最大 PTS 误差、0 丢帧）。
- **480P / 1080P 实时画质切换防花屏（2026-12-21）**：按关键帧分辨率参数（SPS）真实变更精确重置本地预览连接，并将转码探测放宽至 `1 MB / 500 ms` 以完整容纳 1080P 关键帧；网页端切换画质后自动重建 WebRTC 会话，连续多轮 `480P ↔ 1080P` 切换画面清晰无花屏。
- **世界模型级剧集采集与离线对齐（2026-12-20）**：在 480P 与 1080P 下验证纯视频零重编码分段 HEVC MP4（机载 90 kHz 硬件时钟，容器最大 PTS 误差 `0.000 ms`、0 字节错配）、独立无损 8 kHz PCM 音频、线级全量控制流、事件打标、作废标记与 `scripts/ebo_dataset.py` 离线校验对齐闭环，可自动检出机载循环帧号断帧并在对齐表中标出。
- **Windows 桌面遥控入口、连续驾驶与手动保持连接（2026-12-19）**：验证自动登录 WebView2 桌面入口、H.264 按需转码与停帧自愈、前进/原地转向/行进中转向三档独立限幅持久化、350 ms 服务端看门狗及多轮释放/重连闭环。低速小幅度原地转向受地面静摩擦与避障影响存在死区，不建议按固定时长开环换算固定转角，应结合实时画面闭环调整。
- **双后端基线与长时烤机（2026-11-26 至 2026-11-27）**：
  - 原生纯 Go 后端完成 18 分钟连续拉流烤机（32,713 帧、实机自然跨越 16 位收包序号回绕、0 断线无内存泄漏）、12 项设备参数按名读回、SSE 事件流、平滑多段轨迹、视觉卡死检测、无光夜视切换及自动回充闭环；固件实测不上报 IMU/测距/轮圈数（接口显式标明 `imu_supported: false`）。
  - WSL2 官方库备选方案完成与原生模式一键互斥切换、HTTP 契约测试、RTSP/抓拍、电池遥测及基础移动回充回归验证。
- **已知限制与注意事项**：
  - 机器人同一时间仅允许 **1 个** 客户端会话；桥接在线时手机端 ROLA 应用无法同时连接，需先释放会话。
  - 机器人处于休眠模式时视频帧数为 `0`（`/snapshot.jpg` 返回 503），执行 `wake` 后即可恢复实时视频与抓拍。
  - 无光环境下开启夜视（`night_on`）会触发红外补光与黑白夜视；白天或强光下不会切黑白。自主巡逻与自动避障在复杂环境中的长期无人值守行为需谨慎使用。

返回 [项目总览](../../README.md) · 查看 [凭据与本地依赖提取指南](credential-extraction.md) · 查看 [整体设计与排障记录](../dev/design.md) · 查看 [原生 Windows 协议实现参考](../dev/native-windows-tutk-protocol.md)。

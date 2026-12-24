# ebo-body

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](LICENSE)

面向 **Enabot EBO SE** 的零手机、零安卓模拟器局域网硬件桥接与底层身体控制项目，默认采用 **纯 Go 原生直连（Windows / WSL2 / Linux x86_64）**，同时保留 **WSL2 官方 TUTK 库备选方案**。对外统一提供本地 HTTP 控制 API、实时 JPEG 抓拍、RTSP/WebRTC/HLS 视频流、深色网页/桌面遥控驾驶舱、世界模型级音视频与动作剧集录制，以及零依赖纯 Go Agent CLI。

> **双仓分工**：本仓库 **`ebo-body`** 专注底层硬件协议、实时视频流、遥测、剧集录制与安全运动执行；上层空间记忆、实时视觉定位、自由探索建图与跨房间导航位于独立兄弟仓库 [**`ebo-brain`**](https://github.com/jglwiz/ebo-brain)，两者通过本机 HTTP API 与 SSE 事件流完全解耦协作。

## 系统架构

```mermaid
flowchart LR
  subgraph Clients["上层调用方"]
    Web["网页 / Windows 桌面遥控驾驶舱"]
    CLI["纯 Go CLI / ebo_body Skill"]
    Brain["兄弟仓库 ebo-brain (可选)"]
  end

  Clients -->|"HTTP Basic (:18580) · SSE · WHEP/HLS"| Bridge{"统一启停入口 (三模式互斥)"}

  Bridge -->|"-Mode native / wsl-go (默认)"| GoBridge["纯 Go 跨平台桥接 (零闭源库)"]
  Bridge -->|"-Mode wsl (跨网段备选)"| WslBridge["WSL2 官方 TUTK 桥接"]

  GoBridge -->|"最新关键帧 -> ffmpeg"| Snap["实时抓拍 /snapshot.jpg"]
  GoBridge -->|"HEVC 裸流 -> go2rtc"| Stream["RTSP / WebRTC / HLS 直播"]
  GoBridge -->|"硬件时钟 + 线级控制"| Rec["世界模型剧集录制 (ebo.worldmodel.v1)"]
  GoBridge <-->|"局域网 UDP 发现 + RDT MAVLink"| Robot["Enabot EBO SE"]

  WslBridge <-->|"qemu-arm + bionic + TUTK"| Robot
  WslBridge -->|"HEVC -> mediamtx"| Stream
```

## 遥控驾驶舱与采集界面

![ebo-body 遥控驾驶舱与采集界面示意图](doc/assets/cockpit-overview.svg)

*图示为脱敏矢量示意图（画面区采用 AI 生成的虚构客厅视角，不含真实室内照片）。宽屏左侧展示 1080P/480P 实时直播、左上角帧率与录制丢帧健康条、右上角双摇杆指令读数及方向参考线；右侧集成键盘/触控/模拟摇杆连续驾驶、前进/原地转向/行进中转向三档独立限幅、空格一键急停与唤醒/休眠/自动回充等设备开关。*

## 双架构与三种运行模式

两套底层后端共享同一套 [网页遥控面板](web/ebo.html)、统一 HTTP API 契约、配置文件与 [命令行客户端](scripts/ebo_cli.py)，通过启动脚本按需一键互斥切换：

| 维度 | 方案 A：纯 Go 跨平台主力版（`-Mode native` / `-Mode wsl-go`） | 方案 B：官方 TUTK 库备选版（仅 WSL2，`-Mode wsl`） |
| --- | --- | --- |
| 支持环境 | **Windows x86_64 原生（默认）** + **WSL2 / Linux x86_64 原生** | 仅 **WSL2 / Linux x86_64** |
| 运行依赖 | 零闭源库、零虚拟机；仅需 `ffmpeg` 与可选 `go2rtc`（WSL2 模式免 root） | WSL2 + `qemu-arm` + 8 个 32 位 Android bionic 库 + 4 个闭源 TUTK `.so` + `ioctl9930.bin` + `mediamtx` |
| 凭据需求 | 仅 4 项纯文本凭据（`UID` / `AUTHKEY` / `IDENTITY` / `TOKEN`，免 `EBO_LICENSE`） | 5 项凭据（含 `EBO_LICENSE`） |
| 网络边界 | 同二层广播优先；WSL2 默认 NAT 下自动探测物理网段并发单播直连，完全离线免云端 | 跨公网 / 严格隔离 VLAN（经 TUTK 云端主节点打洞） |
| 源码目录 | [bridges/windows/](bridges/windows/go.mod)（纯 Go 标准库，零外部模块） | [bridges/wsl/](bridges/wsl/ebo_bridge_439.c)（兼容 TUTK SDK 4.3.9.1 / 4.3.6.x） |

## 核心特性

- **原生零虚拟化纯 Go 协议栈（默认）**：多网卡自动发现、非 DTLS 明文令牌认证、全视频帧分批进度确认（显著降低运动大帧传输抖动）、480P/1080P 实时无花屏画质切换与 RDT 双向 MAVLink 控制。
- **双摇杆连续驾驶与桌面独立入口**：[共享面板](web/ebo.html)支持键盘、多点触控与模拟摇杆连续混合转向、350 ms 断连急停看门狗、三档独立限幅与手动保持连接；Windows 侧可通过 [scripts/install_panel.ps1](scripts/install_panel.ps1) 生成自动登录的独立 WebView2 桌面入口。
- **世界模型级剧集录制与离线因果对齐**：基于机载硬件时钟（`FRAMEINFO_t` 90 kHz PTS，零重新编码分段 HEVC MP4）、独立无损 8 kHz PCM 音频、线级全量控制流、未节流电气遥测及事件打标/作废标记，配合 [scripts/ebo_dataset.py](scripts/ebo_dataset.py) 完成容器核验、因果帧对齐与起动延迟诊断。
- **零依赖纯 Go Agent CLI 与独立 Skill**：[bridges/windows/cmd/ebo-cli/main.go](bridges/windows/cmd/ebo-cli/main.go) 编译为单文件命令行客户端，统一输出 UTF-8 JSON、支持按需静默拉起与 120 秒空闲自动释放机器人单会话、新帧抓拍与暗光诊断，通过 [scripts/install_skill.ps1](scripts/install_skill.ps1) 安装独立的 [skill/SKILL.md](skill/SKILL.md)。
- **统一契约测试与会话归还**：[test/test_http_contract.py](test/test_http_contract.py) 对双后端通用；随时支持释放唯一设备会话还给手机官方 ROLA 应用。

### 世界模型级剧集采集与离线对齐流程

```mermaid
flowchart LR
  Robot["EBO SE (硬件采集时钟)"] -->|"HEVC 裸流 + G.711 A-law + MAVLink"| Bridge["ebo-win-bridge 录制管线"]
  Ctrl["网页 / CLI / ebo-brain 线级指令"] --> Bridge
  Bridge --> Ep["独立剧集目录 local/recordings/ep-.../"]
  Ep --> Files["video.mp4 · audio.wav · frames.jsonl · controls.jsonl · telemetry.jsonl · manifest.json"]
  Files --> Tool["scripts/ebo_dataset.py"]
  Tool --> Out["inspect 容器核验 · align 逐帧因果对齐 · measure-lag 延迟诊断"]
```

## 快速开始

1. **准备本地凭据与运行依赖**（均不随代码库分发，需从自有设备一次性提取，详见 [凭据与本地依赖提取指南](doc/user/credential-extraction.md)）：
   - 复制 [config/bridge.env.example](config/bridge.env.example) 为 `config/bridge.env`，并复制 [config/bridge_access.example.json](config/bridge_access.example.json) 为 `config/bridge_access.json`。
   - **原生纯 Go 模式（默认，推荐同局域网）**：填入 `EBO_UID`、`EBO_AUTHKEY`、`EBO_IDENTITY`、`EBO_TOKEN` 4 项凭据与访问密码，准备本机 `ffmpeg` 与（可选，供 RTSP/WebRTC）`local/bin/go2rtc.exe`；首次运行可由 Go 1.24+ 自动编译桥接程序。
   - **WSL2 备选模式（跨网段/NAT）**：补填 `EBO_LICENSE`，并将提取的专有运行库与 `ioctl9930.bin` 放入 `local/vendor/`。
2. **启动、切换或停止桥接服务**（Windows PowerShell，默认监听本地 `18580` 端口）：
   - 启动默认纯 Go Windows 原生模式：`powershell -ExecutionPolicy Bypass -File ./scripts/start_bridge.ps1`
   - 启动纯 Go WSL2 原生模式（默认 NAT 免改配置、免闭源库）：`powershell -ExecutionPolicy Bypass -File ./scripts/start_bridge.ps1 -Mode wsl-go`
   - 切换至 WSL2 官方 TUTK 库备选模式：`powershell -ExecutionPolicy Bypass -File ./scripts/start_bridge.ps1 -Mode wsl`
   - 停止服务并释放单会话：`powershell -ExecutionPolicy Bypass -File ./scripts/stop_bridge.ps1`
   - 安装本地 `ebo_body` Skill：`powershell -ExecutionPolicy Bypass -File ./scripts/install_skill.ps1`
3. **打开遥控界面或使用命令行**：
   - 浏览器打开 `http://127.0.0.1:18580/`（或运行 [scripts/install_panel.ps1](scripts/install_panel.ps1) 使用独立桌面入口），详情见 [x86 局域网桥接与 API 使用手册](doc/user/x86-lan-api.md)。
   - 纯 Go 命令行（自动拉起并开启 120 秒空闲释放）：`./local/bin/ebo-cli.exe status` / `snapshot --output ./now.jpg` / `dock --wait` / `release`
   - Python 备选客户端：`python ./scripts/ebo_cli.py status` / `snapshot ./now.jpg` / `move --ly 0.4 --rx 0 --duration 0.3` / `action dock`

## 测试验证

- Go 单元测试（在 `bridges/windows/` 目录执行）：`go test -v ./...`
- 网页驾驶面板离线测试：`node --test ./test/panel.test.mjs`
- Python 离线工具测试：`python -m unittest discover -s test -p "test_ebo_dataset.py" -v` 与 `python -m unittest discover -s test -p "test_eye_check.py" -v`
- 实机跨后端 HTTP 契约测试：`python ./test/test_http_contract.py --expect-backend windows-native --with-reconnect`

## 文档与代码导航

- [凭据与本地依赖提取指南](doc/user/credential-extraction.md)：提取 4 项基础凭据（原生模式）及 WSL2 备选模式所需的许可密钥、动态库与开流载荷。
- [x86 局域网桥接与 API 使用手册](doc/user/x86-lan-api.md)：三模式环境准备、启停切换命令、HTTP/RTSP 接口、桌面入口与验证边界。
- [整体设计与排障记录](doc/dev/design.md)：双方案架构对比、决策演进、实时视频/录像设计与 TUTK/bionic 排障经验。
- [原生 Windows 纯 Go 协议验证与实现参考](doc/dev/native-windows-tutk-protocol.md)：零 WSL、零闭源库的纯 Go 协议细节、实机踩坑与验证矩阵。
- [Agent 协作与保密约定](AGENTS.md)：目录职责、文档约定与本地凭据保密规范。
- [官方 ROLA 安装包归档说明](apk/README.md)：归档版本信息、SHA-256 校验与 Release 标签说明。
- 核心源码：[原生 Windows Go 入口](bridges/windows/cmd/ebo-win-bridge/main.go) · [纯 Go CLI](bridges/windows/cmd/ebo-cli/main.go) · [WSL2 桥接源码](bridges/wsl/ebo_bridge_439.c) · [WSL2 服务端](bridges/wsl/ebo_server_x86.py) · [共享网页](web/ebo.html) · [Python CLI](scripts/ebo_cli.py) · [离线对齐工具](scripts/ebo_dataset.py) · [接口契约测试](test/test_http_contract.py)

## 致谢与许可

- 本项目网页遥控面板与 WSL2 桥接架构基于 [lilium360/ebo-se-lan-bridge](https://github.com/lilium360/ebo-se-lan-bridge)（MIT License）扩展改造；原生纯 Go 后端的 TUTK 外层包加扰算法参考自 [AlexxIT/go2rtc](https://github.com/AlexxIT/go2rtc)（MIT License）。
- 本项目采用 [**MIT + NO CLAUDE License (MITNC-1.0)**](LICENSE)（SPDX 标识 `LicenseRef-MITNC-1.0`）发布，上游 MIT 组件保留其原始版权与许可声明。
- 本项目与 Enabot 或 ThroughTek 无关；代码仓库不包含任何专有 SDK 动态库、用户凭据或真实室内影像，请确保仅用于自有硬件的个人研究与互操作。

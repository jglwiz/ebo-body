# EBO SE 局域网桥接与控制设计

### Windows 实时视频、连续驾驶与录像设计要点（2026-12）

> 逐次实机测试流水、原型回放与对照数据归档于本机忽略目录 `local/cases/`，本节仅保留已验证的通用工程结论。

- **按需转码与播放自愈**：本机桌面 WebView2 与部分浏览器在快速重连下更适合 H.264 预览，由托管的 `go2rtc` 按需调用 FFmpeg 转码，原始 RTSP 输出与本地录像保持原生 HEVC 不重编码；播放协商仅使用本机与局域网候选地址。播放器按送显时间判定画面新鲜度（200 ms 定时巡检、约 700 ms 无新帧禁止继续驾驶、约 2.2 s 停帧自动重建），并在 7 秒内两次出现 ≥ 350 ms 送显间隔时提示“画面卡顿”。
- **双栏连续驾驶与独立限幅**：双栏页将键盘、触控和摇杆合成为一条 66 ms 节拍的连续驾驶指令（上次未返回时跳过避免排队），分别独立限制前进后退、原地转向与行进中转向（1%～80%）；失焦、隐藏、画面停滞或松开全部输入立即停车，若停车前仍有在途请求则在返回或超时后补停一次；服务端另设 350 ms 断连急停看门狗。[桌面入口](../../scripts/panel/Program.cs)保持 WebView2 隐私模式，仅将三项限幅写入本地忽略目录 `local/panel-drive-limits.json`。离线输入与交互测试见 [panel.test.mjs](../../test/panel.test.mjs)。
- **分批进度确认与双队列解耦**：将关键帧及运动大 P 帧的每 8 包分批确认与 45 ms 补确认结合，显著降低大帧无线传输拼包抖动（从百毫秒级降至约 50 ms）；机器人来帧先送录像管线，每个预览连接使用独立 16 帧队列，慢客户端满队仅断开自身不影响录像连续性。网页默认录像到时限若仍处于运动中会顺延至停车（单次最长 60 分钟）。
- **低速短转与视觉闭环边界**：实机低速短脉冲受履带静摩擦与近距避障影响存在不可忽视的起转死区，通信 ACK 不能替代视觉位移确认；上层视觉代理控制应以新帧地标位移为闭环依据，在停稳后重估偏差，避免在旧画面上连续盲发转向。

范围：Enabot EBO SE 机器人的凭据获取、底层 TUTK 协议桥接、x86 双运行方案（原生 Windows 纯 Go 方案与 WSL2 方案）架构与局域网 HTTP 控制 API。读取时机：修改双后端桥接源码、排障连接/域名/结构体兼容/多网卡问题，以及后续接入 ChatGPT / MCP 工具前读取。

## 需求与约束

- **核心目标**：仅面向 **x86_64 电脑（重点支持 Windows x86_64）**，在无需手机、不常驻安卓模拟器的前提下通过局域网控制 EBO SE（实时看图、移动、回充、查电量），提供统一 HTTP 控制接口、网页遥控面板及命令行客户端，并为后续 AI Agent / MCP 控制打好底座。
- **明确不做**：不维护树莓派及非 x86 硬件平台适配。
- **双架构三运行模式并列交付（已正式落地）**：共享同一套网页遥控面板（[web/ebo.html](../../web/ebo.html)）、统一 HTTP 控制 API、配置文件与命令行客户端（[scripts/ebo_cli.py](../../scripts/ebo_cli.py)），通过 [start_bridge.ps1](../../scripts/start_bridge.ps1) 一键互斥切换：
  - **方案 A（纯 Go 跨平台主力版：Windows 原生 `-Mode native` + WSL2 / Linux 原生 `-Mode wsl-go`）**：位于 `bridges/windows/`，纯 Go 标准库零第三方依赖，零闭源库、零 `ioctl9930.bin`、零商业许可、零云端依赖，支持完整遥测、参数同步、1080P 画质切换、边走边录与平滑轨迹。Windows 原生优先同二层广播直连；WSL2 默认 NAT 下无需改 `.wslconfig`，通过自动探测宿主机物理局域网段并发单播扫描 + 缓存机器人 IP 直连（非 root 运行，纯 IPv4 监听保证 Windows 侧 `127.0.0.1:18580` 零防火墙改动即通；详见 [原生 Windows 与 WSL2 纯 Go 协议验证与实现参考](native-windows-tutk-protocol.md)）。
  - **方案 B（官方闭源库备选版：仅 WSL2 `-Mode wsl`）**：位于 `bridges/wsl/`，在 WSL2 内运行官方 32 位 ARM TUTK 动态库，保留用于跨公网/严格隔离网段经云端主节点打洞或需要 MQTT Discovery 的场景。
- **硬件与协议硬约束**：
  - 官方 ROLA 2.2.1 安卓安装包（`com.enabot.ebo.intl`，`versionCode=111`）仅提供 `armeabi-v7a` 与 `arm64-v8a` 两种 ARM 动态库，不含 `x86`/`x86_64` 库，且内置 TUTK SDK `4.3.9.1`。
  - 实机抓包与纯 Go 实现已证实（2026-11-26）：机器人端固件（TUTK SDK `4.3.6.3`）实际运行在**非 DTLS 明文模式**（仅套 TUTK 标准外层加扰），同局域网下可通过 UDP `32761` 广播直连并完成音视频与 RDT 双向 MAVLink 通信，无需闭源库与 `ioctl9930.bin`。
  - 机器人同一时间仅允许 **1 个** 客户端会话；桥接在线时手机端 ROLA 应用无法同时连接，需提供随时释放与重连能力，且两套后端启动前会自动互斥停止对方。
- **保密与合规约束**：专有二进制库（TUTK `.so`、Android bionic、`ioctl9930.bin`）、本地编译二进制（`local/bin/`）与所有账号/设备凭据均仅保存于本机忽略目录（`config/`、`local/`），不提交版本库，不写入公共文档。

## 架构与关键流程

```mermaid
flowchart LR
  Client["CLI / 浏览器 (web/ebo.html) / 本地 Agent Skill"] -->|"HTTP Basic (18580) / RTSP (8554)"| Switch{"统一启动切换脚本"}
  Switch -->|"-Mode native (默认)"| WinGo["bridges/windows 纯 Go 服务"]
  Switch -->|"-Mode wsl (备选)"| WslPy["bridges/wsl FastAPI 服务"]
  WinGo -->|"本地 HEVC TCP"| Go2RTC["原生 go2rtc.exe (RTSP/WHEP/HLS)"]
  WinGo -->|"最新关键帧 -> 原生 ffmpeg.exe"| SnapB["GET /snapshot.jpg"]
  WinGo <-->|"纯 Go UDP 局域网广播 + RDT"| Robot["EBO SE 机器人"]
  WslPy -->|"HEVC 管道 -> ffmpeg"| MediaMTX["mediamtx (RTSP/WHEP/HLS)"]
  WslPy <-->|"unshare + qemu-arm + bionic + ebo_bridge_439"| Robot
```

流程说明：

1. **方案 B（原生 Windows 纯 Go，默认）**：`bridges/windows/` 编译为单文件 `local/bin/ebo-win-bridge.exe`，直接通过多网卡并发 UDP `32761` 广播发现机器人、完成明文令牌登录与双通道 IOTC 收发（带小窗口乱序重排与 16 位有符号回绕），在内存中缓存最新 HEVC 关键帧组供 `GET /snapshot.jpg` 按需调用原生 Windows `ffmpeg.exe` 解码；同时将关键帧对齐的 HEVC 裸流经本机 TCP 推送给托管的原生 `go2rtc.exe`，由后者提供 RTSP、WebRTC（`/whep` 代理至 `/api/webrtc?src=ebo`）与 HLS（`/hls/` 映射代理）。
2. **方案 A（WSL2 备选）**：`bridges/wsl/ebo_server_x86.py` 在 WSL2 中通过 `unshare --pid --fork --mount-proc` 建立低 PID 命名空间，再用 `qemu-arm` 驱动 32 位 Android bionic `linker` 加载 `ebo_bridge_439`，并将控制管道复制到文件描述符 `fd 3` 透传进入子进程；视频经 `ffmpeg` 零重编码推向 `mediamtx`，关键帧缓存解码响应 `/snapshot.jpg`。
3. **统一控制、新帧抓拍与空闲自动释放**：两套方案默认监听本地 `18580` 端口（避开常见 `8000` 开发端口），对 `/info`（含区分后端的 `backend` 字段）、`/snapshot.jpg`（原生端支持 `?fresh=1` 等待新帧）、`/whep`、`/hls/`、`/move`、`/drive`（带 350 ms 断连自动急停看门狗）、`/stop`、`/action/{name}` 及 `/connection/stop|start` 保持一致契约，由 [test/test_http_contract.py](../../test/test_http_contract.py) 统一校验。原生 Windows 端额外提供完整电气遥测（`/telemetry`）、参数双向同步（`/params`）、SSE 实时事件流（`/events`）、480P/1080P 画质切换（`/quality`）、速度档位设置（`/speed`）、服务端常驻托管的无损音视频录像及同步时间轴日志（`/record/start|stop|status`，录像期间自动抑制空闲释放）、平滑多段轨迹控制与视觉卡死检测（`/trajectory`、`/move` 可选 `detect_stall`）、`POST /shutdown` 优雅自停与 `-idle-release` 空闲自动释放单会话能力；面向 AI Agent 的纯 Go 单文件 CLI（[bridges/windows/cmd/ebo-cli/main.go](../../bridges/windows/cmd/ebo-cli/main.go)）按需隐藏拉起服务时默认启用 120 秒空闲自动释放，并通过 [skill/SKILL.md](../../skill/SKILL.md) 与 [scripts/install_skill.ps1](../../scripts/install_skill.ps1) 封装为本地 Skill。

## 决策 1：运行主机与双方案平台选型

状态：方案 B（原生 Windows x86 纯 Go，默认）与方案 A（WSL2 + `qemu-arm`，备选）均已正式落地并通过实机契约验收（2026-11-26）。

- **促成条件**：项目仅聚焦 x86 电脑（明确不做树莓派），同时存在两类部署诉求：一是绝大多数家庭局域网用户希望在 Windows 原生环境零虚拟化、零闭源库直接运行；二是在跨网段/NAT 场景下仍需保留官方库经云端主节点打洞的能力。
- **决策演进（2026-11-26）**：
  - 早期假设机器人强制 DTLS-PSK 加密且无成熟纯开源 TUTK 4.x 实现，因而先落地 WSL2 + `qemu-arm` 方案 A。
  - 后续核查开源 `go2rtc` 的纯 Go TUTK 算法并对实机抓包后证实：机器人固件（SDK `4.3.6.3`）实际运行非 DTLS 明文会话、同局域网广播直连可完全绕开商业许可与云端主节点、开流不需要 `ioctl9930.bin`，且 RDT 双向控制协议清晰可控。由此将方案 B 正式整合为默认后端，并保留方案 A 供用户按需切换。
- **双方案真实取舍对比**：

| 维度 | 方案 B：原生 Windows x86 纯 Go（默认） | 方案 A：WSL2 方案（备选） |
|---|---|---|
| 目录归属 | `bridges/windows/` + 共享 `web/` | `bridges/wsl/` + 共享 `web/` |
| 运行依赖 | 原生 Windows 单文件 Go 服务 + 原生 `ffmpeg.exe` + 可选 `go2rtc.exe`（零 WSL、零闭源库） | WSL2 + `qemu-arm` + Android bionic + 4 个闭源 TUTK `.so` + `ioctl9930.bin` + `mediamtx` |
| 凭据需求 | 仅 4 项纯文本凭据（免 `EBO_LICENSE`、免 `ioctl9930.bin`） | 5 项凭据（含 `EBO_LICENSE`） |
| 网络适用边界 | **仅限同二层局域网**（UDP `32761` 广播直连，完全离线免云端） | 支持跨网段 / WSL NAT（经云端主节点打洞，需规避代理虚假 DNS） |
| 上层兼容 | 共享 `web/ebo.html`、统一 HTTP API、`scripts/ebo_cli.py` 与 `test/test_http_contract.py` | 共享 `web/ebo.html`、统一 HTTP API、`scripts/ebo_cli.py` 与 `test/test_http_contract.py` |

- **仍未采用的方案**：
  - **寻找闭源 Windows x86 TUTK DLL（否决）**：ROLA 安装包无 x86 库，商业许可密钥可能绑定平台，在纯 Go 原生方案正式落地后无必要再寻闭源 DLL。
  - **树莓派 / ARM 独立主机适配（明确不做）**：超出本项目 x86 定位。

## 决策 2：对称目录布局与双版本兼容底层桥接程序

状态：当前采用。

- **目录布局理由**：采用 `web/`（共享前端）与 `bridges/windows/`、`bridges/wsl/` 对称归类替代早期单一的 `x86-bridge/`，避免两套后端复制同一份网页代码或混杂不同平台产物。
- **WSL2 桥接选择与理由**：上游参考仓库预编译的 `app/ebo_bridge` 面向 TUTK SDK 4.3.6.x，而官方 ROLA 2.2.1 内置 SDK 4.3.9.1，运行原程序直接报 `IOTC connect -46`。编写 [ebo_bridge_439.c](../../bridges/wsl/ebo_bridge_439.c) 与极简启动桩 [bionic_start.c](../../bridges/wsl/bionic_start.c)，在 WSL2 用 `arm-linux-gnueabi-gcc` 直接链接 `local/vendor/bionic/libc.so` 与 `libdl.so` 产出无 NDK 依赖的 32 位 ARM Android PIE 可执行文件 `ebo_bridge_439`。连接时优先按 4.3.9.1 结构体提交，遇 `-46` / `-20000` 自动回退 4.3.6 结构体尺寸。
- **不变量**：正式代码与测试不得依赖 `repo/reference/` 或 `task/` 中的参考或实验文件；`bridges/windows/` 保持纯 Go 标准库零第三方依赖，专有依赖仅存放于 `local/vendor/`。

## 踩坑与排障记录（2026-11-26 实测证实）

### 1. TUTK SDK 4.3.9.1 结构体扩张导致连接报 `-46`

- **触发条件**：用上游预编译 `ebo_bridge` 加载 ROLA 2.2.1 的 `libIOTCAPIs.so`（`4.3.9.1`）。
- **症状**：许可校验与 `RDT_Initialize=128` 均通过，但 `IOTC_Connect_ByUIDEx` 持续返回 `-46`（`IOTC_ER_INVALID_ARG`）。
- **已证实原因**：反汇编 `libIOTCAPIs.so` 与 `libAVAPIs.so` 的 `IOTC_Connect_ByUIDEx`、`avClientStartEx` 及其 JNI 包装函数确认：
  - `St_IOTCConnectInput` 总大小由 `152` 变为 `160`（`0xa0`），`timeout` 字段偏移由 `+144` 后移至 `+148`（新增字段含 `deviceRegion` / 传输模式标志，偏移 `+152` 处字段须 `<= 2` 且 `!= 1`，清零即可）。
  - `St_AVClientStartInConfig` 总大小由 `44` 变为 `52`（`0x34`）；`St_AVClientStartOutConfig` 仍为 `32`。
- **处理与验证**：在 [ebo_bridge_439.c](../../bridges/wsl/ebo_bridge_439.c) 修正结构体大小与偏移并重新编译后，成功返回 `SID=0 av=0 rdt=0`。

### 2. 无 Android NDK 交叉编译 bionic 程序的两个陷阱

- **触发条件**：在 Ubuntu 22.04 使用 `arm-linux-gnueabi-gcc` 直接链接 Android bionic `libc.so` / `libdl.so`。
- **症状与原因**：
  1. 汇编启动代码使用 `ldr r2, =main` 引入文本重定位，被 Android API 23+ `linker` 拒绝加载（`has text relocations`）；改用纯 PIC 跳转至 C 辅助函数 `_start_c` 消除文本重定位（`readelf -d` 确认无 `TEXTREL`）。
  2. 误用 glibc 的 `RTLD_NOW=2` / `RTLD_GLOBAL=0x100` 导致 `dlopen` 报 `invalid flags to dlopen: 102`；32 位 Android bionic 常量为 `RTLD_NOW=0`、`RTLD_GLOBAL=2`、`RTLD_DEFAULT=(void*)-1`。
- **链接要点**：需传入 `-mfloat-abi=soft -fPIE -pie -nostdlib -Wl,--dynamic-linker=/system/bin/linker -Wl,-z,now -Wl,--allow-shlib-undefined`（允许 `libc.so` 对 `ld-android.so` 的传递未定义符号留待运行时由 bionic `linker` 解析）。

### 3. Android bionic 域名解析报 `-2` 与本机代理虚假 IP 冲突

- **触发条件**：在 WSL2 NAT 网络运行 `ebo_bridge_439` 时，无法靠局域网广播直达机器人所在子网，必须解析 TUTK 主控域名 `all-c-master-85arrwe488ffwtalxet9.iotcplatform.com`。
- **症状**：`IOTC_Connect_ByUIDEx` 返回 `-2`（`IOTC_ER_FAIL_RESOLVE_HOSTNAME`）。
- **已证实原因**：Android bionic `libc.so` 不读取 `/etc/resolv.conf`，而是先查 `/system/etc/hosts`，未命中再查 `/dev/socket/dnsproxyd`；此外宿主机 TUN 代理可能将普通 DNS 查询返回为 `198.18.x.x` 虚假 IP，直接填入也会导致连接失败。
- **处理与适用边界**：通过无代理网络环境解析出真实 IPv4（如 `47.107.189.8`、`34.80.133.17`、`139.162.174.232`），由 [start_wsl_bridge.sh](../../bridges/wsl/start_wsl_bridge.sh) 在启动时写入 WSL2 的 `/system/etc/hosts`。若未来 TUTK 更换主控域名或 IP，需重新在无代理环境解析更新。

### 4. MuMu 模拟器与 Frida 凭据提取经验

完整一次性提取步骤见 [凭据与本地依赖提取指南](../user/credential-extraction.md)，以下保留关键排障结论：

- **MuMu 启动报 `VERR_SVC_ROOT_NOT_WRITABLE`**：日志显示系用户目录下 `.MUMUVMM` 目录缺失导致，补建空目录后正常开机并连通 ADB。
- **32 位 ARM bionic 来源**：MuMu Android 12（x86_64）的 `/system/bin/arm/linker` 与 `/system/lib/arm/` 直接包含完整 32 位 ARM ELF 运行库，无需另找 32 位实体手机。
- **Frida 挂钩层次与冷启动**：在 x86 模拟器上直接挂钩 `com.tutk.IOTC.*` Java 包装层可完全避开 ARM 转译层兼容问题；因 `TUTK_SDK_Set_License_Key` 仅在冷启动 `SplashActivity` 调用一次，仅使用方案 B 可只做阶段 A 拿到 4 项凭据，若同时启用方案 A 再以 `spawn` 模式重启一次补齐 `EBO_LICENSE` 与 `ioctl9930.bin`（1016 字节）。提取完务必强制停止模拟器中的 ROLA 以释放机器人单会话。

### 5. WSL2 临时目录、路径传参与进程命名空间信号行为

- WSL2 空闲休眠重启后 `/tmp` 会清空，持久文件须保存在 `/opt/ebo` 与 `/system/etc/hosts`。
- `unshare --pid --fork` 下的桥接进程成为新命名空间 PID 1，会忽略默认 `SIGTERM`，强制超时终止需使用 `SIGKILL`。
- 在 PowerShell 调用 `wsl.exe -- wslpath -u <Windows路径>` 时，直接传反斜杠路径会被剥离反斜杠；在 [start_bridge.ps1](../../scripts/start_bridge.ps1) 中先将反斜杠替换为正斜杠后再传入 `wslpath -u` 可稳定转换。

### 6. 原生 Windows 后端受本机 TUN 代理影响探测本机 IP

- **触发条件**：宿主机开启 TUN 模式代理（如 Clash Meta `198.18.0.1`）时，通过拨号公网地址推导默认出口 IP 会得到虚拟代理地址，导致 `GET /info` 的 `rtsp` 字段显示 `rtsp://198.18.0.1:8554/ebo`。
- **处理**：方案 B 优先使用实际发现并连通机器人的物理局域网套接字本机 IP，未连上时回退至跳过回环、`169.254.0.0/16` 与 `198.18.0.0/15` 的首个候选 IPv4。

## 验证边界与后续演进

- **2026-11-27 方案 B（原生 Windows 纯 Go 遥测扩展、1080P 边走边录与平滑轨迹）已端到端实机验证**：
  - Go 单元测试扩展至 **22/22 通过**，跨后端契约测试 `test/test_http_contract.py --expect-backend windows-native --with-reconnect` **9/9 通过**（含释放重连后首关键帧同步抓拍、完整遥测、参数按名刷新、画质查询与录像状态校验）；本地纯 Go Skill 已重编译校验部署至 `.agents/skills/ebo`。
  - 零移动实机探测确认 EBO SE 常规局域网固件不上报 IMU/测距/轮圈数（接口显式标明 `imu_supported: false`），同时验证 12/12 设备真实参数按名读取与 `480p_low`/`480p`/`1080p` 实时流画质切换。
  - 完成实机 1080P 边走边录 + 3 段平滑轨迹 + 视觉卡死检测 + 自动回充闭环：轨迹 30/30 RDT 确认（`visual_change_mad=65.36`、`possible_stall=false`），`ffprobe` 校验 MP4 为 `hevc (hvc1) 1920x1080 3.45s` + `aac 16kHz 3.48s`（音画差 `0.030s`、0 警告），同步 `.timeline.jsonl` 完整记录关键帧与控制/遥测事件，随后 23.3 秒自动回座并确认充电（`charge=1`）。WSL2 备选后端本次未改动，原有接口兼容保持不变。
- **2026-11-26 方案 B（原生 Windows 纯 Go 正式实现）已端到端实机验证**：
  - Go 单元测试 7/7 通过（MAVLink 帧与遥测、TUTK 加扰往返、小窗口乱序重排与 16 位回绕、HEVC 参数集识别）。
  - 零 WSL 默认启动、`test/test_http_contract.py --expect-backend windows-native --with-reconnect` 8/8 全过（含释放与重连闭环）、实时 JPEG 抓拍清晰、`ffprobe` 核验 `rtsp://127.0.0.1:8554/ebo` 输出 `hevc 848x480 30fps`、`POST /whep` 返回合法 WebRTC SDP 应答（HTTP 201）、`GET /hls/ebo/index.m3u8` 返回合法 HLS 清单（HTTP 200）、睡眠状态下 `wake` 自动唤醒并恢复音视频与电量遥测；并在真实 Chromium 浏览器中验证共享网页遥控面板直接通过 WebRTC 播放 848×480 H.265 实时画面，且功能开关、方向键急停与“释放/重连”按钮交互闭环正常。
  - **18 分钟连续烤机与无光夜视/开关验证（2026-11-26 晚间实测）**：持续拉流 18.2 分钟累计 32,713 帧视频（30.29 fps）、34,153 帧音频、90,090 个 UDP 包，**实机自然跨越 1 次 16 位收包序号回绕（`65535→0`，`wraps=1`）**，小窗口乱序缓冲平稳吸收 8 次乱序与 1 次缺口，全程 0 断线、0 卡顿、0 接口报错，6/6 定时抓拍与 3/3 RTSP 探测全部通过，双进程内存与句柄占用收敛无泄漏（`ebo-win-bridge` 约 18~19 MB、`go2rtc` 约 17~19 MB）；无光环境下 `night_on` 确认触发红外补光与纯黑白夜视模式，`avoid`、`fall` 与 `patrol_off` 均获机器人 17~28 ms RDT 确认。
- **2026-11-26 方案 A（WSL2 正式实现）已同步完成目录重组后的回归验证**：
  - `start_bridge.ps1 -Mode wsl` 自动停掉原生后端并拉起 WSL2 后端，`test/test_http_contract.py --expect-backend wsl` 全量契约断言通过、JPEG 抓拍正常，随后一键切回默认原生 Windows 模式无残留冲突。
- **尚未完成 / 后续可选演进**：
  - 释放会话后实机打开手机 ROLA 应用秒连复核，以及机器人物理重启/跨天后的凭据持久性复核（需人工配合手机与实体设备）。
  - 若需在无 WSL2 环境下接入 Home Assistant，可为方案 B 补充 MQTT Discovery 支持。
  - 巡逻开启（`patrol_on`）及自动避障/防跌落在真实行驶场景下的物理行为复核（已完成指令确认，未在深夜无人看守时触发自主巡逻）。
  - 封装本机 MCP 服务供 ChatGPT / Codex 视觉看图与操控。

## 相关资料

- [项目总览](../../README.md)
- [原生 Windows 纯 Go 协议验证与方案 B 实现参考](native-windows-tutk-protocol.md)（协议实测结论、关键踩坑、媒体管线取舍与验证矩阵）
- [凭据与本地依赖提取指南](../user/credential-extraction.md)（4 项基础凭据与 WSL2 模式专有依赖的一次性提取步骤）
- [x86 非模拟器局域网桥接与 API 使用手册](../user/x86-lan-api.md)（双方案日常启停切换、接口清单与命令行示例）
- [目录协作与保密约定](../../AGENTS.md)
- 原生 Windows 后端：[主入口](../../bridges/windows/cmd/ebo-win-bridge/main.go) · [TUTK 客户端](../../bridges/windows/internal/tutk/client.go) · [媒体托管](../../bridges/windows/internal/media/media.go) · [HTTP 服务](../../bridges/windows/internal/api/server.go)
- WSL2 后端：[底层桥接源码](../../bridges/wsl/ebo_bridge_439.c) · [启动桩](../../bridges/wsl/bionic_start.c) · [增强服务端](../../bridges/wsl/ebo_server_x86.py) · [WSL2 启动脚本](../../bridges/wsl/start_wsl_bridge.sh)
- 公共层：[共享网页](../../web/ebo.html) · [命令行客户端](../../scripts/ebo_cli.py) · [启动脚本](../../scripts/start_bridge.ps1) · [停止脚本](../../scripts/stop_bridge.ps1) · [跨后端契约测试](../../test/test_http_contract.py)

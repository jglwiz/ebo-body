# 原生 Windows x86 纯 Go 协议验证与方案 B 实现参考

范围：Enabot EBO SE 在 Windows x86_64 原生环境（无 WSL2、无虚拟机、无闭源 TUTK 动态库）下的纯 Go 协议实现、实机验证结论、踩坑记录、媒体管线取舍及双方案边界。读取时机：维护 [bridges/windows/](../../bridges/windows/go.mod) 原生 Windows 后端、排查纯 Go 局域网建连/重连/控制/媒体流异常，或评估与 WSL2 方案（方案 A）切换策略前读取。

> 当前状态（2026-11-26）：**已正式整合为默认原生 Windows 后端**（源码位于 `bridges/windows/`，纯 Go 标准库零第三方依赖，不依赖 `task/` 或 `repo/reference/`），与 WSL2 备选后端（`bridges/wsl/`）共同通过统一 HTTP 契约测试并完成实机双模式切换验收。

## 目标边界与适用前提

- **明确目标**：在仅面向 **x86_64 电脑**的前提下，提供零闭源库、纯 Go 跨平台主力方案（支持 **Windows 原生 `-Mode native`** 与 **WSL2 / Linux 原生 `-Mode wsl-go`**），并与调用官方闭源库的 WSL2 云端打洞备选方案（`-Mode wsl`）并列，共享同一套网页遥控面板（[web/ebo.html](../../web/ebo.html)）、HTTP API 契约、命令行客户端（[scripts/ebo_cli.py](../../scripts/ebo_cli.py)）与契约测试（[test/test_http_contract.py](../../test/test_http_contract.py)），按需一键互斥切换。
- **明确不做**：不支持树莓派及非 x86 平台适配。
- **网络边界（2026-11-27 实测勘误与扩展）**：
  - 同二层局域网下（Windows 原生或同网段 Linux），纯 Go 优先通过 UDP `32761` 广播秒级发现机器人。
  - 在 **WSL2 默认 NAT 模式**（不改全局 `.wslconfig` 镜像网络）或可路由内网下，2026-11-27 独立实测证实机器人 **实际会响应单播 `0x0601` 发现包**并完成全套 P2P 握手（此前 2026-11-26 单播无回包系紧接广播发包触发短时冷却或地址变化所致）。因此纯 Go 已内置“广播优先 → 缓存/显式 `EBO_ROBOT_IP` 直连 → 在 WSL2 下自动解析宿主机 `ipconfig.exe` 物理网段并发单播 `/24` 扫描”三级发现机制，并显式采用纯 IPv4 监听（`tcp4`）确保 Windows 宿主机访问 `127.0.0.1:18580` 零防火墙改动即通。
  - 仅在跨公网、严格 VLAN 隔离或路由器阻断单播 UDP 到机器人时，才需要使用 `-Mode wsl` 切换至官方闭源库经云端主节点打洞。
- **最小凭据集**：方案 B 仅需 4 项纯文本设备凭据（`EBO_UID`、`EBO_AUTHKEY`、`EBO_IDENTITY`、`EBO_TOKEN`，提取方式见 [凭据与本地依赖提取指南](../user/credential-extraction.md)）；**不需要** 商业许可密钥（`EBO_LICENSE`）、4 个闭源 TUTK `.so`、8 个 Android bionic 运行库，也**不需要** 1016 字节开流载荷文件（`ioctl9930.bin`）。

## 实测证实的协议行为（2026-11-26）

通过对比官方 ROLA 2.2.1（TUTK SDK `4.3.9.1`）实机抓包，以及基于开源 [go2rtc](https://github.com/AlexxIT/go2rtc) 的 `pkg/tutk` 外层加扰算法编写纯 Go 客户端直连实机验证，证实了以下与早期假设不同的底层事实：

### 1. 机器人端实际运行非 DTLS 明文会话

- 官方新版手机端在连接建立后虽会先在通道 0 尝试发送 DTLS ClientHello，但机器人固件（实测上报 TUTK SDK `4.3.6.3`）并未启用 DTLS 服务端，直接返回回退信号，随后整个音视频登录、流控指令、H.265 视频、G.711 A-law 音频及 RDT 控制通道均在标准 IOTC `0x0402` 外层轻量加扰内以明文传输。
- 因此纯 Go 客户端可直接复用标准 TUTK 外层加扰（与 `go2rtc/pkg/tutk` 的 `TransCodeBlob` / `ReverseTransCodeBlob` 一致），无需实现或协商 DTLS-PSK 加密套件。

### 2. 局域网广播发现可绕开云端主节点与商业许可

- 宿主机向当前物理局域网广播地址的 UDP `32761` 端口发送携带 `UID` 与 `AuthKey` 的发现报文（`0x0601` 阶段 1）后，机器人会从其动态会话端口直接返回 `0x0602`（200 字节，含固件 SDK 版本），无需写死机器人 IP，也无需解析或访问 TUTK 云端主节点。
- 完成 `0x0601` 阶段 2 及会话确认（`0x0401` → `0x0402` → `0x0404`）后即可进入音视频与控制阶段。
- **已验证发现行为（2026-11-27 实测修正）**：同二层局域网广播最快（约 20 ms 命中）；在避免紧接广播连续探测的条件下，向机器人 IP 的 UDP `32761` 发送单播 `0x0601` 同样可收到 200 字节 `0x0602` 并完成全套 P2P、音视频与 RDT 握手，即使从 WSL2 默认 NAT 虚拟子网发起也能直通。因此纯 Go 客户端可不改 WSL 网络配置，在 WSL2 内以非 root 普通用户独立运行。
- **WSL2 与宿主机双向互通实测坑点（2026-11-27）**：
  - **Windows → WSL2（畅通，零配置）**：只要 WSL2 内 Go 服务端显式监听纯 IPv4（`tcp4`），Windows 浏览器与脚本直接访问 `127.0.0.1:18580` 无需任何防火墙规则。
  - **WSL2 → Windows（默认被拦截）**：实测本机 Windows Defender / Hyper-V 防火墙默认阻止 WSL2 虚拟子网（`172.19.x.x`）访问宿主机默认网关的 `18580` 端口（2.5 秒超时）；如需让 WSL2 客户端直连 Windows 端桥接（模式 2），须先在 Windows 防火墙显式放行入站端口，否则推荐直接启用 `-Mode wsl-go` 在 WSL2 内部运行纯 Go 服务端（模式 1）。

### 3. 令牌模式音视频登录与零载荷开流

- 音视频通道（`ch=0`）登录使用明文 `0x0000`（570 字节）与 `0x2000`（572 字节）双包，携带 `EBO_IDENTITY` 与 `SHA256(EBO_TOKEN)`（32 字节），并标记令牌认证模式；机器人返回 60 字节 `0x2100` 登录成功确认。
- **开流无需 `ioctl9930.bin`**：实测跳过 `0x9930` 载荷，仅依次发送标准流控指令（`0xff`、`0x32a`、`0x1ff`、`0x9936`、`0x300`），机器人即以约 26~30 fps 稳定输出 848×480 HEVC（`0x50`）视频流与 8000 Hz 单声道 G.711 A-law（`0x8a`）音频流；后续每 10 秒发送 `0x1ff` 保活。

### 4. RDT 双向控制通道协议

- RDT 跑在独立通道 `ch=1`，与 `ch=0` 各自维护从 `0` 起步的独立外层 IOTC 包序号。
- RDT 内层采用 20 字节固定包头（魔数 `0xf1c2975a` LE、包类型 `0x01` 握手心跳 / `0x41` 握手确认 / `0x02` 数据 / `0x46` 数据确认 / `0x70` 通道退出 / `0x20` 通道中止 / `0x04` 控制确认、版本 `0x05`、载荷长度、32 位数据序号及目标通道标识），载荷即为原始 MAVLink 帧。外层 IOTC 会话由客户端发 `3 × 0x0417`（`role=0x0021`）主动关闭，机器人侧主动关闭指令号为 `0x0418`（`role=0x0012`）。
- 机器人在首个 `0x01` 握手包中**动态分配**自身 RDT 通道编号（每次重连递增，非固定常量），客户端在后续所有 `0x41`、`0x46` 及上行 `0x02` 控制包中必须回填该动态编号，否则机器人会静默丢弃上行指令。

## 关键踩坑与工程约束（2026-11-26 实测证实）

### 1. 通道 0 与通道 1 混用外层包序号导致 RDT 静默失效

- **触发条件**：在 `ch=0`（音视频）与 `ch=1`（RDT）之间共用同一个递增的 IOTC 外层序号计数器。
- **症状**：视频流正常，但 `ch=1` 收不到任何 MAVLink 遥测，上行控制也无确认。
- **已证实原因**：机器人端按通道分别校验 IOTC 包序号，共用计数器导致 `ch=1` 首个包序号不为 `0` 而被丢弃。
- **处理**：按通道维护独立计数器，每个新会话两通道均从 `0` 开始。

### 2. RDT 上行包写死固定目标编号导致无 ACK

- **触发条件**：向机器人发送 RDT 数据包（`0x02`）时将目标通道编号写死为固定值（如 `0x01` 或某次抓包值）。
- **症状**：下行电量遥测正常，但上行 MAVLink 控制指令永远等不到 `0x46` 确认。
- **已证实原因**：机器人每次会话动态分配远端 RDT 编号（通过其发出的 `0x01` 握手包告知客户端）。
- **处理**：记录机器人 `0x01` 包中的动态编号并回填至所有发往机器人的 RDT 确认与数据包。

### 3. 会话释放必须成套执行“停音视频流 + RDT 双向退出 + `0x0417` 外层关闭”（2026-12-24 实机抓包勘误与根治）

- **历史勘误背景（2026-11-26）**：早期实现误把 P2P 握手阶段的指令号 `0x0405` 当作外层会话关闭包，机器人实际上完全忽略该 24 字节报文（软路由 `br-lan` 抓包实测：客户端关闭套接字后，机器人在 `775~932 ms` 内仍持续向已关闭端口倾泻 `147~160` 个残留音视频与控制包、约 `165~171 KB`，直至机器人侧异常终止并自发 `2 × 0x0418` 或等待十几秒无响应超时被动回收）。在旧会话根本未被 `0x0405` 关闭的前提下发送 `0x02ff`（停止视频）且早期开流无确认重传，曾出现 300 ms 重连无画面表象，导致旧代码一度跳过 `0x02ff`。
- **2026-12-24 反编译与对照原型实证**：
  - 对照官方 ROLA 2.2.1 与闭源 `libIOTCAPIs.so` / `libAVAPIs.so` / `libRDTAPIs.so` 真机抓包证实，客户端主动关闭 IOTC 会话的真实指令号为 **`0x0417`**（24 字节：`04 02 1e 0a`，`bsz=8`，`seq=0`，`cmd=0x0417`，`role=0x0021`，连发 3 包），机器人端对等主动关闭为 **`0x0418`**（`role=0x0012`）。
  - **关键交互约束**：当底层会话按标准 `0x0417` 真正关闭时，**若跳过 `0x02ff`（停止视频）与 `0x0301`（停止音频）直接拆除底层会话**，连续 300 ms 快速重连在第 2~3 轮会稳定触发**机载视频发送状态机假死**（两轮独立实验均复现：新会话登录、音频与 RDT 遥测正常，但机器人下发 `0` 个视频 I 帧与 `0` 个视频 P 帧）。
- **正式处理与实测效果**：[client.go](../../bridges/windows/internal/tutk/client.go) 的 `closeGraceful` 现严格对齐官方五步释放序列——(1) 先停止后台定时保活与周期补发协程并等待退出；(2) 有界等待发送 `0x02ff` 与 `0x0301` 并收妥 `0x0009` 确认（实测合计仅 `17~25 ms`）；(3) 静默本地 `ch=0` 确认与同步应答；(4) 发送 RDT 退出与中止握手 `0x70, 0x04, 0x20, 0x04`（包间留 `1 ms` 间隔防无线突发丢包）并有界等待机器人回传 `0x20`；(5) 连发 `3 × 0x0417`（包间 `2 ms`）后关闭套接字，同时在 `readerLoop` 中正确识别机器人发来的 `0x0418` 远端主动关闭。此外针对 `<500 ms` 极短间隔重连时机器人机载硬件编码器需约 `1.2~1.5 s` 完成上一会话停流重开的特性，将建连视频起流看门狗升级为 `800 ms / 1800 ms / 3000 ms` 三级按需补发 `0x1ff`，并将 [ebo-cli](../../bridges/windows/cmd/ebo-cli/main.go) 抓拍与开录的首个 1080P 关键帧等待上限放宽至 `6.5 s`（已确认 `power-sleep=1` 且无新帧时仍于 `1.8 s` 快速返回）。实机全链路端到端压测（连续 4 轮 300 ms 释放重连 1080P 抓拍 + 12 项参数刷新、剧集实录校验、`ebo_brain` 实时视觉定位释放，共 6 次正式会话）软路由网桥抓包验证：6/6 会话全套关闭报文 100% 完整送达且收到机器人 RDT 回执，关闭后机器人残留尾包全部为 **0 包 / 0 字节**。

### 4. 会话初始指令序号必须从 `0` 起步

- **触发条件**：测试 16 位序号回绕时，将初始音视频指令序号直接设为 `65530`。
- **症状**：音视频登录与 RDT 均正常（RDT 外层序号跨 `65535→0` 正常），但所有开流指令均被机器人忽略导致无音视频。
- **已证实原因**：机器人端新会话将期望指令序号初始化为 `0`，拒绝高位起跳的初始指令。
- **处理与边界**：新会话所有序号必须从 `0` 起步；比较确认序号与检测收包间隔须使用有符号 16 位差值以正确处理自然回绕。

### 5. Windows 多网卡与 TUN 代理环境下广播及单播网卡绑定

- **触发条件**：宿主机同时存在物理以太网、WSL2 虚拟网卡及代理虚拟网卡（如 Clash Meta `198.18.0.1`，默认路由跃点最高）。
- **症状**：默认路由或绑定在 `0.0.0.0:0` 的套接字发出的广播包或同网段显式单播探测包（`EBO_ROBOT_IP` / 缓存 IP 单播发现）落到虚拟网卡路由，导致探测超时。
- **处理**：枚举所有启用中的非回环 IPv4 网卡，过滤链路本地（`169.254.x.x`）与代理虚假网段（`198.18.0.0/15`）；广播阶段在候选物理网卡上并发探测，单播探测（[discovery.go](../../bridges/windows/internal/tutk/discovery.go) 的 `unicastProbeTargets`）在目标地址属于本机某一候选物理子网时直接绑定该物理网卡 IP（实测 `10~16 ms` 一次命中），跨子网场景（如 WSL2 默认 NAT 探测宿主机局域网）则自动回退 `0.0.0.0:0` 经默认网关路由。

### 6. 原生 Windows 媒体管线、抓拍路径与状态地址取舍

- **流媒体转发**：正式实现（[bridges/windows/internal/media/media.go](../../bridges/windows/internal/media/media.go)）内置本地关键帧对齐的 HEVC TCP 广播器，自动托管 `local/bin/go2rtc.exe` 并动态生成 `local/runtime/go2rtc.yaml`，同步提供带鉴权的 RTSP（`:8554/ebo`）、WebRTC（将 `POST /whep` 转发至 `go2rtc` 的 `/api/webrtc?src=ebo`）与 HLS（将 `/hls/` 映射代理至 `go2rtc` 的 `/api/stream.m3u8` 与 `/api/hls/`），实现 [web/ebo.html](../../web/ebo.html) 零改动复用。
- **抓拍坑点**：实测 `go2rtc` 内置 `/api/frame.jpeg` 对裸管道转码 HEVC 关键帧会触发 FFmpeg 输入解析报错（`0xbebbb1b7`）；正式服务在内存中滚动缓存最新 HEVC 关键帧组，收到 `GET /snapshot.jpg` 时直接调用原生 Windows `ffmpeg.exe -f hevc` 解码单帧 JPEG，100% 稳定（与方案 A 一致）。
- **本机代理虚拟网卡干扰与休眠唤醒补发**：
  - 宿主机运行 TUN 代理（`198.18.0.1`）时，通过拨号公网探测默认出口 IP 会导致 `GET /info` 的 `rtsp` 地址指向代理虚拟网卡；正式服务改为优先取与机器人实际建连的物理网卡 IP。
  - 若连接建立时机器人已处于休眠状态，建连阶段发送的音视频开流指令不会出流；收到 `POST /action/wake` 后除发送唤醒参数外，若 400 ms 内未恢复音视频流会自动补发一次视频（`0x1ff`）与音频（`0x300`）开流指令，确保秒级复流。
  - 暂停/释放会话时必须同步清零 `lastFrameAt` 时间戳；否则在释放后 6 秒内立即重连时，新会话首个关键帧到达前状态接口会短暂误报 `awake: true`，导致紧跟其后的 `/snapshot.jpg` 触发 503。
  - 电机零速帧构造须归一化 IEEE-754 负零（`-0.0` → `+0.0`），确保与官方抓包字节逐位一致。

### 7. 管道抓拍 `-sseof` 失效返回旧关键帧与近距避障拦截（2026-11-27 实测修复）

- **触发条件**：`GET /snapshot.jpg?fresh=1` 原先通过 `ffmpeg -sseof -0.1 -f hevc -i pipe:0 -frames:v 1` 从内存中最近一个关键帧组（GOP，约 2 秒）抓拍；对不可寻址的裸 Annex-B HEVC 管道，`-sseof` 恒失败并回退到解码第 0 帧（即当前 GOP 最老的关键帧）。
- **症状**：执行 `move` 后立即抓拍，画面与移动前逐字节相同，极易误判为“机器人没动”。
- **已证实原因与修复**：
  - 在原生 Go（[media.go](../../bridges/windows/internal/media/media.go)）与 WSL2 Python（[ebo_server_x86.py](../../bridges/wsl/ebo_server_x86.py)）两端均改为记录当前 GOP 帧数，通过 `-vf select=eq(n\,<末帧>)` 精确定位末帧，并配 `image2pipe` 提取最后一个完整 JPEG（`FFD8..FFD9`）兜底；同步在 [server.go](../../bridges/windows/internal/api/server.go) 与 [ebo-cli](../../bridges/windows/cmd/ebo-cli/main.go) 中校验并返回 RDT 电机/回充指令确认计数（`acked_frames`/`sent_frames`），不再静默吞错。
  - **固件自动避障实测行为**：开启 `avoid_on` 且机身紧贴墙面或家具腿（画面可见前部紫红色 ToF 红外光斑）时，固件不仅会阻止前进，贴得过近时原地转向也可能被拦截；此时先发送小步后退（`ly < 0`）脱离近距障碍区即可立即恢复正常转向与行驶。

### 8. IMU 遥测边界、参数按名读取与 1080P 实时流切换（2026-11-27 实测证实）

通过零移动实机协议探测与官方 ROLA 2.2.1 协议核查，确认以下底层行为并已整合入原生 Windows 后端：

- **IMU / 测距 / 轮圈数结论（固件不上报，且只读问询实测无有效回包）**：虽然 ROLA 应用打包的 MAVLink 消息库定义了 `ATTITUDE_EULER(163)`、`ACCELEROMETER_RAW(166)`、`GYROSCOPE_RAW(167)`、`RANGEFINDER_DATA(204)`、`WHEEL_CIRCLES(213)` 及工厂检测消息组，但官方应用常规业务层（`ConnectViewModel`）从未引用，官方设备自检报告清单（`INFO_ITEM` 共 33 项）也仅含电机/ToF/红外/网络/SD 卡而不含 IMU。2026-11-27 实机常规会话监听仅收到 `BATTERY_STATUS(207)`（约 1 Hz，含实测电压/电流/估算电压/充电电压/电量/充电态）、`HEARTBEAT(222)`（约 1 Hz）、`EBO_STATUS(203)`（含 `bit_status` 标志位）与 `PARAM_VALUE(228)`（按需回复）；进一步在常规模式下使用从 ROLA APK 提取的精确校验字节向实机发送只读问询包（`FACTORY_IMU(102)`、`FACTORY_TOF(111)`、`FACTORY_MAGNETOMETER(126)`、`FACTORY_VOLTAGE(101)`、`FACTORY_BATTERY(133)`、`INFO_ITEM_REQUEST_READ(230)`、`IPC_STATUS_REQUEST(10)`、`UID_REQUEST(16)` 及猜测 IMU 参数名），在 `PARAM_REQUEST_READ(226)` 对照验证正常的前提下，上述工厂与信息项问询均被固件静默丢弃或原样回显（无任何有效传感器数据）。因此接口显式标明 `imu_supported: false`，后续建图定位以视觉路线为主。
- **参数按名同步（12/12 实测通过）**：`PARAM_REQUEST_LIST(227)` 会被固件原样回显不支持批量列举；改用 `PARAM_REQUEST_READ(226)`（`crc_extra=100`、`param_index=-1`、`sys=255`、`comp=3` + 32 字节参数名）可 100% 收到 `PARAM_VALUE(228)` 真实回包，涵盖避障、防跌落、速度档位（`control-speed`，类型 9）、夜视、眼灯、巡逻、休眠、音量、时区等 12 项参数。每次建连 RDT 就绪后自动异步同步一次，操作开关后自动回读。
- **1080P / 480P 实时画质切换与花屏根治（2026-12-21 实测修复）**：通道 0 IOCTRL `0x9908`（8 字节零载荷）查询当前画质并收到 `0x9909`（16 字节：`level`、`bitrate`、`flag`、`result`）；`0x9906`（12 字节小端 `[level, bitrate, 1]`）切换画质并收到 `0x9907` 确认。实机 `ffprobe` 与抓拍证实：`level=1, bitrate=4096` 输出 `hevc 1920x1080` 实时流，`level=3, bitrate=1500` 恢复 `848x480`，`level=3, bitrate=768` 为低码率 480P。客户端将查询应答（`0x9909`/`0x990d`）与设置应答（`0x9907`/`0x990b`）拆分为独立通道，避免建连异步首查回包误唤醒并发的画质切换等待；录像进行中返回 HTTP 409 禁止切换画质。
  - **2026-12-21 切 1080P 绿灰花屏根因与修复**：实测发现三处叠加问题——(1) 旧版在收到 `0x9907` 回执时过早重置本地 TCP 预览且只等任意 2 帧，导致 `go2rtc` 的 H.264 转码进程在机器人吐完残留 480P 帧前就重连并锁死在 `848×480`（Level 3.1），随后涌入的 `1920×1080` HEVC 导致绿灰花屏；(2) EBO 1080P 关键帧体积达 `165~195 KB`（传输 `207~295 ms`），超过原先 `128 KB / 100 ms` 探测上限；(3) 网页端切画质后未重建 WebRTC 会话。现已改为在 [media.go](../../bridges/windows/internal/media/media.go) 中仅按关键帧 SPS（HEVC NAL 33，同分辨率唯一不变、480P 与 1080P 确定不同，避开同分辨率内会变化的 PPS）真实变化精确清空缓存并断开旧预览连接，`/quality` 在分辨率变更时等待新 SPS 首帧到位再返回，转码探测放宽至 `1 MB / 500 ms`，且 [web/ebo.html](../../web/ebo.html) 在点击切画质前先关闭旧流、完成后自动重连（并支持检测外部 CLI 切换画质自动重建预览）。
- **建连与重连首帧就绪竞态修复**：
  1. 原先 `connectSession` 在将 `c.sess` 写入客户端前提前置位 `connected = true`，导致紧随自动拉起后的首个控制/画质请求有数百毫秒窗口误报未连接；已调整为在 `supervise` 完成 `c.sess` 赋值后再发布 `connected = true`。
  2. 重连后若先收到非关键帧（P 帧）就刷新 `lastFrameAt`，会导致状态接口提前回报 `awake: true` 而媒体层的 GOP 缓冲尚未收到首个 IDR 关键帧，使紧跟的 `/snapshot.jpg` 返回 503；已增加每会话首个关键帧到达标记，仅在收到首个关键帧并写入媒体缓冲后才置位唤醒时间戳。

### 9. Windows 变帧率无损边走边录与音画同步坑点（2026-11-27 实测解决，2026-12-20 升级）

- **踩坑一（Windows 多管道与变帧率 DTS 警告）**：Windows 上 Go 不支持 `exec.Cmd.ExtraFiles` 透传多管道，且直接向 `ffmpeg -use_wallclock_as_timestamps 1 -f hevc` 喂入裸 Annex-B 流会产生大量 `Non-monotonic DTS` 警告；此外实机帧率随画质/光照在 20~30 fps 之间变化，写死固定 `-r 30` 会造成 1080P 录像倍速与音画失步。
- **踩坑二（FFmpeg 默认 5 秒探测阻塞双 TCP 音频接入，及 AAC 预填充导致 +64.9 ms PTS 偏移）**：2026-12-20 对 3 段历史实录（`20261219`）逐帧审计发现：旧版在分段 MP4（`+empty_moov`）中混流 16 kHz AAC 音频会引入稳定的 `+64.3 ~ +64.9 ms` 视频 PTS 整体偏移；旧版时间轴仅记录关键帧（约占 1.7%）、漏记全部连续驾驶（`/drive`）指令；且旧版以宿主机到达墙钟作为 PTS，受无线关键帧分片重传影响抖动高达 `127~298 ms`。

### 10. 世界模型级统一单调时钟、机载硬件时间戳与解耦 Episode 架构（2026-12-20 实测证实并上线）

- **16 字节 `FRAMEINFO_t` 机载硬件时钟（视频与音频共用同一时钟域）**：
  - 2026-12-20 零移动实机探测与 480P/1080P 端到端实录证实，EBO SE 在通道 0 视频帧（`0x50` HEVC）与音频块（`0x8a` G.711 A-law，256 字节 = 32 ms）尾部均携带 16 字节 TUTK `FRAMEINFO_t`：偏移 `8..11` 为机载循环帧序号（视频为 `0..511` 模 512 递增，可直接暴露机器人端真实丢帧），偏移 `12..15` 为单调递增的机载毫秒硬件采集时钟（视频稳定 `+33/+34 ms`、音频稳定 `+32 ms`，两者共用同一机载毫秒时钟原点）。
  - 录制视频时直接以视频首帧机载毫秒时钟作为 90 kHz PTS 基准（含 32 位回绕处理与宿主机单调钟回退），彻底消除无线传输造成的 `127~298 ms` 关键帧到达抖动；同时用每帧到达时刻与硬件 PTS 的下包络（`video_clock_anchor_mono_ns`）及离线滑动窗口将机载时钟锚定回本机单调时钟（[clock.go](../../bridges/windows/internal/tutk/clock.go)），与控制流、遥测流共用同一无 NTP 跳变单调时间轴。
- **解耦单剧集目录（`ebo.worldmodel.v1`）替代旧扁平 MP4 + 单时间轴**：
  - 每次录像产出独立目录 `local/recordings/ep-YYYYMMDD-HHMMSS[-<tag>]/`，内含 `manifest.json`、`video.mp4`、`audio.wav`（默认开启，可关）、`frames.jsonl`、`controls.jsonl` 与 `telemetry.jsonl`。
  - `video.mp4` 改为纯视频分段 HEVC MP4（`-an -c:v copy -tag:v hvc1 -movflags +frag_keyframe+empty_moov+default_base_moof`），实测 480P/1080P 均为 **0.000 ms 最大 PTS 误差**、0 字节错配、0 尾部丢帧、抗异常断电；音频在纯 Go 内直接解码 ITU-T G.711 A-law 写为无损 8 kHz 单声道 16-bit PCM `audio.wav`（[wav.go](../../bridges/windows/internal/media/wav.go)），并在 `telemetry.jsonl` 记录 `audio_sync` 机载硬件时间戳供离线脚本自动校准声画起点的毫秒偏置。
  - **线级控制全量捕获与未节流遥测**：所有发往 RDT 的控制帧（包括连续驾驶 `/drive`、自动看门狗刹车 `watchdog`、`move`、`trajectory`、`stop` 及功能开关）统一经 `SendControlRDT` 记录精确发包单调时刻、收到 RDT 确认单调时刻、RTT、当前机载速度/避障/防跌落参数；电量电压电流（约 1 Hz）、状态位、参数变更及人工打标（`marker`）不经 1 Hz 节流直写 `telemetry.jsonl`。
  - **离线校验与因果帧对齐（[scripts/ebo_dataset.py](../../scripts/ebo_dataset.py)）**：停录后服务端自动执行 `ffprobe` 逐帧核验并写入 `manifest.json`；离线提供 `ebo-cli record verify` 与 `scripts/ebo_dataset.py`（`inspect`、`align`、`measure-lag`）。默认 `align` 保持 `--lag-ms 0` 不人为平移原始时间戳，让世界模型直接学习物理响应延迟，同时为每帧输出 ZOH 动作（含 350 ms 看门狗衰减）、帧间时间加权平均动作、机载丢帧断裂标记（`is_gap`）及硬件时钟校准后的音频采样区间。

### 11. 运动 P 帧分批确认、双摇杆连续转向与起动延迟诊断（2026-12-21 实测上线）

- **全视频帧中途分批确认 + 45 ms 补确认兜底（[client.go](../../bridges/windows/internal/tutk/client.go)）**：
  - **已证实根因**：此前仅对视频关键帧（`chType == 0x05`）每收满 8 个 UDP 分片立即回发一次进度确认，而运动爆发期常见的 24~55 包大 P 帧（`chType == 0x07`）只能等待 120 ms 定时补确认，导致单帧拼包阻塞达 `126.5~131.7 ms`（中位）/ `225.5~255.4 ms`（最大）、每包耗时 `4.30~5.22 ms/pkt`（约为关键帧 `1.28~1.46 ms/pkt` 的 3.5~4 倍），进而把 1080P 原生实时到达起动延迟拖高至 `406.5~671.3 ms`，并诱发浏览器 WebRTC 抖动缓冲从无抖动基线的 `45~53 ms` 膨胀至 `170~307 ms`。
  - **修复与实测效果**：将每 8 包中途进度确认扩展至全部视频帧（`chType == 0x05 || chType == 0x07`），并将定时补确认周期从 `120 ms` 收紧至 `45 ms`。1080P 实机运动剧集实测：`>=16` 包大 P 帧（21 帧）拼包中位降至 `24.7 ms`（最大 `75.9 ms`、`1.11 ms/pkt`），`>=24` 包超大运动 P 帧（26~55 包）拼包中位降至 `49.8 ms`（最大 `75.9 ms`、`1.23 ms/pkt`，与关键帧 `1.08 ms/pkt` 持平）；1080P 原生实时到达起动延迟中位降至 `243.1~251.2 ms`（4 次爆发实测 `208.8~278.2 ms`），普通运动帧单帧抖动稳定在 `0.4~14.2 ms`；跨两轮运行累计超 26,000 帧 / 260,000 UDP 包零丢包、零乱序丢帧。
- **双摇杆连续转向模式切换（[mavlink.go](../../bridges/windows/internal/mavlink/mavlink.go)、[server.go](../../bridges/windows/internal/api/server.go)）**：
  - **已证实根因**：对比官方 ROLA 2.2.1 应用（`LiveViewModel.p` 对比 `LiveViewModel.q`、`RolaMiniLiveModel.j` 对比 `.k`）与实机逐帧位移测量证实，此前电机帧末字节固定填 `0`（单摇杆模式）会触发机载 IMU 相对航向锁定：连续按住前进期间再次按下同向转向（如 `up+left -> up -> up+left` 不停车）时，第二次同向角速度指令因相对航向已达成而被固件完全忽略（实测 `0°`）；原地纯转向即使给 `0.25` 极小输入也会在 `433 ms` 内猛甩约 `82~90°` 并立即锁平。
  - **修复与实测效果**：原生桥接全部电机指令（`/move`、`/trajectory`、`/drive`、`/stop`、看门狗自动刹车、离座）切换为官方双摇杆模式（`buttons = 1`，并在 `controls.jsonl` 如实记录）。实机开阔地板验证：(1) 连续不停车二次行进中左转（`0.40:-0.30:0.55 -> 0.40:0:0.30 -> 0.40:-0.30:0.55`）两段均顺利响应（第一段约 `+61.4°`、直行回正、第二段继续约 `+76.6°`），叠加右转（`0.40:+0.30:0.60`）顺利右转约 `27.5°`；(2) 原地纯转向彻底消除 90° 猛甩锁平，按住期间逐帧平稳连续旋转（`rx=+0.50` 持续 1.5 秒平滑右转 `28.7°`，指令与画面位移相关性达 `0.9064`；`rx=-0.50` 持续 0.9 秒平滑左转 `66.1°`）；(3) 零速双摇杆刹车指令收敛干净。
- **离线对齐与起动延迟诊断升级（[ebo_dataset.py](../../scripts/ebo_dataset.py)、[test_ebo_dataset.py](../../test/test_ebo_dataset.py)）**：
  - 修正 `_sample_zoh` 对双摇杆零速停车帧（`buttons=1` 但速度全 0）的 `active` 判定，避免把双摇杆刹车帧误标为活跃运动。
  - `measure-lag` 新增基于静止基线的真实运动起动检测（区分机载硬件采集起动延迟 `onset_capture_lag_p50_ms` 与宿主机实时到达起动延迟 `onset_arrival_lag_p50_ms`）以及大 P 帧/关键帧拼包耗时统计，避免单摇杆早停造成互相关峰值偏低。

## 实机验证清单与剩余未验证项

### 已在原生 Windows x86_64 正式实现实机验证（2026-11-26，零 WSL、零闭源库、无 `ioctl9930.bin`）

| 验证项 | 实测结果 |
|---|---|
| Go 单元测试（`bridges/windows/`） | 7/7 通过（MAVLink 帧字节与遥测解析、外层加扰全量/部分模式往返、小窗口乱序缓冲与 16 位回绕、HEVC 参数集检测） |
| 默认启动与跨后端 HTTP 契约测试 | `start_bridge.ps1` 默认拉起 `backend: "windows-native"`，`test/test_http_contract.py --expect-backend windows-native --with-reconnect` 8/8 通过（含 401 鉴权、网页面板、`/info`、JPEG 抓拍、眼灯开关与释放重连闭环） |
| 媒体流全链路与真实浏览器面板 | `ffprobe` 核验 `rtsp://127.0.0.1:8554/ebo` 输出 `hevc 848x480 30fps`；`POST /whep` 返回 HTTP 201 合法 WebRTC SDP 应答；`GET /hls/ebo/index.m3u8` 返回 HTTP 200 合法清单；`GET /snapshot.jpg` 照片清晰；真实 Chromium 浏览器打开共享网页面板直接通过 WebRTC 播放 848×480 H.265 实时画面，并验证眼灯开关、急停及“释放/重连”按钮切换恢复正常 |
| 18 分钟连续烤机与 16 位序号自然回绕 | 连续运行 18.2 分钟累计 32,713 帧视频（30.29 fps）、34,153 帧音频、90,090 个 UDP 包；**实机跨越 1 次 16 位收包序号自然回绕（`wraps=1`）**，乱序缓冲平稳吸收 `ooo=8`、`gaps=1`，全程 0 断线、0 卡顿、0 报错；6/6 定期抓拍（73~171 ms）与 3/3 RTSP 探测全部通过；内存与句柄稳定无泄漏（`ebo-win-bridge` 17.9→19.1 MB、`go2rtc` 17.3→19.0 MB） |
| 无光夜视与功能开关（RDT 双向确认） | 无光环境下 `night_on` 确认触发红外补光与纯黑白夜视（RGB 通道色差降为 `0.0`，细节清晰）；`avoid_off/on`、`fall_off/on`、`patrol_off` 全部 17~28 ms 收到机器人 RDT 确认 |
| 双方案互斥切换与回归 | `start_bridge.ps1 -Mode wsl` 自动停掉原生后端并拉起 WSL2 后端通过同一契约测试，再切回默认原生模式 1 秒内恢复音视频与电量遥测 |
| 多网卡自动选网与真实局域网 IP | 自动避开代理（`198.18.0.1`）与虚拟网卡，零配置发现机器人（SDK `4.3.6.3`）并正确回报物理局域网 RTSP 地址 |
| 休眠唤醒与无 `ioctl9930.bin` 开流 | 实机在休眠状态下发送 `action wake` 后即时恢复 848×480 HEVC、G.711 A-law 音频及电量/充电遥测 |
| 连续重连、高频遥控与移动回充（原型期实测） | 连续 5 次 300 ms 快速重连 5/5 在 ~0.5 秒恢复；16 Hz 高频遥控 20/20 确认（中位 10 ms）；离座微调后 `CMD_DOCK` 约 32.5 秒自主回座 |

### 2026-11-27 遥测扩展、1080P 边走边录与平滑轨迹新增实机验证

| 验证项 | 实测结果 |
|---|---|
| Go 单元测试（`bridges/windows/`） | **22/22 通过**（覆盖 MAVLink 全消息编解码、质量预设与事件总线、MPEG-TS 封装与单调 PTS、亮度网格 MAD 卡死计算、录像路径与参数校验、HTTP 扩展接口与轨迹校验、CLI 轨迹简写解析） |
| 扩展 HTTP 契约测试（含重连闭环） | `test/test_http_contract.py --expect-backend windows-native --with-reconnect` **9/9 通过**（2.99 秒，覆盖释放重连后即时抓拍、`/telemetry`、`/params?refresh=1`、`/quality?refresh=1`、`/record/status`） |
| 零移动协议探测与参数同步 | EBO SE 实机（SDK `4.3.6.3`）确认常规 RDT 仅下发 `207`/`222`/`203`/`228`，不上报 IMU/测距/轮圈数；`PARAM_REQUEST_READ(226)` 12/12 读回真实参数；SSE `GET /events` 返回 `200 text/event-stream` |
| 1080P 边走边录 + 3 段平滑轨迹 + 卡死检测 + 回充闭环 | 冷启动切换 `1080p`（`1920x1080 @ 4096 kbps`）并锁定画质（录像中改画质返回 HTTP 409），离座后连续执行 3 段平滑轨迹（30/30 RDT 确认，`visual_change_mad=65.36`、`possible_stall=false`），`ffprobe` 校验 MP4 为 `hevc (hvc1) 1920x1080 3.45s` + `aac 16kHz 3.48s`（音画差 `0.030s`、0 警告、120 帧/2 关键帧、880,545 字节），配套 `.timeline.jsonl` 完整记录关键帧、指令与电池事件，最后 `dock --wait` 23.3 秒回座并确认充电（`charge=1`） |

### 2026-12-20 世界模型采集端升级（统一时钟、解耦剧集与离线对齐）实机验证

| 验证项 | 实测结果 |
|---|---|
| 离线自动化测试全集 | Go 单元测试 **37/37 通过**（含 `tutk` 时钟/控制拦截、`media` 端到端剧集录测、`api` 新接口、`ebo-cli` 校验）；网页驾驶面板 [panel.test.mjs](../../test/panel.test.mjs) **20/20 通过**；Python 离线工具 [test_ebo_dataset.py](../../test/test_ebo_dataset.py) **3/3 通过** |
| 扩展 HTTP 契约测试（含重连） | `test/test_http_contract.py --expect-backend windows-native --with-reconnect` **9/9 通过**（2.72 秒） |
| 实机 480P 端到端剧集采集（充电座静止安全验证） | 95/95 帧精确匹配，**`max_pts_error_ms = 0.000 ms`**，0 字节错配，100% 机载硬件时钟（`dt_p50 = 33.0 ms`、`dt_p95 = 34.0 ms`，吸收 `127.442 ms` Wi-Fi 抖动）；12/12 线级控制全捕获（含 6 帧 `/drive`、1 帧 `watchdog auto_stop`、2 帧眼灯、3 帧急停，确认率 100%，RTT p50 `10.185 ms`）；`audio.wav` 24,160 采样（8 kHz 16-bit PCM，硬件时钟自动校准起点偏置 `134.0 ms`）；`marker` 与 `discard/undo` 闭环正常；`ebo-cli record verify` 与 `scripts/ebo_dataset.py inspect/align` 均通过 |
| 实机 1080P 端到端剧集采集（充电座静止安全验证） | 131/131 帧精确匹配，**`max_pts_error_ms = 0.000 ms`**，0 字节错配，吸收 `297.609 ms` Wi-Fi 抖动；自动通过机载循环帧号检出 1 处真实机载 3 帧丢帧（`dt_max = 133.0 ms`）并在离线对齐结果标为 `gap_frames = 1`；12/12 控制确认（RTT p50 `11.173 ms`）；`audio.wav` 34,880 采样（硬件时钟校准起点偏置 `207.5 ms`）；测后已恢复 480P、眼灯关闭并释放连接 |

### 2026-12-21 运动 P 帧分批确认与双摇杆连续转向实机验证

| 验证项 | 实测结果 |
|---|---|
| 离线自动化测试全集 | Go 全包单元测试全部通过（含 `tutk` 全视频帧分批确认测试、`mavlink` 双摇杆字节测试、`api` 控制记录测试）；网页驾驶面板 [panel.test.mjs](../../test/panel.test.mjs) **21/21 通过**；Python 离线工具 [test_ebo_dataset.py](../../test/test_ebo_dataset.py) **4/4 通过** |
| 扩展 HTTP 契约测试（含重连） | `test/test_http_contract.py --expect-backend windows-native --with-reconnect` **9/9 通过**（3.41 秒） |
| 实机 1080P 开阔地板双摇杆转向矩阵 | 249/249 帧容器校验通过（`max_pts_error_ms = 0.000 ms`、0 丢帧、80/80 控制确认 RTT p50 `6.578 ms`）；连续不停车二次 `up+left` 两段分别实测左转 `61.4°` 与 `76.6°`（改前第二段 `0°`），`up+right` 右转 `27.5°`，原地纯左转 `0.9 s` 连续转 `66.1°`；另一段 1080P 1.5 秒原地纯右转（117/117 帧）逐帧平滑右转 `28.7°`（零 90° 猛甩锁平，相关性 `0.9064`）；离线对齐正确将 44 帧双摇杆零速刹车帧标为非活跃 |
| 实机 1080P 运动 P 帧拼包与起动延迟对比 | `>=16` 包大 P 帧（21 帧）拼包中位 `24.7 ms`（`1.11 ms/pkt`），`>=24` 包超大运动 P 帧（26~55 包）拼包中位 `49.8 ms` / 最大 `75.9 ms`（改前 `126.5~131.7 ms` / 最大 `225.5~255.4 ms`、`4.30~5.22 ms/pkt`）；1080P 实时到达起动延迟中位 `243.1~251.2 ms`（改前 `406.5~671.3 ms`）；测后自主回充 29.3 秒确认充电（`charge=1`、电量 47%）、恢复休眠并释放会话 |

### 2026-12-24 官方标准五步会话释放与代理环境单播绑定实机验证

| 验证项 | 实测结果 |
|---|---|
| Go 全包单元测试（`bridges/windows/`） | 全部通过（新增 `TestCloseGracefulOfficialFullWireSequence` 校验 `0x02ff -> 0x0301 -> RDT 0x70/0x04/0x20/0x04 -> 3×0x0417` 完整线级顺序与 `TestRemoteDeviceClose0418TerminatesSessionCleanly` 校验机器人 `0x0418` 主动关闭处理） |
| 三模式原型对比与 300 ms 快速重连压测 | 软路由 `br-lan` 同步抓包证实：旧版 `0x0405` 释放后残留 `147~160` 包（`165~171 KB`、持续 `775~932 ms`）；官方完整五步断开累计 7 次释放全部 **0 尾包**，连续 4 轮 300 ms 快速重连 **4/4（100%）** 正常出流（对照跳过停流的精简模式在第 2~3 轮复现视频 0 包假死） |
| 正式桥接重编安装、契约测试与全链路端到端实机验收 | `install_skill.ps1 -Scope all` 同步更新 `local/bin` 与 4 处技能目录二进制，`test/test_http_contract.py --expect-backend windows-native --with-reconnect` **9/9 通过**；进一步在真实机器人（1080P 充电座状态）上连续执行 **4 轮 300 ms 极速 `release -> reconnect -> 新帧抓拍 + 12 项参数刷新`** + **世界模型剧集实录校验**（35/35 帧、`max_pts_error_ms = 0`、5/5 控制确认、无损 8 kHz WAV 字节一致） + **`ebo_brain localize --live` 实时视觉定位与释放**，全程软路由 `br-lan` 抓包（4.33 MB）核验 **6/6 正式会话均完整收发双向 RDT 退出握手与 `3 × 0x0417`，6/6 释放后尾包均为 0 包 / 0 字节** |

### 尚未实机验证（后续可选加固）

- **释放会话后切回手机 ROLA 应用 & 跨天/机器人重启凭据持久性**：已测双后端间及原生自身快速重连，手机端秒连与机器人物理重启后令牌是否持续有效需在实体手机与机器人上复核。
- **其余动态行为、反向语音对讲与原生 MQTT**：`patrol_on` 及避障/防跌落在自主行驶下的物理表现、反向喊话对讲及原生模式下的 MQTT Discovery 尚未逐项实现或实景核验。

## 相关资料

- [整体设计与排障记录](design.md)（项目级架构、双方案对比与 WSL2 方案排障记录）
- 正式源码：[go.mod](../../bridges/windows/go.mod) · [主入口](../../bridges/windows/cmd/ebo-win-bridge/main.go) · [统一时钟与帧头](../../bridges/windows/internal/tutk/clock.go) · [TUTK 客户端](../../bridges/windows/internal/tutk/client.go) · [乱序缓冲](../../bridges/windows/internal/tutk/reorder.go) · [MAVLink](../../bridges/windows/internal/mavlink/mavlink.go) · [媒体托管](../../bridges/windows/internal/media/media.go) · [剧集录制器](../../bridges/windows/internal/media/recorder.go) · [WAV 写入器](../../bridges/windows/internal/media/wav.go) · [HTTP 服务](../../bridges/windows/internal/api/server.go) · [离线校验与帧对齐](../../scripts/ebo_dataset.py)
- [项目总览](../../README.md) · [凭据与本地依赖提取指南](../user/credential-extraction.md) · [x86 局域网桥接与 API 使用手册](../user/x86-lan-api.md)

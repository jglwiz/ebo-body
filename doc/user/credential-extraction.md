# EBO SE 凭据与本地依赖提取指南

验证日期：2026-11-26。适用官方应用版本：ROLA `2.2.1`（`com.enabot.ebo.intl`，`versionCode=111`，内置 TUTK SDK `4.3.9.1`）。实测提取环境：Windows x86_64 + MuMu Android 12（`x86_64`，已开启 Root）+ Frida `16.7.19`。

本项目代码仓库不包含任何专有 SDK 动态库、Android 系统库或用户设备凭据。以下全部材料仅需从自有设备与官方应用中**一次性提取**；提取并验证完成后即可关闭模拟器并卸载测试环境，日常运行桥接服务不再依赖手机或模拟器。技术架构原因与更多排障记录见 [整体设计与排障记录](../dev/design.md)。

## 前提条件

- **机器人已配网绑定**：EBO SE 已通过官方 ROLA 应用完成首次 Wi-Fi 配网，并绑定到自己的 ROLA 账号下。
- **一次性 Root Android 环境**：推荐使用桌面端 x86_64 Android 12 模拟器（如 MuMu 模拟器，在设置中开启 Root 权限与 ADB 调试）；也可使用已获取 Root 权限的实体 Android 手机。
- **宿主机工具**：
  - `adb`（Android Platform Tools）
  - Python 3 与 `frida` / `frida-tools`（版本需与设备端 `frida-server` 一致，实测 `16.7.19`）
  - `unzip` 或 Python 标准库 `zipfile`

## 提取产物总览

全部产物均位于已被 `.gitignore` 忽略的本地目录，严禁提交到任何版本库：

| 产物类别 | 具体内容 | 提取来源 | 最终放置路径 |
| --- | --- | --- | --- |
| 32 位 ARM TUTK 动态库（4 个） | `libTUTKGlobalAPIs.so`、`libIOTCAPIs.so`、`libRDTAPIs.so`、`libAVAPIs.so` | ROLA APK 内 `lib/armeabi-v7a/` | `local/vendor/lib/` |
| 32 位 ARM Android bionic 运行库（8 个） | `linker`、`libc.so`、`libm.so`、`libdl.so`、`libc++.so`、`liblog.so`、`libstdc++.so`、`libnetd_client.so` | x86_64 模拟器的 `/system/bin/arm/` 与 `/system/lib/arm/`（或 32 位设备 `/system/bin/` 与 `/system/lib/`） | `local/vendor/bionic/` |
| 开流控制载荷（1 个） | 1016 字节原始二进制（`avSendIOCtrl` 类型 `0x9930`） | Frida 动态捕获 ROLA 打开实时画面过程 | `local/vendor/ioctl9930.bin` |
| 机器人连接凭据（5 项）与本地访问配置 | `EBO_LICENSE`、`EBO_UID`、`EBO_AUTHKEY`、`EBO_IDENTITY`、`EBO_TOKEN` | Frida 动态捕获 ROLA 启动与建连过程 | `config/bridge.env`（配合 `config/bridge_access.json`） |

> **双方案依赖差异**：默认启用的**原生 Windows 纯 Go 方案（方案 B，见 [原生 Windows 纯 Go 协议验证与方案 B 实现参考](../dev/native-windows-tutk-protocol.md)）** 仅需 `EBO_UID`、`EBO_AUTHKEY`、`EBO_IDENTITY`、`EBO_TOKEN` 4 项纯文本凭据，无需提取 `EBO_LICENSE`、TUTK 动态库、bionic 运行库及 `ioctl9930.bin`——仅使用原生 Windows 方案时可直接跳过步骤 1、步骤 2 与步骤 4 的阶段 B。若需使用 **WSL2 备选方案（方案 A，跨网段/NAT 场景）**，则按全文完成上述全部 4 类产物提取。

整体提取流程如下：

```mermaid
flowchart TD
  S1["1. 获取 ROLA 2.2.1 APK"] --> S2["2. 解压 4 个 armeabi-v7a TUTK 动态库"]
  S1 --> S4["4. 模拟器安装 ROLA 并部署 frida-server"]
  S3["3. 从模拟器或设备提取 8 个 32 位 ARM bionic 运行库"] --> S7["7. 组装本地配置并核验"]
  S2 --> S7
  S4 --> S5["5A. 登录后打开实时画面 (attach) 捕获 4 项凭据与 ioctl9930.bin"]
  S5 --> S6["5B. 强停后冷启动 (spawn) 补抓 EBO_LICENSE"]
  S6 --> S65["6. 强制停止模拟器内 ROLA 释放机器人单会话"]
  S65 --> S7
```

## 步骤 1：获取 ROLA 安装包并提取 TUTK 动态库

### 1.1 获取 APK

二选一：

1. **从已安装官方 ROLA 的 Android 手机导出（推荐，确保版本与当前机器人匹配）**：

```bash
adb -s <手机序列号> shell pm path com.enabot.ebo.intl
# 根据上一条输出的 package: 路径拉取到本地
adb -s <手机序列号> pull <输出中的 base.apk 路径> apk/rola-2.2.1-com.enabot.ebo.intl.apk
```

2. **使用已归档版本**：可参考 [apk/README.md](../../apk/README.md) 获取 `rola-2.2.1-com.enabot.ebo.intl.apk` 并核对 SHA-256 校验值。

### 1.2 解压 4 个 32 位 ARM 动态库

桥接程序 `ebo_bridge_439` 与 `qemu-arm` 采用 32 位 ARM ABI，必须提取 `lib/armeabi-v7a/` 目录下的动态库（不要使用 `arm64-v8a`）。在仓库根目录执行：

```bash
python3 -c "
import os, zipfile
apk = 'apk/rola-2.2.1-com.enabot.ebo.intl.apk'
dst = 'local/vendor/lib'
os.makedirs(dst, exist_ok=True)
names = ['libTUTKGlobalAPIs.so', 'libIOTCAPIs.so', 'libRDTAPIs.so', 'libAVAPIs.so']
with zipfile.ZipFile(apk) as z:
    for n in names:
        with z.open(f'lib/armeabi-v7a/{n}') as src, open(os.path.join(dst, n), 'wb') as out:
            out.write(src.read())
print('Extracted 4 TUTK libraries to', dst)
"
```

## 步骤 2：提取 8 个 32 位 ARM Android bionic 运行库

底层桥接程序依赖 Android bionic 动态链接器与基础运行库。根据你的提取设备选择对应源路径：

- **x86_64 Android 模拟器（如 MuMu Android 12，已实测）**：内置 ARM 转译层直接包含完整 32 位 ARM ELF 运行库，位于 `/system/bin/arm/linker` 与 `/system/lib/arm/`，无需另找 32 位实体手机。
- **32 位 Android 设备（或提供 32 位系统库的设备）**：位于 `/system/bin/linker` 与 `/system/lib/`。

以 x86_64 模拟器为例，连接 ADB 后一次性提取到 `local/vendor/bionic/`（若为 32 位设备，把命令中的 `/arm/` 去掉即可）：

```bash
mkdir -p local/vendor/bionic
adb -s <设备序列号> pull /system/bin/arm/linker local/vendor/bionic/linker
for lib in libc.so libm.so libdl.so libc++.so liblog.so libstdc++.so libnetd_client.so; do
  adb -s <设备序列号> pull "/system/lib/arm/$lib" "local/vendor/bionic/$lib"
done
```

### 校验 ELF 架构（必做）

提取后核对全部 8 个文件均应为 **ELF32 ARM（`e_machine=40`）**，防止误提取 x86 或 64 位版本导致启动段错误：

```bash
python3 -c "
import os, struct
d = 'local/vendor/bionic'
machines = {3: 'x86', 40: 'ARM(32)', 62: 'x86_64', 183: 'AArch64'}
for name in sorted(os.listdir(d)):
    p = os.path.join(d, name)
    if not os.path.isfile(p): continue
    hdr = open(p, 'rb').read(20)
    ok = (hdr[:4] == b'\x7fELF')
    cls = 'ELF32' if hdr[4] == 1 else 'ELF64'
    _, mach = struct.unpack('<HH', hdr[16:20])
    print(f'{name:20s} size={os.path.getsize(p):10d} elf={ok} {cls} {machines.get(mach, mach)}')
"
```

正常情况下全部 8 个文件都应显示 `elf=True ELF32 ARM(32)`。

## 步骤 3：部署 Frida 与 ROLA 应用

1. **宿主机安装 Frida**（确认版本号）：

```bash
pip install "frida==16.7.19" "frida-tools==13.7.1"
python3 -c "import frida; print(frida.__version__)"
```

2. **在模拟器或 Root 手机上安装 ROLA**：

```bash
adb -s <设备序列号> install -r apk/rola-2.2.1-com.enabot.ebo.intl.apk
```

3. **部署对应架构的 `frida-server`**：
   - 先用 `adb -s <设备序列号> shell getprop ro.product.cpu.abi` 查看目标架构（x86_64 模拟器为 `x86_64`，arm64 真机为 `arm64-v8a`）。
   - 从 Frida 官方 Release 下载与宿主机 `frida` 版本完全一致的 `frida-server-<版本>-android-<架构>.xz`（例如 `frida-server-16.7.19-android-x86_64.xz`），解压后推送并后台启动：

```bash
adb -s <设备序列号> push frida-server /data/local/tmp/frida-server
adb -s <设备序列号> shell "su -c 'chmod 755 /data/local/tmp/frida-server; killall frida-server 2>/dev/null; setsid /data/local/tmp/frida-server -l 127.0.0.1:27042 >/data/local/tmp/frida.log 2>&1 </dev/null &'"
adb -s <设备序列号> forward tcp:27042 tcp:27042
frida-ps -H 127.0.0.1:27042 | head -n 10
```

看到进程列表输出即表示 Frida 通信链路就绪。使用 `setsid` 启动可避免 ADB shell 会话结束时把 `frida-server` 一并终止。

## 步骤 4：通过 Frida Java 层挂钩捕获 5 项凭据与 `ioctl9930.bin`

### 4.1 为什么挂钩 Java 层与挂钩点对照

在 x86_64 模拟器中，ARM `.so` 运行在二进制转译层中，直接 Native Hook 容易出现偏移异常或崩溃。改由 Frida 挂钩 ROLA 的 Java 包装类 `com.tutk.IOTC.*` 可彻底避开转译层问题，在模拟器与实体机上均可稳定工作。

各目标项与挂钩点的对应关系如下：

| 目标项 | Java 类与方法 | 读取字段 / 参数 | 典型特征（用于自检） |
| --- | --- | --- | --- |
| `EBO_LICENSE` | `com.tutk.IOTC.TUTKGlobalAPIs.TUTK_SDK_Set_License_Key(String)` | 第 1 个参数 `key` | 较长字符串，**仅在冷启动初始化时调用一次** |
| `EBO_UID` | `com.tutk.IOTC.IOTCAPIs.IOTC_Connect_ByUIDEx(String, int, St_IOTCConnectInput)` | 第 1 个参数 `uid` | 20 位字符 |
| `EBO_AUTHKEY` | 同上 | `inp.authKey` | 8 位字符 |
| `EBO_IDENTITY` | `com.tutk.IOTC.AVAPIs.avClientStartEx(St_AVClientStartInConfig, St_AVClientStartOutConfig)` | `inCfg.account_or_identity` | UUID 格式字符串 |
| `EBO_TOKEN` | 同上 | `inCfg.password_or_token` | 非空令牌字符串 |
| `ioctl9930.bin` | `com.tutk.IOTC.AVAPIs.avSendIOCtrl(int, int, byte[], int)` | `ioType == 0x9930` 时的 `data` 前 `dataSize` 字节 | 原始二进制，长度 `1016` 字节 |

### 4.2 准备挂钩脚本与收集脚本

在本地临时位置（例如 `local/hook_rola.js`，已被 `.gitignore` 忽略）保存以下 Frida Java 层挂钩脚本：

```javascript
'use strict';

function bytesToHex(jbytes, maxLen) {
  if (!jbytes) return '';
  const n = (maxLen !== undefined && maxLen >= 0 && maxLen < jbytes.length) ? maxLen : jbytes.length;
  const out = [];
  for (let i = 0; i < n; i++) {
    out.push(((jbytes[i] & 0xff) >>> 0).toString(16).padStart(2, '0'));
  }
  return out.join('');
}

function safeField(obj, name) {
  try {
    if (!obj) return null;
    const f = obj[name];
    if (f && f.value !== undefined) return f.value;
    return f;
  } catch (e) {
    return null;
  }
}

Java.perform(function () {
  const TUTK = Java.use('com.tutk.IOTC.TUTKGlobalAPIs');
  TUTK.TUTK_SDK_Set_License_Key.overload('java.lang.String').implementation = function (key) {
    const ret = this.TUTK_SDK_Set_License_Key(key);
    send({ ev: 'TUTK_SDK_Set_License_Key', license: '' + key, ret: ret });
    return ret;
  };

  const IOTC = Java.use('com.tutk.IOTC.IOTCAPIs');
  IOTC.IOTC_Connect_ByUIDEx.overload('java.lang.String', 'int', 'com.tutk.IOTC.St_IOTCConnectInput').implementation = function (uid, sid, inp) {
    const authKey = safeField(inp, 'authKey');
    const ret = this.IOTC_Connect_ByUIDEx(uid, sid, inp);
    send({
      ev: 'IOTC_Connect_ByUIDEx',
      uid: '' + uid,
      authKey: authKey !== null ? '' + authKey : null,
      ret: ret
    });
    return ret;
  };

  const AV = Java.use('com.tutk.IOTC.AVAPIs');
  AV.avClientStartEx.overload('com.tutk.IOTC.St_AVClientStartInConfig', 'com.tutk.IOTC.St_AVClientStartOutConfig').implementation = function (inCfg, outCfg) {
    const info = {
      ev: 'avClientStartEx',
      account_or_identity: safeField(inCfg, 'account_or_identity'),
      password_or_token: safeField(inCfg, 'password_or_token')
    };
    const ret = this.avClientStartEx(inCfg, outCfg);
    info.ret = ret;
    send(info);
    return ret;
  };

  AV.avSendIOCtrl.overload('int', 'int', '[B', 'int').implementation = function (avIndex, ioType, data, dataSize) {
    const hex = bytesToHex(data, dataSize);
    const ret = this.avSendIOCtrl(avIndex, ioType, data, dataSize);
    send({ ev: 'avSendIOCtrl', ioType: ioType, dataSize: dataSize, dataHex: hex, ret: ret });
    return ret;
  };

  send({ ev: 'READY' });
});
```

再在本地临时位置（例如 `local/capture_creds.py`）保存宿主机端收集脚本。脚本只将捕获结果写入被忽略的本地文件，终端仅打印字段长度与返回码，不在控制台回显明文密钥：

```python
import json, os, subprocess, sys, time
import frida

PKG = 'com.enabot.ebo.intl'
HOOK_JS = 'local/hook_rola.js'
CREDS_JSON = 'config/captured_creds.json'
IOCTL9930_BIN = 'local/vendor/ioctl9930.bin'

os.makedirs(os.path.dirname(CREDS_JSON), exist_ok=True)
os.makedirs(os.path.dirname(IOCTL9930_BIN), exist_ok=True)
creds = json.load(open(CREDS_JSON, encoding='utf-8')) if os.path.exists(CREDS_JSON) else {}

def save_creds():
    with open(CREDS_JSON, 'w', encoding='utf-8') as f:
        json.dump(creds, f, indent=2, ensure_ascii=False)

def on_message(message, data):
    if message.get('type') != 'send':
        print('NON-SEND:', message, flush=True)
        return
    p = message.get('payload', {})
    ev = p.get('ev')
    if ev == 'TUTK_SDK_Set_License_Key' and p.get('license'):
        creds['EBO_LICENSE'] = p['license']
        save_creds()
        print(f'CAPTURED EBO_LICENSE (len={len(p["license"])}) ret={p.get("ret")}', flush=True)
    elif ev == 'IOTC_Connect_ByUIDEx':
        if p.get('uid'): creds['EBO_UID'] = p['uid']
        if p.get('authKey'): creds['EBO_AUTHKEY'] = p['authKey']
        save_creds()
        print(f'CAPTURED IOTC_Connect_ByUIDEx uid_len={len(p.get("uid") or "")} authKey_len={len(p.get("authKey") or "")} ret={p.get("ret")}', flush=True)
    elif ev == 'avClientStartEx':
        if p.get('account_or_identity'): creds['EBO_IDENTITY'] = p['account_or_identity']
        if p.get('password_or_token'): creds['EBO_TOKEN'] = p['password_or_token']
        save_creds()
        print(f'CAPTURED avClientStartEx id_len={len(p.get("account_or_identity") or "")} tok_len={len(p.get("password_or_token") or "")} ret={p.get("ret")}', flush=True)
    elif ev == 'avSendIOCtrl' and p.get('ioType') == 0x9930 and p.get('dataHex'):
        raw = bytes.fromhex(p['dataHex'])
        with open(IOCTL9930_BIN, 'wb') as bf:
            bf.write(raw)
        creds['ioctl9930_len'] = len(raw)
        save_creds()
        print(f'SAVED {IOCTL9930_BIN} ({len(raw)} bytes) ret={p.get("ret")}', flush=True)
    elif ev == 'READY':
        print('Hook READY', flush=True)

def main():
    mode = sys.argv[1] if len(sys.argv) > 1 else 'attach'
    serial = sys.argv[2] if len(sys.argv) > 2 else None
    adb_cmd = ['adb'] + (['-s', serial] if serial else [])
    subprocess.run(adb_cmd + ['forward', 'tcp:27042', 'tcp:27042'], check=True)

    dev = frida.get_device_manager().add_remote_device('127.0.0.1:27042')
    if mode == 'spawn':
        pid = dev.spawn([PKG])
        sess = dev.attach(pid)
        sc = sess.create_script(open(HOOK_JS, encoding='utf-8').read())
        sc.on('message', on_message)
        sc.load()
        time.sleep(1.0)
        dev.resume(pid)
        print(f'Spawned pid={pid}', flush=True)
    else:
        proc = next((p for p in dev.enumerate_processes() if p.name == PKG), None)
        if not proc:
            raise SystemExit(f'{PKG} is not running')
        sess = dev.attach(proc.pid)
        sc = sess.create_script(open(HOOK_JS, encoding='utf-8').read())
        sc.on('message', on_message)
        sc.load()
        print(f'Attached pid={proc.pid}', flush=True)

    try:
        while True:
            time.sleep(0.5)
    except KeyboardInterrupt:
        pass

if __name__ == '__main__':
    main()
```

### 4.3 执行两阶段捕获

因为 `TUTK_SDK_Set_License_Key` 仅在冷启动（`SplashActivity`）初始化时执行一次，推荐分两步稳妥收齐全部 6 项数据：

1. **阶段 A（`attach` 模式：登录并打开实时画面）**：
   - 先关闭手机端 ROLA 应用，避免占用机器人唯一的客户端会话。
   - 在模拟器或 Root 手机上打开 ROLA，完成账号登录（确保首页能看到已绑定的 EBO SE）。
   - 在电脑终端启动 `attach` 监听：
     ```bash
     python3 local/capture_creds.py attach <设备序列号>
     ```
   - 在 ROLA 中点击进入 EBO SE 实时画面，等待看到视频画面出图。此时终端会依次输出 `IOTC_Connect_ByUIDEx`、`avClientStartEx` 以及 `SAVED local/vendor/ioctl9930.bin (1016 bytes)`。按 `Ctrl+C` 结束本阶段监听。

2. **阶段 B（`spawn` 冷启动模式：补抓 `EBO_LICENSE`）**：
   - 登录态已持久化到本地。先强制停止 ROLA，再以 `spawn` 模式冷启动注入：
     ```bash
     adb -s <设备序列号> shell am force-stop com.enabot.ebo.intl
     python3 local/capture_creds.py spawn <设备序列号>
     ```
   - 等待约 5~10 秒，终端输出 `CAPTURED EBO_LICENSE (len=...)` 后按 `Ctrl+C` 停止脚本。

3. **立即释放机器人单会话（必做）**：
   - 提取完成后务必立刻强停测试环境中的 ROLA（并可关闭模拟器）：
     ```bash
     adb -s <设备序列号> shell am force-stop com.enabot.ebo.intl
     ```

## 步骤 5：组装本地配置与完整性核验

1. **生成 `config/bridge.env`**：复制 [config/bridge.env.example](../../config/bridge.env.example) 为 `config/bridge.env`，将 `config/captured_creds.json` 中的 `EBO_LICENSE`、`EBO_UID`、`EBO_AUTHKEY`、`EBO_IDENTITY`、`EBO_TOKEN` 填入对应项，并自定义 `EBO_STREAM_USER`/`EBO_STREAM_PASS`（RTSP 账号密码）和 `EBO_WEB_USER`/`EBO_WEB_PASS`（网页与 HTTP API 的 Basic 认证账号密码）。
2. **生成 `config/bridge_access.json`**：复制 [config/bridge_access.example.json](../../config/bridge_access.example.json) 为 `config/bridge_access.json`，填写与 `config/bridge.env` 一致的 `stream_user`、`stream_pass`、`web_user`、`web_pass`（供 `scripts/ebo_cli.py` 自动读取）。
3. **完整性核验（脱敏自检，不回显密钥）**：

```bash
python3 -c "
import json, os
need_lib = ['libTUTKGlobalAPIs.so', 'libIOTCAPIs.so', 'libRDTAPIs.so', 'libAVAPIs.so']
need_bio = ['linker', 'libc.so', 'libm.so', 'libdl.so', 'libc++.so', 'liblog.so', 'libstdc++.so', 'libnetd_client.so']
print('TUTK libs:', all(os.path.isfile(f'local/vendor/lib/{n}') for n in need_lib))
print('bionic libs:', all(os.path.isfile(f'local/vendor/bionic/{n}') for n in need_bio))
print('ioctl9930 bytes:', os.path.getsize('local/vendor/ioctl9930.bin') if os.path.isfile('local/vendor/ioctl9930.bin') else 0)
env = {}
for line in open('config/bridge.env', encoding='utf-8'):
    line = line.strip()
    if line and not line.startswith('#') and '=' in line:
        k, v = line.split('=', 1)
        env[k] = v
for k in ['EBO_LICENSE', 'EBO_UID', 'EBO_AUTHKEY', 'EBO_IDENTITY', 'EBO_TOKEN']:
    print(f'  {k}: present={bool(env.get(k))} len={len(env.get(k, \"\"))}')
acc = json.load(open('config/bridge_access.json', encoding='utf-8'))
print('bridge_access keys:', sorted(acc.keys()))
"
```

确认全部项均存在、5 项凭据非空且 `ioctl9930.bin` 为 1016 字节后，即可转到 [x86 局域网桥接与 API 使用手册](x86-lan-api.md) 启动桥接服务并进行实机验证。

## 常见问题与边界说明

- **MuMu 模拟器启动报 `VERR_SVC_ROOT_NOT_WRITABLE`**：系当前用户主目录下缺失 `.MUMUVMM` 空目录导致，手动创建该空目录后即可正常开机并连通 ADB。
- **阶段 A 抓不到 `EBO_LICENSE`**：属于正常现象，因为许可密钥仅在应用冷启动初始化时提交一次，执行阶段 B（`am force-stop` 后 `spawn` 启动）即可补齐。
- **凭据齐全但桥接仍连不上机器人**：优先确认手机与模拟器中的官方 ROLA 均已彻底关闭或强停（机器人同一时刻仅允许 1 个客户端会话）；若在 WSL2 NAT 下报域名解析错误 `-2`，参考 [整体设计与排障记录](../dev/design.md) 中的 `/system/etc/hosts` 排障说明。
- **版本与有效期边界**：
  - 本指南挂钩类名与签名基于 ROLA `2.2.1`（`com.enabot.ebo.intl`，TUTK SDK `4.3.9.1`）实测确认；后续新版 ROLA 若修改包名、混淆 `com.tutk.IOTC.*` 或升级 SDK 主版本，需先反编译 DEX 核对方法签名。
  - `EBO_TOKEN` 在跨月或机器人重置配网后的长期有效期尚未完成长周期实测；如后续出现认证失败，可重新执行一次步骤 4 刷新凭据。

返回 [项目总览](../../README.md) · 前往 [x86 局域网桥接与 API 使用手册](x86-lan-api.md) · 查看 [整体设计与排障记录](../dev/design.md)。

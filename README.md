# TachanShare

轻量、低延迟、支持高码率 60fps 与进程级语音隔离的自托管屏幕共享方案。

基于 **LiveKit SFU + WebRTC + Go 原生 Windows 硬编推流器** 构建：观众无需安装任何软件，浏览器直接打开即可看；推流端可在浏览器原生共享与 **「⚡ 极速模式（Windows GPU 零拷贝硬编）」** 间无缝切换，并支持多中转节点自动定位与 OBS WHIP 直推。

---

## 核心特性

### 1. 双模式共享 + 类 Discord 零拷贝直编 + 0ms 无感调参
- **浏览器模式**：支持 SFU 中转与 P2P 直连（失败自动回退 SFU），零客户端依赖。
- **⚡ 极速模式（Windows 原生单文件客户端 `TachanShare.exe`，约 8.5 MB 压缩包，零 FFmpeg 依赖）**：
  - 通过 `tachanshare://` 自定义协议由网页一键唤醒，关闭网页后自动退出（无开机自启、无后台常驻）。
  - 内嵌 662 KB 原生 C++ 采集编码核心（`tachan_capture.dll`，静态 CRT `/MT` 零运行库依赖，含静态 `libopus 1.5.2`）：
    - **全显存零拷贝管线**：`WGC（Windows Graphics Capture）→ D3D11 VideoProcessor（VRAM 内 BGRA→NV12 + BT.709 + 硬件缩放）→ 异步 Media Foundation 硬件 MFT`；
    - **一套引擎通吃 N/A/I 三家显卡**：自动命中 NVIDIA / AMD / Intel 硬件 MFT（**AV1 / H.265 / H.264**），无硬编时自动回落系统软编 MFT，同目录放有 `ffmpeg.exe` 时亦可无缝兜底；
    - **0ms 无感动态改码率**：推流期间在网页改码率或触发拥塞保护升降码率时，直接调用 `ICodecAPI::SetValue(CODECAPI_AVEncCommonMeanBitRate)` 原地生效，**彻底消除重启编码器导致的 1–2 秒黑屏闪断**；
    - **1 帧响应 RTCP PLI**：收到 LiveKit SFU 发来的 PLI / FIR 请求后，直通 `CODECAPI_AVEncVideoForceKeyFrame` 在下一帧（~3–4ms）立刻产出带 VPS/SPS/PPS 的 IDR 关键帧；
    - **AV1 → H.264 自动回退**：原生编码首选 AV1，当设备无 AV1 硬编时直接回退高兼容性 H.264（跳过 H.265，避免部分浏览器无法硬解），同时支持最高 **1080p / 2K @ 60fps、4–60 Mbps**，开关声音与切码率视频均 0 中断。
  - **多人同看网格与接收端默认静音保护**：网页端支持多人同时共享同屏网格/主视图切换，且新加入观众及所有远端音轨默认静音并保持独立音量记忆。
  - **在线一键自更新**：控制面提供 `/api/client-version` 实时校验客户端 SHA-256，网页端可一键下载新版并原子替换重启（`TachanShare.exe.old` 平滑切换）。
- **OBS WHIP 桥接**：内置本地 `/whip` 入口，可直接用 OBS 推流到任意 LiveKit 房间节点。

### 2. Windows 进程级语音隔离（防语音回声）
- **共享单个窗口**：通过 Windows 10 2004+ / Win11 WASAPI Process Loopback 仅捕获目标窗口所属进程的音频。
- **共享整个屏幕**：自动启用多应用混音器，捕获游戏、音乐、浏览器等所有正常音频，同时自动排除常见语音软件进程（TeamSpeak、QQ/TIM、微信/企微、Discord、KOOK、OOPZ、YY、小黑盒语音、腾讯会议、Telegram、飞书、钉钉、Zoom、Teams、Skype 等），避免开黑语音回声。

### 3. 跨境 / 高码率链路抗抖动与闭环拥塞控制
- **90kHz 锁相 CFR 时钟（`rtpPllClock`）**：以精确 `90000/fps` 步进并按墙钟极缓锁相纠偏，消除管道调度抖动与时钟漂移引起的微卡顿。
- **音频旁路平滑 Pacer**：视频走 LeakyBucket 平滑发送（按码率自适应突发倍率），Opus 音频旁路直通，视频关键帧不阻塞音频。
- **上行 + 下行双向拥塞保护**：
  - 上行监听 SFU 回传的 RTCP `NACK` / `ReceiverReport` / `PLI`；
  - 下行由网页观众端检测丢包/冻结/高频重传，经 DataChannel 定向发送 `rx-cong` 反馈；
  - 持续拥塞时自动阶梯降码率（最低 `4 Mbps`）、按低上限节点观众数动态封顶码率、保留 **5 分钟拥塞上限记忆**防来回抖动，并以原生 6s 长 GOP 搭配 PLI 瞬时 IDR 提升画质稳定性。
- **动态 FlexFEC-03 前向纠错**：发布端协商 `video/flexfec-03`（PT `115`），开播前 6 秒按 `10%` 预热保护初始关键帧，随后按上行丢包与 NACK 在 `0%–25%` 间自适应调节，配合 LiveKit SFU `rtc.flexfec.upstream_enabled: true` 实现零 RTT 重传恢复。
- **观众端三档防卡平滑缓冲与按 RTT 自适应**：提供 **均衡 / 平滑 / 影院** 三档抗抖缓冲（0ms 实时生效，`jitterBufferTarget` 与 `playoutDelayHint` 协同音画同步），角标悬停可实时查看 `缓冲 / 抖动 / 重传 / 冻结 / RTT`。
- **跨境 TLS 兼容**：客户端启用 `//go:debug tlsmlkem=0` 与经典曲线配置，避免 Go 1.24+ 后量子大 ClientHello 在部分网络环境下握手超时。

---

## 系统架构

```mermaid
flowchart LR
    subgraph Host["推流端 (Windows)"]
        WebHost["浏览器网页端<br/>(选窗 / 实时调参 / 房间控制)"]
        Native["TachanShare.exe<br/>(Go + WGC/D3D11/MFT 零拷贝硬编 + WASAPI/Opus)"]
        OBS["OBS Studio (可选)<br/>WHIP 推流"]
        WebHost -- "localhost:17885<br/>/api/sources, /api/start, /api/update" --> Native
        OBS -- "POST /whip" --> Native
    end

    subgraph Primary["主入口服务器 (Nginx + API + 主 SFU)"]
        Nginx["Nginx HTTPS / WSS"]
        API["web/server.py<br/>Token 签发 & 跨节点房间定位"]
        SFU1["LiveKit SFU (主节点)"]
        Nginx --> API
        Nginx -- "/rtc" --> SFU1
        API -- "ListRooms (Admin JWT)" --> SFU1
    end

    subgraph Relay["扩展中转节点 (可选，多台)"]
        SFU2["LiveKit SFU (高带宽节点)<br/>UDP 7882 / TCP 7881"]
        API -. "ListRooms (Admin JWT)" .-> SFU2
    end

    subgraph Viewer["观众端 (任意设备浏览器)"]
        WebViewer["Web UI<br/>(自适应缓冲 + rx-cong 拥塞反馈)"]
    end

    Native -- "WebRTC UDP/TCP 推流" --> SFU1
    Native -. "切节点时直连" .-> SFU2
    SFU1 -- "WebRTC 转发" --> WebViewer
    SFU2 -. "WebRTC 转发" .-> WebViewer
    WebViewer -- "DataChannel rx-cong" --> SFU1
```

---

## 目录结构

```text
.
├── client/                              # Windows 64 位原生推流器 (纯 Go 零 CGO + 内嵌 C++ 零拷贝核心)
│   ├── go.mod / go.sum
│   ├── main.go                          # 推流主流程、锁相时钟、Pacer、双向拥塞控制、0ms 调码率与 PLI 直通
│   ├── native_capture_windows.go        # 零 CGO 动态加载 tachan_capture.dll 与嵌入式 Opus 写入器
│   ├── embed_dll_windows.go             # `-tags embed_native_dll` 单文件内嵌 DLL 入口
│   ├── embed_dll_stub_windows.go        # 无 Windows SDK 交叉编译时的回退空实现
│   ├── audio_windows.go                 # WASAPI 进程级捕获 + 语音排除多应用混音器 (优先内置 libopus)
│   ├── sources_windows.go               # 显示器 / 窗口枚举与缩略图抓取
│   ├── whip_bridge.go                   # 本地 OBS WHIP -> LiveKit 桥接
│   ├── win_windows.go                   # 高精度定时器、进程优先级、托盘图标、协议注册
│   └── native/                          # 类 Discord 全显存零拷贝采集编码核心 (C++20 / MSVC /MT)
│       ├── tachan_capture.h             # 极简 C ABI (Start / Stop / SetBitrate / ForceIDR / ReadPacket / Opus)
│       ├── tachan_capture.cpp           # WGC -> D3D11 NV12 -> 异步 Media Foundation MFT + 静态 libopus
│       ├── test_capture.cpp             # 本机 GPU 实时基准测试 (60fps / 0ms 改码率 / ForceIDR 延迟)
│       └── build.cmd                    # 自动探测 VS/CMake、拉取校验 libopus 1.5.2 并一键编译 DLL
├── web/
│   ├── server.py                        # 无状态 Token 签发 & 多节点房间自动定位 API
│   ├── config.example.json              # 多节点配置模板（复制为 config.json 后填写）
│   └── static/
│       └── index.html                   # 单文件暗色 Web 前端（SFU/P2P + 极速模式 + 实时诊断）
├── deploy/
│   ├── livekit/
│   │   ├── livekit.primary.example.yaml # 主节点 LiveKit 配置模板 (6000 包缓冲 + upstream FlexFEC)
│   │   └── livekit.relay.example.yaml   # 高码率中转节点模板 (6000 包缓冲 + upstream FlexFEC)
│   ├── nginx/
│   │   ├── share-primary.conf           # 主入口 Nginx 配置（静态页 + /api/ + /rtc）
│   │   └── share-relay.conf             # 扩展 SFU 节点 Nginx 配置（/rtc + /twirp/）
│   ├── systemd/
│   │   ├── livekit.service
│   │   └── livekit-web.service
│   └── sysctl-livekit.conf              # Linux UDP 缓冲与 BBR/fq 内核调优
└── scripts/
    ├── build-client.sh                  # 一键交叉编译 TachanShare.exe 并打包便携 ZIP
    └── usage.txt                        # 绿色版客户端使用说明
```

---

## 服务端完整部署步骤

> 环境要求：Linux VPS（Debian 12/13 或 Ubuntu 22.04+），已解析域名并申请 HTTPS 证书（如 Certbot / acme.sh）。

### 0. 开放防火墙端口（每个 SFU 节点）

| 端口 | 协议 | 用途 |
|---|---|---|
| `443` | TCP | HTTPS 网页 / WSS 信令 |
| `7881` | TCP | LiveKit WebRTC over TCP 回落 |
| `7882` | UDP | LiveKit WebRTC 主媒体流（单端口 mux） |

### 1. 内核网络参数调优（推荐所有节点执行）

```bash
sudo cp deploy/sysctl-livekit.conf /etc/sysctl.d/99-livekit.conf
sudo sysctl --system
```

### 2. 安装并配置 LiveKit SFU

```bash
sudo useradd --system --no-create-home --shell /usr/sbin/nologin livekit
sudo mkdir -p /opt/livekit/web/static/downloads

# 从 LiveKit Releases 下载最新版 livekit-server（Linux amd64）
curl -sSL https://get.livekit.io | sudo bash
sudo cp "$(which livekit-server)" /opt/livekit/livekit-server

# 生成 API Key / Secret
/opt/livekit/livekit-server generate-keys
```

复制并编辑配置：

```bash
sudo cp deploy/livekit/livekit.primary.example.yaml /opt/livekit/livekit.yaml
sudo nano /opt/livekit/livekit.yaml
# 替换 YOUR_PUBLIC_IPV4 与生成的 API_KEY / API_SECRET
```

> **高码率提示**：若节点带宽充足且需要跑 `40–50 Mbps`（约 5300 包/秒），请将 `packet_buffer_size_video` 设为 `6000`（见 `livekit.relay.example.yaml`），避免高 RTT 下重传包超出缓冲窗口。

安装并启动 systemd 服务：

```bash
sudo cp deploy/systemd/livekit.service /etc/systemd/system/
sudo chown -R livekit:livekit /opt/livekit
sudo chmod 600 /opt/livekit/livekit.yaml
sudo systemctl daemon-reload
sudo systemctl enable --now livekit.service
sudo systemctl status livekit.service
```

### 3. 部署控制面 API 与 Web 前端（主入口节点）

```bash
sudo cp web/server.py /opt/livekit/web/server.py
sudo cp web/static/index.html /opt/livekit/web/static/index.html
sudo cp web/config.example.json /opt/livekit/web/config.json

# 下载 LiveKit 浏览器 SDK 到静态目录
sudo curl -fsSL "https://cdn.jsdelivr.net/npm/livekit-client@2/dist/livekit-client.umd.min.js" \
  -o /opt/livekit/web/static/livekit-client.umd.min.js
```

编辑 `/opt/livekit/web/config.json`：
- 修改 `room_password` 为你的房间访问密码；
- 按实际部署的节点填写 `nodes`（`ws_url`、`api_key`、`api_secret`、`max_bitrate`）；
- 前端页面启动时会自动请求 `GET /api/nodes` 动态渲染节点列表与码率上限，增删节点或改限速无需修改 `index.html`。

启动控制面服务：

```bash
sudo cp deploy/systemd/livekit-web.service /etc/systemd/system/
sudo chown -R livekit:livekit /opt/livekit/web
sudo chmod 600 /opt/livekit/web/config.json
sudo systemctl daemon-reload
sudo systemctl enable --now livekit-web.service
sudo systemctl status livekit-web.service
```

### 4. 配置 Nginx 反向代理

```bash
sudo cp deploy/nginx/share-primary.conf /etc/nginx/sites-available/share.conf
sudo nano /etc/nginx/sites-available/share.conf
# 替换 share.example.com 与 SSL 证书路径

sudo ln -sf /etc/nginx/sites-available/share.conf /etc/nginx/sites-enabled/share.conf
sudo nginx -t && sudo systemctl reload nginx
```

### 5. （可选）接入更多中转 SFU 节点

1. 在新 VPS 上重复 **步骤 0–2**（使用 `deploy/livekit/livekit.relay.example.yaml`）；
2. 在新 VPS 配置 `deploy/nginx/share-relay.conf`（反代 `/rtc` 与 `/twirp/livekit.RoomService/`，以便主节点跨服探测在线房间）；
3. 将新节点的 `ws_url`、`api_key`、`api_secret`、`max_bitrate` 加入主节点 `/opt/livekit/web/config.json` 并重启 `livekit-web.service`。

---

## 编译与打包 Windows 原生客户端

### 方式 A：单文件零 FFmpeg 版（推荐，约 8.5 MB ZIP，需 Windows + MSVC + Windows SDK + Go 1.24+）

```cmd
:: 1. 编译原生 WGC + D3D11 + Media Foundation MFT + 静态 libopus 1.5.2 核心 DLL
::    （自动通过 vswhere 定位 VS/CMake，自动下载校验 libopus 源码并复制到 client\tachan_capture.dll）
client\native\build.cmd

:: 2. 编译单文件 TachanShare.exe（自动内嵌 DLL）并打包 dist\TachanShare-Win64.zip
bash ./scripts/build-client.sh
```

> 也可以直接推送 `v*` Tag 或查看 GitHub Actions `Build Zero-FFmpeg Windows Client` 工作流，CI 会自动在 `windows-latest` 上编译出单文件 `TachanShare-Win64.zip` 与 `SHA256SUMS.txt`。

### 方式 B：Linux / macOS 纯 Go 交叉编译（回退模式）

无 Windows SDK 时仍可直接交叉编译 `TachanShare.exe`（运行时自动加载同目录 `tachan_capture.dll`，未找到则回落 `ffmpeg.exe`）：

```bash
# 仅编译 TachanShare.exe（输出到 dist/TachanShare.exe）
./scripts/build-client.sh

# 如需附带 FFmpeg 打包（备选）
FFMPEG_BIN=/path/to/ffmpeg.exe ./scripts/build-client.sh
```

将打包好的 `dist/TachanShare-Win64.zip` 与 `dist/TachanShare.exe` 放到主入口服务器的 `/opt/livekit/web/static/downloads/`（`server.py` 的 `/api/client-version` 会自动计算 `TachanShare.exe` 的 SHA-256），网页端点击「⚡ 极速」即可支持首次一键下载与后续在线一键自更新。

---

## 客户端使用说明（给团队成员）

1. 下载并**解压** `TachanShare-Win64.zip` 到固定目录（如 `D:\TachanShare`）；单文件版内置 GPU 零拷贝引擎与 Opus 编码器，无需安装 FFmpeg 或 VC++ 运行库。
2. 双击运行一次 `TachanShare.exe` 完成协议注册（免管理员权限；或在命令行执行 `TachanShare.exe -register-only`）。
3. 浏览器打开你的共享站点进入房间 → 打开「⚡ 极速」→ 点击「开始共享屏幕」（首次弹窗勾选「始终允许打开 TachanShare」）。
4. **OBS WHIP 推流**：保持 `TachanShare.exe` 运行，点击网页右上角「⚙ 高级 → 复制 OBS WHIP 服务器地址」，在 OBS 推流设置中选择服务 `WHIP`，粘贴服务器地址，Bearer 令牌填房间密码。
5. **卸载**：运行 `TachanShare.exe -unregister` 清理协议注册表后直接删除文件夹即可。

---

## 常见问题排查

- **跨境高 RTT 下偶尔卡顿 / 丢包**：
  - 优先使用低延迟或高带宽节点；若校园网/运营商对 UDP 限速，可在网页右上角「⚙ 高级 → 传输协议」切换为 **强制 TCP**。
  - 若观众侧出现持续丢包/冻结，极速模式会自动触发「拥塞保护」阶梯降码率与短 GOP，保证 60fps 不锁死。
- **高码率（40–50 Mbps）出现重传雪崩**：
  - 确认中转节点 `livekit.yaml` 中 `packet_buffer_size_video` 已设为 `6000` 并已应用 `deploy/sysctl-livekit.conf`。
- **单窗/全屏声音未捕获**：
  - 进程级 WASAPI Loopback 需要 Windows 10 2004（Build 19041）或更高版本；目标应用在开始捕获后产生声音即可被混音器动态挂载。

---

## 借物表与致谢（Credits & Dependencies）

本项目基于以下优秀的开源项目与工具构建：

| 项目 | 协议 | 用途 |
|---|---|---|
| [LiveKit](https://github.com/livekit/livekit)（`livekit-server`、`server-sdk-go/v2`、`client-sdk-js`、`mediatransportutil`） | Apache-2.0 | WebRTC SFU 媒体转发、房间与信令协议、Go 推流 SDK、浏览器播放 SDK 与 Pacer 基础组件 |
| [Pion WebRTC](https://github.com/pion/webrtc)（`webrtc/v4`、`interceptor`、`rtcp`） | MIT | Go 端 WebRTC 传输、RTCP NACK/PLI/RR 拥塞拦截、媒体读取及本地 WHIP 服务端 |
| [Opus (libopus)](https://opus-codec.org/) | BSD-3-Clause | 静态编入 `tachan_capture.dll` 的实时 48kHz 立体声 Opus 音频编码器（128kbps CBR + In-Band FEC），消除音频 FFmpeg 依赖 |
| [FFmpeg](https://ffmpeg.org/) | LGPL / GPL | 可选回退编码器（仅在原生 `tachan_capture.dll` 不可用时按需调用，不随本源码仓或默认单文件包分发） |
| [golang.org/x/sys/windows](https://pkg.go.dev/golang.org/x/sys/windows) | BSD-3-Clause | 纯 Go（零 CGO）调用 Win32 窗口枚举、高精度定时器、托盘与 COM / WASAPI 接口 |
| [Nginx](https://nginx.org/) | 2-clause BSD | 主入口与扩展中转节点的 HTTPS / WSS 反向代理 |
| [OBS Studio](https://obsproject.com/) | GPL-2.0 | 可选外部推流客户端，通过内置 WHIP 桥接直推 LiveKit 房间 |

---

## 思路参考（Design References）

- **类 Discord 全显存零拷贝管线（`WGC → D3D11 NV12 → Media Foundation MFT`）**：参考 [mmozeiko/wcap](https://github.com/mmozeiko/wcap)（Unlicense）的极简 WGC + D3D11 + Media Foundation 架构，以及 [niposch/SecondScrn](https://github.com/niposch/SecondScrn) / Chromium `MediaFoundationVideoEncodeAccelerator` 的异步 MFT 驱动实践；通过 `ICodecAPI` 实现 0ms 动态改码率（`CODECAPI_AVEncCommonMeanBitRate`）与 1 帧响应 RTCP PLI（`CODECAPI_AVEncVideoForceKeyFrame`），并以 662 KB 独立 C++ DLL 供纯 Go 零 CGO 调用。
- **Windows 进程级音频隔离与混音**：参考 Microsoft 官方 [ApplicationLoopback](https://github.com/microsoft/windows-classic-samples/tree/main/Samples/ApplicationLoopback) 示例（Windows 10 2004+ `AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK`）以及 [bozbez/win-capture-audio](https://github.com/bozbez/win-capture-audio) / Discord 应用音频隔离的进程排除思路；本项目以纯 Go 零 CGO 直接调用 COM vtable，实现单窗精准采音与全屏多应用 48kHz 实时混音（自动排除常见语音软件进程），并直接交由内嵌 `libopus` 编码发送。
- **低延迟编码与 FFmpeg 回退调优**：参考 OBS Studio 与 [Sunshine](https://github.com/LizardByte/Sunshine) 在 Windows 下的低延迟串流实践，保留基于 `gfxcapture` + NVENC ULL / AMF / QSV 的回退链路。
- **OBS WHIP 接入标准**：遵循 [RFC 9725 (WHIP)](https://datatracker.ietf.org/doc/html/rfc9725) 协议规范，在本地客户端内置轻量 WHIP 桥接并转发 RTCP PLI 关键帧请求。
- **跨境高码率抗卡顿与闭环拥塞控制**：借鉴 WebRTC LeakyBucket Pacing、动态 `jitterBufferTarget` / `playoutDelayHint` 与 RTCP 拥塞反馈思路；针对 SFU 架构中「推流端感知不到观众下行丢包」的盲区，补充了观众侧 DataChannel 定向 `rx-cong` 反馈、自动阶梯降码率与拥塞态动态短 GOP。

---

## License

[MIT](./LICENSE)

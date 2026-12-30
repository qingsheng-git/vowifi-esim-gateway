# vowifi-esim-gateway (`esim-smsd`)

基于纯用户态 VoWiFi（Wi-Fi Calling）与 PC/SC 物理 eUICC 读卡器构建的 macOS 短信与 AI 语音网关。无需越狱、无需 `root` / `sudo`，在 macOS 上通过 USB 智能卡读卡器直连可插拔 eUICC / SIM 卡，直接建立 3GPP ePDG IPsec 隧道并完成 IMS 注册，实现 **SMS 收发转发、AI 自动接听与双声道录音、硬件看门狗告警、以及内置局域网 Web 控制台**。

> [!NOTE]
> 默认内置 T-Mobile US / Tello (`310-260`) 运营商配置模板，可通过 `carriers/*.json` 与 `config.json` 适配其他支持 3GPP VoWiFi (EAP-AKA / IMS) 的运营商。

---

## 核心特性

- **零 `root` 纯用户态 VoWiFi 协议栈**：基于 [`damonto/ims-go`](https://github.com/damonto/ims-go)（gVisor `netstack` 用户态网络栈 + `purego` 直接调用 macOS 原生 `PCSC.framework`），不创建 `utun` 虚拟网卡、不修改宿主机路由表、不占用 `UDP 500` 特权端口。
- **SMS 收发与多通道转发**：收到短信先以 `0600` 权限落盘至 `data/messages.jsonl`，再通过本地 `imsg` 自动推送至 iMessage（若 `Messages.app` 未运行会自动静默拉起并重试），并支持可选 HTTP Webhook（如 Home Assistant）二次推送。
- **PC/SC 硬件看门狗与防刷屏告警**：常驻监督循环内置零 APDU 卡在位巡检、断线宽限期（`disconnect_grace`）、告警状态持久化去重与恢复通知；检测到 SIM PIN 锁或运营商鉴权拒绝时自动进入**安全停机**，绝不循环重试锁卡或撞库。
- **呼叫转移（双腿 RTP 桥接）与 AI 语音代接（可选）**：
  - 支持 4 种通话路由模式，可在 Web 控制台一键热切换并持久化至 `config.json`：
    - `forward_then_ai`（先转人工，无人接听转 AI 代接）：保持来电处于 `180 Ringing`，并行外呼目标号码；若目标号码在 `forward_ring_timeout`（推荐 `12s`–`18s`，避免运营商语音信箱抢接）内接通则实时桥接通话，若超时/拒接/失败则无缝切换至 AI 自动代接。
    - `forward`（仅呼叫转移 / 纯人工转接）：来电直接双腿外呼桥接至目标号码，超时或未接不进入 AI 代接。
    - `ai`（仅 AI 自动代接）：响铃等待 `ring_delay`（默认 `5s`）后自动接听（支持 `allowed_callers` 白名单与主叫提前挂断取消）。
    - `notify_only`（仅通知，不接听）：仅推送来电提醒，不外呼也不自动接听。
  - **VoWiFi 双腿 RTP 实时桥接**：通过同一 VoWiFi IMS 线路呼出第二条通话腿并执行纯 Go 16 kHz 跨编解码器转码（兼容 `AMR-WB` / `AMR-NB` / `PCMU` 混配），支持转接至运营商套餐包含的国际长途号码（如 `+86` 等 E.164 号码）；内置防自环回拨保护（anti-loop，主叫命中目标号码或本机号码时拒绝循环转接）以及可选的双向立体声 WAV 录音（左声道主叫、右声道被叫）。
  - **AI 语音管线**：**ASR**：DeepSeek ASR 优先 + 本地 `whisper-cli` 自动降级；**LLM**：DeepSeek Flash 低延迟对话回复与挂断摘要；**TTS**：本地 HTTP TTS 服务（含短语磁盘预热缓存）+ macOS `say` / `afconvert` 自动降级。
  - 自动生成 16 kHz / 16-bit **双声道 WAV 录音**以及结构化 `.json` / `.md` 通话纪要（含路由模式与转接目标），挂断后通过 iMessage 推送摘要。
- **单二进制内置局域网 Web 控制台**：零外部 CDN 依赖，适配桌面与移动端 Safari，支持实时网关状态与当前通话路由模式展示、收发短信（含验证码一键复制）、呼叫转移策略实时热切换、通话记录与双声道 WAV 在线拖动回放（HTTP `Range`）、以及基于 SSE 的实时日志流。

---

## 架构与安全隐私设计

```
USB PC/SC Reader (eUICC / SIM)
        │  PCSC.framework (zero-APDU presence check + EAP-AKA on card)
        ▼
┌────────────────────────────────────────────────────────────────┐
│                     esim-smsd (userspace)                      │
│  ┌─────────────────────┐    ┌───────────────────────────────┐  │
│  │ ims-go + netstack   │    │ Supervisor & Alert Tracker    │  │
│  │ IKEv2 / IPsec / SIP │◄──►│ Watchdog / Safe-Halt / Dedup  │  │
│  └──────────┬──────────┘    └───────────────┬───────────────┘  │
│             │ SMS / VoWiFi RTP              │ Fault / Recovery │
│             ▼                               ▼                  │
│  ┌─────────────────────┐    ┌───────────────────────────────┐  │
│  │ Voice AI Manager    │    │ Notify Dispatcher             │  │
│  │ ASR / LLM / TTS/WAV │    │ messages.jsonl / imsg / Hook  │  │
│  └──────────┬──────────┘    └───────────────────────────────┘  │
│             │                                                  │
│  ┌──────────▼───────────────────────────────────────────────┐  │
│  │ Embedded HTTP API & LAN Web Console (Auth + SSE + Range) │  │
│  └──────────────────────────────────────────────────────────┘  │
└────────────────────────────────────────────────────────────────┘
```

- **密钥永不出卡**：SIM / eUICC 鉴权密钥（`Ki` / `OPc`）始终停留在智能卡硬件内部，所有 EAP-AKA / MILENAGE 挑战均通过 PC/SC 在卡内完成。
- **最小权限本地存储**：`config.json` 及运行时产物（`data/messages.jsonl`、`data/alert_state.json`、`data/calls/*`、`data/tts_cache/*`）均以 `0600` 权限写入，API 密钥与访问令牌绝不打印至日志或响应体。
- **强制局域网鉴权**：
  - 当 `http_api.listen` 为回环地址（`127.0.0.1` / `localhost` / `[::1]`）时，`http_api.token` 可选。
  - 当 `http_api.listen` 为非回环地址（如 `0.0.0.0:18081` 或 `192.168.x.x:18081`）时，**必须**配置非空 `http_api.token`，否则进程拒绝启动以防无鉴权暴露。
  - Web 控制台登录后下发 `HttpOnly` + `SameSite=Strict` 的 HMAC 派生会话 Cookie（绝不明文存放原始口令）；`/api/login` 内置单 IP 滑动窗口限流（1 分钟内连续失败 10 次触发 `429 Too Many Requests`）。
- **致命故障安全停机（Safe-Halt）**：遇到 SIM PIN 锁（`SW=6982`）、运营商拒绝接入（`AccessRejected` / `BackoffDeactivated`）或配置校验错误时，仅告警一次并安静挂起，绝不触发 `launchd` 重启循环或反复尝试鉴权。

---

## 快速开始

### 1. 环境准备

- **系统**：macOS（Apple Silicon / Intel），Go `1.26+`
- **硬件**：USB PC/SC 智能卡读卡器（如 ACS ACR39U、Alcor Micro 等）+ 已激活并启用 Profile 的可插拔 eUICC / SIM 卡
- **可选组件**：
  - 本地 iMessage 转发：[`imsg`](https://github.com/steipete/imsg)（例如安装于 `/opt/homebrew/bin/imsg`）
  - AI 语音代接：DeepSeek API Key 文件（`0600` 权限）、可选本地 `whisper-cli` + ggml 模型文件、可选本地 HTTP TTS 服务（接受 `POST {"text": "..."}` 返回 24 kHz 16-bit LE Mono PCM）

### 2. 编译二进制

```bash
git clone https://github.com/qingsheng-git/vowifi-esim-gateway.git
cd vowifi-esim-gateway
make build
```

或分步执行（自动拉取锁定版本的上游 `damonto/ims-go` 至 `.deps/ims-go` 并应用 `patches/ims-go/*.patch`）：

```bash
./scripts/prepare-deps.sh
go build -o bin/esim-smsd ./cmd/esim-smsd
```

### 3. 创建本地配置 `config.json`

```bash
cp config.example.json config.json
chmod 600 config.json
```

编辑 `config.json`，至少填写以下关键字段：
- `imei`：原实体卡槽对应的 15 位有效 IMEI（须通过 Luhn 校验）。
- `imsg.to`：接收短信转发与故障告警的 Apple ID 邮箱或手机号（若不需要 iMessage 可设 `imsg.enabled: false`）。
- `http_api.token`：若监听 `0.0.0.0:18081` 等非回环地址，请生成 24 位以上随机强口令（例如 `openssl rand -base64 24`）。

可以先测试本地 `imsg` 通道（不依赖读卡器与网络）：

```bash
./bin/esim-smsd -config config.json -test-imsg
```

### 4. 只读离线预检（`-preflight`，零运营商发包）

1. 若该号码曾在 iPhone 上启用 iMessage，先在 iPhone `设置 -> App -> 信息 -> 发送与接收` 取消勾选该号码。
2. 在手机上开启飞行模式并关闭 Wi-Fi，静置 2~3 分钟让旧 VoWiFi 隧道优雅注销后再取卡并插入读卡器（请确保未同时运行 EasyLPAC / `lpac` 占用读卡器）。
3. 列出系统识别的 PC/SC 读卡器并执行只读预检：

```bash
./bin/esim-smsd -list-readers
./bin/esim-smsd -config config.json -preflight
```

`-preflight` 会校验 IMEI Luhn、检测 ePDG 域名是否被透明代理 / Fake-IP（`198.18.x.x`）劫持、验证读卡器 `T=0` 连续读取稳定性以及卡片 `ICCID/IMSI/GID1/SMSC/PIN` 状态，**绝不向运营商发送任何数据包**。

> [!TIP]
> 若预检提示 ePDG 解析为 `198.18.x.x` Fake-IP，请在代理/路由器的 `fake-ip-filter` 中放行 `+.3gppnetwork.org` 后重跑 `-preflight`。

### 5. 首次单次熔断注册测试（`-one-shot`）

预检通过后，使用 `-one-shot` 进行首次真实注册（禁用自动重连，遇错立即退出）：

```bash
./bin/esim-smsd -config config.json -one-shot
```

注册成功并打印分配号码后，可另开终端测试状态查询与短信发送：

```bash
TOKEN="YOUR_HTTP_API_TOKEN"

# 查询在线状态
curl -sS -H "Authorization: Bearer ${TOKEN}" http://127.0.0.1:18081/status

# 发送测试短信
curl -sS -X POST http://127.0.0.1:18081/sms/send \
  -H "Authorization: Bearer ${TOKEN}" \
  -H 'Content-Type: application/json' \
  -d '{"to":"+15550100199","text":"Hello from VoWiFi eSIM gateway"}'
```

按 `Ctrl+C` 会触发优雅注销（自动发送 `REGISTER Expires: 0` 与 `IKE DELETE`）。

### 6. 安装 macOS `LaunchAgent` 开机自启

确认单次模式稳定后，可配置为用户级 `LaunchAgent`（无需 `sudo`）：

```bash
# 1. 复制模板并替换其中的 /path/to/vowifi-esim-gateway 与 /Users/YOUR_USERNAME
cp launchd/local.esim.smsd.plist.example ~/Library/LaunchAgents/local.esim.smsd.plist
# 使用编辑器修改 ~/Library/LaunchAgents/local.esim.smsd.plist 中的路径后校验格式：
plutil -lint ~/Library/LaunchAgents/local.esim.smsd.plist

# 2. 注册并立即启动
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/local.esim.smsd.plist
```

常用运维命令：

```bash
# 查看运行状态
launchctl print gui/$(id -u)/local.esim.smsd

# 更新配置或二进制后重启
launchctl kickstart -k gui/$(id -u)/local.esim.smsd

# 实时查看日志
tail -f data/esim-smsd.log

# 停止并卸载自启
launchctl bootout gui/$(id -u)/local.esim.smsd
rm -f ~/Library/LaunchAgents/local.esim.smsd.plist
```

---

## Web 控制台与 HTTP API

启动后即可通过浏览器访问：
- **本机访问**：`http://127.0.0.1:18081/`
- **局域网访问**：`http://192.168.x.x:18081/`（将 `192.168.x.x` 替换为宿主机局域网 IP，需配置非空 `http_api.token`）

| 接口 | 鉴权 | 说明 |
| --- | --- | --- |
| `GET /`、`/style.css`、`/app.js` | 否 | 内嵌 Web 控制台静态资源（不含业务数据） |
| `GET /api/auth/check` | 否 | 查询鉴权开关与当前登录态 |
| `POST /api/login` / `POST /api/logout` | 否 | 口令登录（签发 `esim_session` Cookie）与退出登录 |
| `GET /status` | 是 | 查询 IMS 注册状态、号码、读卡器、隧道 IP、语音路由模式（`voice_mode` / `forward_to`）与告警快照 |
| `POST /sms/send` | 是 | 发送短信（JSON `{"to":"+1...","text":"..."}`） |
| `GET /api/messages` | 是 | 查询历史短信（支持 `limit` / `direction=all\|in\|out` / `q` 搜索，倒序） |
| `GET /api/calls` | 是 | 查询来电、呼叫转移与 AI 语音代接记录（倒序） |
| `GET /api/calls/{base}/audio` | 是 | 流式播放/下载双声道 WAV 录音（支持 HTTP `Range`） |
| `GET /api/calls/{base}/md` | 是 | 读取单通电话 Markdown 对话纪要 |
| `GET /api/voice/routing` | 是 | 查询当前通话路由与呼叫转移配置（`mode`、`forward_to`、`forward_ring_timeout` 等） |
| `PUT /api/voice/routing` | 是 | 校验并热更新通话路由配置，立即生效并原子持久化至 `config.json`（保持 `0600` 权限） |
| `GET /api/logs` | 是 | 读取尾部运行日志（支持 `lines` / `level` / `q` 过滤） |
| `GET /api/logs/stream` | 是 | SSE 实时日志流（`text/event-stream`） |

> 当网关处于重连或安全停机状态时，`GET /status` 仍返回 HTTP `200`（附带 `daemon_state` 与 `alert` 详情），而 `POST /sms/send` 会返回 HTTP `503 Service Unavailable`。

示例：通过 API 查询与切换呼叫转移策略：

```bash
TOKEN="YOUR_HTTP_API_TOKEN"

# 查询当前通话路由配置
curl -sS -H "Authorization: Bearer ${TOKEN}" http://127.0.0.1:18081/api/voice/routing

# 切换为「先转人工，16 秒未接转 AI 代接」（支持套餐含国际长途的 +86 / +1 等 E.164 号码）
curl -sS -X PUT http://127.0.0.1:18081/api/voice/routing \
  -H "Authorization: Bearer ${TOKEN}" \
  -H 'Content-Type: application/json' \
  -d '{
    "mode": "forward_then_ai",
    "forward_to": "+15550100199",
    "forward_ring_timeout": "16s",
    "forward_max_duration": "10m",
    "forward_record": true,
    "ring_delay": "5s"
  }'
```

---

## 呼叫转移、AI 语音代接与故障告警配置

### `voice` 配置说明

在 `config.json` 中将 `voice.enabled` 设为 `true` 即可启用语音路由与 AI 代接。关键配置项：

- `mode`：通话路由模式，支持以下 4 种取值（也可通过 Web 控制台或 `PUT /api/voice/routing` 实时热切换）：
  - `forward_then_ai`：先通过 VoWiFi 外呼转接至 `forward_to`（期间保持来电 `180 Ringing`，主叫提前挂断会立刻取消外呼），若在 `forward_ring_timeout` 内无人接听、被拒接或外呼失败，则立即切入 AI 自动代接。
  - `forward`：仅呼叫转移（纯人工转接），接通后进行双腿 RTP 双向桥接，未接通时不切入 AI。
  - `ai`：仅 AI 自动代接（向后兼容旧配置 `auto_answer: true`）。
  - `notify_only`：仅推送来电通知，不接听也不转接。
- `forward_to`：呼叫转移目标号码，必须为标准 E.164 格式（如 `+86...` 或 `+1...`）。内置防自环保护（anti-loop）：若主叫号码与 `forward_to` 或本机 MSISDN 相同，则自动跳过转接以防循环呼叫。
- `forward_ring_timeout`（默认 `16s`）：外呼转接响铃超时时长，建议设为 `12s`–`18s` 以避免被叫运营商语音信箱抢先接听。
- `forward_max_duration`（默认 `10m`）：双腿转接通话的最大持续时长保护。
- `forward_record`（默认 `true`）：是否为转接通话录制 16 kHz 双向立体声 WAV（左声道主叫、右声道被叫）。
- `ring_delay`（默认 `5s`）：`ai` 模式的响铃等待时长；期间主叫挂断会自动取消接听并记录未接来电。
- `allowed_callers`：为空 `[]` 时允许处理所有来电；填入号码列表时仅对白名单来电执行转接或自动接听（支持 E.164 与 10 位后缀匹配）。
- `max_call_duration`（默认 `3m`）与 `silence_hangup`（默认 `25s`）：AI 对话时长与静音保护，超时自动播报结束语并挂断。
- `deepseek_key_file`：存放 DeepSeek API Key 的本地文件路径（建议 `0600` 权限）；若未配置或网络异常，ASR 自动降级至 `whisper_bin` + `whisper_model`。
- `tts_url`：本地 HTTP TTS 接口地址（默认 `http://127.0.0.1:18766/tts`）；若不可用自动降级为 macOS `say`（`tts_fallback_say_voice`）+ `afconvert`。
- 录音与纪要以 `0600` 权限保存在 `record_dir`（默认 `data/calls/`）：`<timestamp>_<callID>.wav`（双声道）、`.json`、`.md` 以及 `calls.jsonl`。

### `alerts` 告警类型一览

| `FaultCode` | 触发条件 | 级别与行为 |
| --- | --- | --- |
| `READER_OFFLINE` | PC/SC 读卡器未连接或被拔出 | 非致命：退避轮询，重插后自动重连并推送恢复通知 |
| `SIM_NOT_DETECTED` | 读卡器在线但无卡 / 接触不良 / 无 Enabled Profile | 非致命：退避轮询，恢复后自动重连并通知 |
| `DNS_OR_FAKEIP_ERROR` | ePDG 解析失败或命中 `198.18.x.x` Fake-IP | 非致命：退避轮询，不向错误地址发包 |
| `NETWORK_OR_TUNNEL_DOWN` | 隧道或 IMS 断线超过 `disconnect_grace`（默认 `2m`） | 非致命：退避重连，恢复后推送通知 |
| `SIM_PIN_LOCKED` | 检测到 SIM PIN 锁（`SW=6982`） | **致命安全停机**：告警一次后停止自动重试，防止锁卡 |
| `CARRIER_AUTH_REJECTED` | 运营商鉴权拒绝或退避停用 | **致命安全停机**：告警一次后停止自动重试，保护线路 |
| `CONFIG_INVALID` | IMEI 校验失败或配置非法 | **致命安全停机**：告警一次后挂起等待修复 |

---

## 架构模块化与上游补丁说明

本仓库保持精简纯项目代码，不提交庞大的上游第三方源码副本：

1. **自研 PC/SC 读卡器封装（`internal/pcsc/`）**：
   - 直接基于 `github.com/ElMostafaIdrassi/goscard` 实现统一引用计数（`acquirePCSC` / `releasePCSC`）的 PC/SC 生命周期管理，对外提供 `ListReaders`、`Open`（实现 `wwan-go/sim.Transmitter`）与零 APDU 硬件在位巡检 `CheckPresence`（`GetStatusChange(0)`），避免看门狗巡检发送多余 APDU 干扰进行中的 SIM/IMS 会话。
   - `github.com/damonto/wwan-go`（MIT）以标准 Go Module 依赖引入，仅复用其 USIM/ISIM APDU 协议解析能力。
2. **可复现的上游 `ims-go` 补丁集（`patches/ims-go/` + `scripts/prepare-deps.sh`）**：
   - 执行 `make setup` 或 `./scripts/prepare-deps.sh` 会自动检出锁定提交（`803a717075dc`）的上游 [`damonto/ims-go`](https://github.com/damonto/ims-go)（GPL-3.0）至本地忽略目录 `.deps/ims-go`，并幂等地应用以下两份最小化补丁：
     - `0001-tmobile-refresh-401-without-security-server.patch`：修复 T-Mobile US (`310-260`) 会话中途重注册 `401` 省略 `Security-Server` 头时的安全上下文复用与续期（`ims/registration/refresh.go`）。
     - `0002-rfc3264-reuse-provisional-sdp-origin.patch`：遵循 RFC 3264 / RFC 6337，确保非可靠 `183 Session Progress` 已携带 SDP Answer 时，`200 OK` 复用一致的 SDP 与 `o=` 原点，同时保证 `100rel` + Session Timer 场景协商干净（`ims/voice/`）。

---

## 开发与测试

```bash
make setup
make test
make vet
```

---

## 开源协议与致谢

- 本项目采用 **[GNU General Public License v3.0 (GPL-3.0)](LICENSE)** 协议开源。
- 衷心感谢以下优秀开源项目：
  - [`damonto/ims-go`](https://github.com/damonto/ims-go)（GPL-3.0）—— 纯 Go 用户态 3GPP VoWiFi / IPsec / IMS 核心协议栈。
  - [`damonto/wwan-go`](https://github.com/damonto/wwan-go)（MIT）—— 跨平台 WWAN / PC/SC 智能卡访问库。

## 合规与免责声明

本项目仅供个人自托管、技术研究与学习交流使用。使用者须仅在合法持有的 SIM / eUICC 卡片及合法设备 IMEI 上运行本软件，并自行遵守所属电信运营商的服务条款（ToS）以及所在国家/地区的通信与隐私法律法规。作者不对因不当使用、违规操作或第三方运营商策略变更导致的任何账号封禁、资费损失或法律责任承担责任。

# RTSP STT — Go 版

核心链路与 Python 版一致：RTSP → ffmpeg 抽 PCM → WebRTC VAD 切句 → SQLite 磁盘队列 → 云 ASR → WebSocket 字幕。

## 与 Python 版的差异

| 项 | Python 版 | Go 版 |
|---|---|---|
| 运行镜像 | 247.5 MiB (amd64) / 214.4 MiB (armv7) | 预估 ~28 MiB / ~25 MiB |
| 常驻内存 | ~100–200 MB RSS | ~25–50 MB RSS |
| VAD | webrtcvad C 扩展 | godeps/go-webrtcvad（wazero 运行 WebRTC wasm，纯 Go） |
| SQLite | SQLAlchemy + sqlite3 | modernc.org/sqlite（纯 Go） |
| 阿里云 ASR | dashscope SDK | 自研轻量 WebSocket 客户端（无 vendor SDK） |
| 前端 | 单文件 HTML + 内联 JS | 现代化卡片布局 + 独立 CSS/JS，go:embed 内嵌 |

## 镜像

推送到 GitHub 后，Actions（`.github/workflows/ghcr-image.yml`）自动构建多架构镜像并推送到 ghcr.io：

- 平台：`linux/amd64`、`linux/arm/v7`（armv7l 设备直接 pull，无需本地构建）
- 触发：push 到 `main` / `go-rewrite`（改 `go/**` 时）、打 `v*` 标签、手动触发
- 镜像名：`ghcr.io/<用户名>/<仓库名>`（小写），tag = 分支名 / 语义版本 / 短 SHA

armv7l 设备使用：

```bash
docker pull ghcr.io/<用户名>/<仓库名>:go-rewrite
```

## 运行

1. 复制 `.env.example` 为 `.env`，填入音频流地址与 ASR 密钥（`.env` 不会提交到 Git）；
2. `docker-compose.yml` 里把 `ghcr.io/OWNER/REPO` 改成实际镜像名；
3. 启动：

```bash
docker compose up -d
# 浏览器打开 http://<设备IP>:8000
```

音频流地址与 ASR 接口地址**不预置**在仓库/镜像中，也可以启动后在网页「设置」里填写，保存即生效。

VAD/断句参数已预置实测调优值（`VAD_MODE=2`、门限 `-27 dBFS`、句首补帧 300ms、句尾保留 600ms、单段最长 20s、合并间隔 2s），开箱即可用；不同音频源可在网页设置里微调。

本地开发（需本机有 ffmpeg）：

```bash
go build -o stt ./cmd/stt
HTTP_PORT=8000 DB_PATH=./data/asr.db SETTINGS_PATH=./data/settings.json ./stt
```

## 环境变量

与 Python 版完全相同（见上一级目录的 README.md）。Go 版额外支持：
- `FFMPEG_PATH`（默认 `ffmpeg`，只能通过环境变量设置，运行时不支持页面/接口修改）
- `AUDIO_DIR`（默认 `/data/audio`）
- `ACCESS_PASSWORD`（页面访问口令，与 `ACCESS_TOKEN` 等效，也可运行时在设置里修改）
- `PUSH_CHAT_ENABLED` / `PUSH_CHAT_ROOM` / `PUSH_CHAT_NICK` / `PUSH_CHAT_BROKER`（转发到 111daohang 聊天室，默认关闭；也可在网页设置里改）

## 转发到 111daohang 聊天室

识别通过噪音过滤并入库的每句文字，可实时转发到导航站 `yychat-chat` 聊天室：

- 协议与聊天室页面完全一致：MQTT over WebSocket（默认 `wss://broker.emqx.io:8084/mqtt`），
  主题 `trae-chat-v1/<safeRoom>`，消息 `{"type":"chat","id":"stt-...","nick":"摄像头","text":"...","t":...}`；
- 房间名按聊天页同一规则转换：非 `[A-Za-z0-9_-]` 字符替换为 `-`，最多 32 字符，空则 `lobby`
  （默认房间「悠悠的聊天室」→ 主题 `trae-chat-v1/------`）；
- 网页「⚙ 设置 → 转发到聊天室」可开关并修改房间名/昵称/服务地址，保存即热生效，配置持久化到 `/data/settings.json`；
- 推送走独立队列 + 后台单协程，连不上 broker 只记 WARN 日志，不会阻塞识别与入库；`/api/health` 返回
  `push_chat_enabled` / `push_chat_connected` / `push_chat_room` / `push_chat_last_error`；
- 聊天室基于公共 MQTT（QoS 0、无 retained、无历史库）：**只有当前在房间里的人能看到推送**，
  不在房间时推送的消息之后进入不会补发。

> ⚠️ **隐私警告**：默认 broker 是公共的 `broker.emqx.io`，没有认证，**任何知道房间名的人（甚至用
> 通配符订阅 `trae-chat-v1/#` 的人）都能收到识别内容**。房间名里的中文会被逐字替换成 `-`，
> 通用房间名（如默认「悠悠的聊天室」→ `trae-chat-v1/------`）很容易和别人撞主题。
> - 不要把家里的对话转发到公共聊天室；如曾开启，建议先在设置里关闭；
> - 长期使用请换成**自建、带认证的 MQTT broker**（填入 `PUSH_CHAT_BROKER`），仅改房间名不够安全。

## 前端快捷入口

- `#settings` — 直接打开设置抽屉
- `#logs` — 直接打开日志面板

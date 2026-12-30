# RTSP STT — 摄像头语音转文字

从 RTSP 流（或 HTTP 音频流）提取音频，经 VAD 静音检测切句后调用语音识别服务，在 Web 页面展示实时字幕和历史记录。

纯 Go 实现（单二进制 + 内嵌前端），专为玩客云等 **armv7l** 低性能设备设计：设备端只做音频抓取与转发，识别在云端完成。提供 `linux/amd64`、`linux/arm/v7` 多架构镜像 `ghcr.io/pelico/stt:latest`。

## 功能

- 接入 go2rtc 等输出的 RTSP / HTTP 音频流，断线按 5→10→20→40→60 秒退避重连
- VAD 静音检测切句，只在有人说话时识别；支持 WebRTC VAD 与纯能量门限（弱设备推荐 `VAD_ENGINE=energy`）
- 多识别引擎可切换：阿里云百炼 / 腾讯云一句话识别 / OpenAI 兼容接口（如自建 SenseVoice）
- **Web 设置页**：音频流地址、引擎密钥、VAD 参数、队列模式在线调整，保存即生效
- **实时播放**：页面可直接收听摄像头声音
- **识别开关 / 时间段**：顶部一键暂停，或只在指定时段识别（时段外断开拉流，跨午夜支持）
- **双模式识别队列**：`durable` 完整优先（落盘 FIFO，重启不丢，入库时间仍是说话时刻）/ `realtime` 低延迟优先（超时丢弃）；页面切换即时生效
- **段合并**：相邻语音段合并成一次识别请求，摊薄单次请求固定开销
- **噪音过滤**：VAD 有效语音占比 + ffmpeg 高通/降噪 + 语气词/幻觉短词丢弃，支持保留被过滤音频回听
- **声纹标注**：配合返回 `speaker` 的 OpenAI 兼容服务（如 SenseVoice），在字幕上标注说话人并支持注册/管理声纹
- **结构化诊断**：每次识别带 `req#`、耗时、超时配置、错误码与排查建议；网页日志面板 + 轮转日志文件 + `/api/health`
- **MQTT 聊天室转发**（默认关闭）：识别通过的句子可实时推送到聊天室，协议见设置页说明
- **访问控制**：可选访问口令（登录 Cookie / `?token=` / `X-Access-Token`）、登录失败锁定、跨站写保护

## 快速开始

### Docker Compose（推荐）

```bash
cp .env.example .env        # 填入音频流地址与 ASR 密钥
docker compose up -d
```

浏览器打开 `http://<设备IP>:8000`，点右上角「⚙ 设置」可随时修改配置。设置保存在容器的 `/data/settings.json`，务必挂载 `/data` 卷。

### Docker Run

```bash
docker run -d --name rtsp-stt \
  -p 8000:8000 \
  -e TZ=Asia/Shanghai \
  -e RTSP_URL=rtsp://192.168.1.100:8554/live \
  -e ASR_ENGINE=aliyun \
  -e DASHSCOPE_API_KEY=sk-你的key \
  -e ACCESS_PASSWORD=change-me \
  -v $(pwd)/data:/data \
  ghcr.io/pelico/stt:latest
```

## 配置

**优先级：Web 设置页 > 环境变量 > 内置默认值**。所有配置项也可在网页设置页修改（个别项除外，见下）。

常用环境变量（完整说明见 [`.env.example`](.env.example)）：

| 变量 | 默认值 | 说明 |
|---|---|---|
| `RTSP_URL` | 空 | 音频流地址，支持 `rtsp://`、`rtsps://`、`http(s)://`；为空时待机 |
| `ASR_ENGINE` | `aliyun` | `aliyun` / `tencent` / `openai` |
| `DASHSCOPE_API_KEY` | 空 | 阿里云百炼 API Key |
| `TENCENT_SECRET_ID` / `TENCENT_SECRET_KEY` | 空 | 腾讯云密钥（需开通一句话识别） |
| `TENCENT_REGION` | `ap-shanghai` | 腾讯云地域 |
| `ASR_MODEL` / `ASR_LANGUAGE` | `paraformer-realtime-v2` / `zh` | 阿里云模型与语言 |
| `OPENAI_BASE_URL` / `OPENAI_API_KEY` / `OPENAI_MODEL` | 空 / 空 / `whisper-1` | OpenAI 兼容接口 |
| `ASR_TIMEOUT` / `ASR_CONNECT_TIMEOUT` | `45` / `10` | 读取 / 连接超时（秒） |
| `ASR_SLOW_MS` | `10000` | 短音频慢请求基线（毫秒），长音频按自学习预测判断 |
| `QUEUE_MODE` | `durable` | `durable` 完整优先 / `realtime` 实时优先 |
| `QUEUE_MAX_ITEMS` / `QUEUE_MAX_MB` | `1000` / `128` | 完整优先队列上限 |
| `QUEUE_MAX_ATTEMPTS` | `5` | 单段最多尝试次数，`0` = 无限 |
| `ASR_MAX_QUEUE_AGE` | `10` | 仅实时模式：最长排队秒数，`0` = 不限 |
| `ASR_MERGE_GAP_SEC` / `ASR_MERGE_MAX_SEC` | `2.0` / `10` | 相邻段合并间隔与单次合并最大时长（秒） |
| `VAD_ENGINE` | `webrtc` | `webrtc` / `energy`（armv7 弱设备可用 `energy`） |
| `VAD_MODE` / `VAD_RMS_DBFS` | `2` / `-27` | VAD 灵敏度 0-3、能量门限（dBFS，-80 ~ -10） |
| `FFMPEG_HIGHPASS` / `FFMPEG_DENOISE` | `100` / `false` | 高通截止频率（Hz）、轻度降噪 |
| `FILTER_NOISE_TEXT` / `FILTER_IGNORE_WORDS` | `true` / 内置列表 | 噪音文本过滤与黑名单 |
| `ACCESS_PASSWORD` | 空 | 访问口令（与 `ACCESS_TOKEN` 等效，空 = 不启用） |
| `SPEAKER_ENABLED` | `true` | 声纹标注（依赖识别服务返回 `speaker`） |
| `PUSH_CHAT_ENABLED` | `false` | 转发识别结果到 MQTT 聊天室（见下方隐私警告） |
| `LOG_FILE_PATH` | `/data/logs/stt.log` | 轮转日志文件路径 |
| `TZ` | `UTC` | 容器时区，建议 `Asia/Shanghai`（影响识别时段与日志时间） |

`FFMPEG_PATH` 只能通过环境变量设置，不支持运行时修改。

## 访问控制

- 未设置口令时任何人都能访问页面、听实时音频和改设置（启动时日志会给出警告）。请设置 `ACCESS_PASSWORD`（或 `ACCESS_TOKEN`，也可在设置页修改）。
- 启用后浏览器跳转登录页，登录成功签发 30 天有效的 HttpOnly 会话 Cookie；口令变更后旧会话立即失效。
- 连续 8 次口令错误锁定 5 分钟，登录页与 `?token=` / `X-Access-Token` 共用同一套计数。
- 浏览器发起的写请求与 WebSocket 会校验 `Origin` 与 `Host` 同源，防止恶意网页借用浏览器操作。
- `/api/health` 无需登录，但返回的音频流地址已隐藏账号密码。
- 这是应用层轻量防护；若暴露到公网，请在前面加 HTTPS 反向代理。

## 聊天室转发（默认关闭）

开启 `PUSH_CHAT_ENABLED` 后，识别通过的每句文字会通过 MQTT over WebSocket 推送到指定聊天室（默认 `wss://broker.emqx.io:8084/mqtt`），协议为 `trae-chat-v1/<房间名>`。房间名中非 `[A-Za-z0-9_-]` 的字符会逐字替换为 `-`，不同中文房间名可能映射到同一个主题。

> ⚠️ **隐私警告**：默认 broker 是公共的、无认证，**任何知道房间名的人（或用通配符订阅的人）都能收到内容**。不要把家庭对话转发到公共聊天室；长期使用请换成自建、带认证的 MQTT broker（修改 `PUSH_CHAT_BROKER`）。

## 日志与排查

- 网页「日志」面板可查看最近日志，支持按级别和关键字过滤，无需 SSH。
- `docker logs <容器>` 同样可见业务日志；完整历史落盘在 `/data/logs/stt.log`。
- `/api/health` 返回队列积压、诊断统计、引擎状态等。
- 识别错误码：`connect_timeout`（握手失败）、`read_timeout`（服务端太慢）、`http_401/403`（鉴权）、`http_5xx`（上游不可用）、`bad_response`（响应被截断或不是 JSON）。

## 自行构建

```bash
# 多架构镜像（与 go/Dockerfile 等价）
docker buildx build --platform linux/amd64,linux/arm/v7 -t stt .

# 本地运行
cd go && go test ./... && go build -o stt ./cmd/stt
```

CI（`.github/workflows/ghcr-image.yml`）在 push 到 `main` 或打 `v*` 标签时自动跑测试并推送镜像。

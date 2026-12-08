"""应用配置，全部通过环境变量注入。"""
from pydantic_settings import BaseSettings, SettingsConfigDict


class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_file=".env", extra="ignore")

    # RTSP 流地址
    rtsp_url: str = "rtsp://127.0.0.1:8554/live"

    # ASR 引擎：aliyun / tencent / openai
    asr_engine: str = "aliyun"

    # 阿里云百炼 API Key
    dashscope_api_key: str = ""

    # 阿里云百炼实时语音识别模型
    asr_model: str = "paraformer-realtime-v2"

    # 识别语言：zh / en / auto（各引擎支持程度不同）
    asr_language: str = "zh"

    # 腾讯云一句话识别
    tencent_secret_id: str = ""
    tencent_secret_key: str = ""
    tencent_region: str = "ap-shanghai"

    # OpenAI 兼容语音识别接口（可指向中转服务）
    openai_base_url: str = "https://api.openai.com/v1"
    openai_api_key: str = ""
    openai_model: str = "whisper-1"

    # OpenAI 兼容接口读取超时（秒）：服务端算得慢时的等待上限
    asr_timeout: int = 45

    # 连接阶段超时（秒）：与读取超时分开，异常就能区分「连不上」和「算得慢」
    asr_connect_timeout: int = 10

    # 超过该毫秒数视为慢请求，额外打一条 WARNING（含耗时与排查方向）。
    # 仅作为短音频的固定基线；长音频按下方动态预测模型判断
    asr_slow_ms: int = 10000

    # 慢请求动态预测：预计耗时 = 音频时长 × 实时率系数 + 固定开销（秒）。
    # 实时率 1.5 对应 SenseVoice 小机推理（1~1.5 倍实时）；固定开销含
    # CF 两跳 + WAV 上传 + 服务端排队。每次成功请求会用实测耗时自学习
    # 修正实时率（EMA），服务端变快/变慢自动跟随
    asr_slow_rt_factor: float = 1.5
    asr_slow_overhead_sec: float = 3.0
    # 容差倍数：实际耗时超过 预测值 × 该倍数 才判定为慢
    asr_slow_margin: float = 1.3

    # 运行日志落盘：排查超时往往是事后，页面内存缓冲重启即清空
    log_file_enabled: bool = True
    log_file_path: str = "/data/logs/stt.log"
    log_file_max_mb: int = 5
    log_file_backups: int = 3

    # 识别队列模式（默认「完整优先」）：
    #   durable  片段落盘到 /data/pending.db，按采集顺序 FIFO 慢慢补识别，
    #            容器重启不丢；只有超过条数/容量上限或单条反复失败才丢。
    #            ASR 慢时表现为「延迟入库」，结果时间戳仍是说话时刻。
    #   realtime 纯内存队列，排队超过 asr_max_queue_age 秒即丢，保证低延迟。
    queue_mode: str = "durable"

    # 完整优先模式的磁盘队列上限（条数 / MB），超出丢最旧并打日志。
    # Web 设置页可热更新，无需重启；上限只防写满磁盘，不代表推荐长期积压
    queue_max_items: int = 2000
    queue_max_mb: int = 256

    # 单条片段最多尝试识别几次（防止坏音频把 FIFO 永久卡死）；0 = 无限重试
    queue_max_attempts: int = 5

    # 消费端相邻段合并：采集间隔小于该秒数的相邻语音段合并成一次识别请求，
    # 摊薄每请求约 2 秒的固定开销（CF 两跳 + WAV 封装 + 服务端排队），
    # 吞吐约翻 2~3 倍，连续对话滞后明显下降；上下文变长断句也更准。0 = 关闭
    # 默认 2s：VAD 600ms 静音就切段，自然停顿多落在 0.6~1.5s，1s 阈值会漏一半
    asr_merge_gap_sec: float = 2.0

    # 合并块的最大音频时长（秒）：防止单个请求过大拖慢单次推理
    asr_merge_max_sec: int = 30

    # 实时优先模式下，语音段在内存队列里允许等待的最长秒数；0 = 不限制。
    # 仅在 queue_mode=realtime 时生效。Web 设置页可热更新。
    asr_max_queue_age: int = 10

    # 采样率（固定 16kHz，ASR 要求）
    sample_rate: int = 16000

    # VAD 模式 0-3，越大越激进（越容易判定为静音）
    vad_mode: int = 3

    # VAD 帧长（毫秒），webrtcvad 只支持 10/20/30
    vad_frame_ms: int = 30

    # 连续静音多少帧后认为一句话结束（默认 20 帧=600ms，避免把一句话切碎）
    vad_silence_frames: int = 20

    # 连续语音多少帧后才认为是有效语音（默认 10 帧=300ms，过滤短促噪声）
    vad_min_speech_frames: int = 10

    # 一段语音里"真语音帧"的最低占比：噪声往往只有零星几帧被 VAD 判为语音
    vad_min_speech_ratio: float = 0.5

    # 切段时向前补的音频（毫秒）：VAD 判定滞后 1~2 帧，不补会吞掉字头
    vad_preroll_ms: int = 200

    # 切段时尾部保留的静音（毫秒）：整段 600ms 静音尾送进模型是幻觉高发区
    vad_tail_pad_ms: int = 150

    # 能量门限（dBFS）：低于该音量的帧不判定为语音，-80 ~ -10
    vad_rms_dbfs: int = -45

    # ffmpeg 高通滤波截止频率（Hz），滤掉风声/风扇等低频噪声；0 表示关闭
    ffmpeg_highpass: int = 100

    # ffmpeg 轻度降噪（afftdn 自适应）：对稳态人声/风扇底噪/轻微电流声有帮助，
    # 对强 BGM 广告作用有限。老版本 ffmpeg 无此滤镜时自动降级关闭
    ffmpeg_denoise: bool = True

    # 识别结果噪音过滤：语气词、单字、幻觉短词直接丢弃
    filter_noise_text: bool = True
    filter_ignore_words: str = (
        "嗯,啊,哦,呃,唉,哎,呵,哈,嘿,唔,噢,喂,呀,呐,呗,嘛,额,"
        "嗯嗯,啊啊,呵呵,哈哈,呵呵呵,不不不,四,三,二,一,"
        "here,shoes,foot,eye,i love you,thank you,thanks,bye,okay"
    )

    # 识别总开关
    asr_enabled: bool = True

    # 只在指定时段识别（按容器本地时间）
    asr_schedule_enabled: bool = False
    asr_start_time: str = "08:00"
    asr_end_time: str = "22:00"

    # HTTP 服务端口
    http_port: int = 8000

    # 数据库路径（容器内）
    db_path: str = "/data/asr.db"

    # Web 设置持久化路径（优先级高于环境变量）
    settings_path: str = "/data/settings.json"

    # 是否保存音频片段
    save_audio: bool = False
    audio_dir: str = "/data/audio"

    # 是否把"被过滤掉"的音频片段存成 WAV，便于回听判断是否误杀（调试用）
    save_rejected_audio: bool = False
    rejected_audio_max: int = 50

    # 声纹标注：自动保存识别成功的语音段，供日后标注建档。
    # 默认开启（越早攒样本越值钱）；关闭后新段落无法标注声纹。
    speaker_enabled: bool = True
    save_segment_audio: bool = True
    segment_audio_max: int = 200

    # 可选访问口令（空=不启用）。启用后 /api/* 与 /ws 需带该口令
    access_token: str = ""

    # ffmpeg 可执行文件名
    ffmpeg_path: str = "ffmpeg"

    # 拉流超时（秒）：同时用作 -rw_timeout 和"无音频数据"看门狗
    ffmpeg_timeout: int = 20

    # 日志级别
    log_level: str = "INFO"


settings = Settings()

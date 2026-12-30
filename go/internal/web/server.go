package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/pelico/stt-go/internal/asr"
	"github.com/pelico/stt-go/internal/config"
	"github.com/pelico/stt-go/internal/diag"
	"github.com/pelico/stt-go/internal/filter"
	"github.com/pelico/stt-go/internal/push"
	"github.com/pelico/stt-go/internal/store"
	"github.com/pelico/stt-go/internal/stream"
)

//go:embed static/*
var staticFS embed.FS

// ConfigView adapts RuntimeConfig to the interfaces used by stream/asr packages.
type ConfigView struct {
	*config.RuntimeConfig
	Metrics *diag.ASRMetrics
}

func (c *ConfigView) SetQueueContext(s string) { c.Metrics.SetQueueContext(s) }

// Server orchestrates all components and serves HTTP/WebSocket.
type Server struct {
	settings *config.Settings
	cfg      *ConfigView
	history  *store.HistoryDB
	pending  *store.PendingStore
	rtspHist *store.RTSPHistory
	logs     *diag.LogBuffer
	metrics  *diag.ASRMetrics
	dumps    *filter.AudioDump
	segments *filter.SegmentDump
	auth     *AuthGuard
	streamer *stream.Streamer
	chatPush *push.ChatPusher

	mu              sync.RWMutex
	clients         map[*WSClient]bool
	asrFailures     int
	asrBlockedUntil time.Time
	engine          asr.Engine
	engineSig       string
	engineMu        sync.Mutex

	lastSlowRT   float64
	lastRTUpdate time.Time
	spkPrefix    string // GCP 声纹路由命中的前缀（"" 或 "/v1"），首次命中后缓存
	spkPrefixMu  sync.Mutex
	ctx          context.Context
	cancel       context.CancelFunc
}

func New(s *config.Settings) (*Server, error) {
	cfg := config.NewRuntimeConfig(s)
	logs := diag.NewLogBuffer(1000, s.LogFilePath, s.LogFileMaxMB, s.LogFileBackups)
	metrics := diag.NewASRMetrics(50)

	history, err := store.OpenHistory(s.DBPath)
	if err != nil {
		return nil, fmt.Errorf("open history db: %w", err)
	}
	pendingDB := strings.TrimSuffix(s.DBPath, ".db") + "-pending.db"
	pending, err := store.OpenPending(pendingDB)
	if err != nil {
		return nil, fmt.Errorf("open pending db: %w", err)
	}
	rtspHist := store.NewRTSPHistory(filepath.Join(filepath.Dir(s.DBPath), "rtsp_history.json"))

	srv := &Server{
		settings:   s,
		cfg:        &ConfigView{RuntimeConfig: cfg, Metrics: metrics},
		history:    history,
		pending:    pending,
		rtspHist:   rtspHist,
		logs:       logs,
		metrics:    metrics,
		dumps:      filter.NewAudioDump(s.AudioDir+"/rejected", s.RejectedAudioMax),
		segments:   filter.NewSegmentDump(s.AudioDir+"/segments", s.SegmentAudioMax),
		auth:       NewAuthGuard(s.AccessToken),
		clients:    make(map[*WSClient]bool),
		lastSlowRT: s.ASRSlowRTFactor,
	}
	srv.ctx, srv.cancel = context.WithCancel(context.Background())
	srv.chatPush = push.NewChatPusher(cfg, srv.log)
	return srv, nil
}

func (s *Server) log(level, format string, args ...any) {
	s.logs.Add(level, format, args...)
}

func (s *Server) Start() {
	if s.cfg.Str("access_password") == "" {
		s.log("WARN", "未设置访问口令：能访问本服务的人都可以听实时音频、改设置；建议在设置里设置访问口令")
	}
	s.chatPush.Start()
	s.rtspHist.Add(s.cfg.Str("rtsp_url"))
	s.cfg.Subscribe(func(changed []string) {
		for _, k := range changed {
			if k == "rtsp_url" {
				s.log("INFO", "RTSP 地址已变更，重启拉流")
				if s.streamer != nil {
					s.streamer.Restart()
				}
			}
			if k == "queue_mode" {
				s.log("INFO", "识别队列模式已变更，消费循环将自动切换")
			}
			switch k {
			case "push_chat_enabled":
				if s.cfg.Bool("push_chat_enabled") {
					s.log("INFO", "聊天室转发已开启，识别结果将推送到房间「%s」", s.cfg.Str("push_chat_room"))
				} else {
					s.chatPush.Reset()
					s.log("INFO", "聊天室转发已关闭")
				}
			case "push_chat_broker":
				s.chatPush.Reset()
				s.log("INFO", "聊天室转发地址已变更，下一条结果将重新连接")
			case "push_chat_room":
				s.log("INFO", "聊天室转发房间已改为「%s」", s.cfg.Str("push_chat_room"))
			}
			if k == "access_password" {
				s.auth.SetPassword(s.cfg.Str("access_password"))
				if s.cfg.Str("access_password") != "" {
					s.log("INFO", "访问口令已更新，全部会话需重新登录")
				} else {
					s.log("INFO", "访问口令已清除，无需登录即可访问")
				}
			}
		}
	})
	s.streamer = stream.New(stream.Callbacks{
		OnSpeechSegment:   s.onSpeechSegment,
		OnVADState:        func(st stream.State) { s.broadcast(st) },
		OnAudioFrame:      func(frame []byte) { s.broadcastAudio(frame) },
		ShouldStream:      func() bool { return s.cfg.Bool("stream_enabled") && s.cfg.InSchedule() },
		OnStreamState:     func(paused bool) { s.broadcast(map[string]any{"type": "stream", "paused": paused}) },
		OnRejectedSegment: func(pcm []byte, reason string) { s.dumpRejected(pcm, "vad-"+reason) },
		Log:               s.log,
		Config:            s.cfg,
		Queue:             s.pending,
	})
	go s.streamer.Start(s.ctx)
	s.log("INFO", "音频拉流已启动，RTSP: %s，引擎: %s", s.cfg.Str("rtsp_url"), s.cfg.Str("asr_engine"))
}

func (s *Server) Close() {
	s.cancel()
	if s.chatPush != nil {
		s.chatPush.Close()
	}
	if s.streamer != nil {
		s.streamer.Stop()
	}
	s.logs.Close()
	_ = s.history.Close()
	_ = s.pending.Close()
}

func (s *Server) broadcast(msg any) {
	s.mu.RLock()
	clients := make([]*WSClient, 0, len(s.clients))
	for c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.RUnlock()
	for _, c := range clients {
		c.Offer(msg)
	}
}

func (s *Server) broadcastAudio(frame []byte) {
	s.mu.RLock()
	clients := make([]*WSClient, 0, len(s.clients))
	for c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.RUnlock()
	for _, c := range clients {
		if c.IsListening() {
			c.Offer(append([]byte{}, frame...))
		}
	}
}

func (s *Server) dumpRejected(pcm []byte, reason string) {
	if !s.cfg.Bool("save_rejected_audio") {
		return
	}
	if name := s.dumps.Dump(pcm, reason); name != "" {
		s.log("INFO", "已留存被过滤音频: %s（%s）", name, reason)
	}
}

// getEngine returns a cached engine, rebuilt when its signature changes.
func (s *Server) getEngine() asr.Engine {
	s.engineMu.Lock()
	defer s.engineMu.Unlock()
	sig := strings.Join([]string{
		s.cfg.Str("asr_engine"), s.cfg.Str("dashscope_api_key"), s.cfg.Str("asr_model"),
		s.cfg.Str("asr_language"), s.cfg.Str("tencent_secret_id"), s.cfg.Str("tencent_secret_key"),
		s.cfg.Str("tencent_region"), s.cfg.Str("openai_base_url"), s.cfg.Str("openai_api_key"),
		s.cfg.Str("openai_model"),
	}, "|")
	if s.engine != nil && s.engineSig == sig {
		return s.engine
	}
	t := asr.Timeouts{ConnectSec: s.settings.ASRConnectTimeout, ReadSec: s.settings.ASRTimeout}
	e, err := asr.NewEngine(s.cfg, t)
	if err != nil {
		s.log("ERROR", "创建 ASR 引擎失败: %v", err)
		return nil
	}
	s.engine, s.engineSig = e, sig
	return e
}

func (s *Server) onSpeechSegment(pcm []byte, wallISO string) stream.SegmentOutcome {
	started := time.Now()
	cfg := s.cfg
	durationSec := len(pcm) / 32000
	backlog := 0
	if s.streamer != nil {
		backlog = s.streamer.Backlog()
	}
	if !cfg.Bool("asr_enabled") {
		return stream.SegmentDone
	}
	s.mu.RLock()
	blocked := time.Now().Before(s.asrBlockedUntil)
	s.mu.RUnlock()
	if blocked {
		// 熔断期间并没有真正请求识别，返回 Defer 让队列保持这段音频且不计失败次数
		s.log("DEBUG", "识别服务熔断中，本段暂缓识别")
		return stream.SegmentDefer
	}

	engine := s.getEngine()
	if engine == nil {
		return stream.SegmentDefer
	}
	pred, _ := engine.(asr.SlowPredictor)
	reqID := s.metrics.NextID()
	audioSec := float64(len(pcm)) / 32000
	var predicted float64
	if pred != nil {
		predicted = pred.Predict(audioSec)
		s.log("INFO", "[ASR] req#%d ASR请求 | 音频 %.1fs/%dKB | 预测 %.1fs(rt=%.2f, 开销=%.1fs)",
			reqID, audioSec, len(pcm)/1024, predicted, pred.LearnedRT(), pred.LearnedOverhead())
	}
	text, err := engine.Recognize(pcm)
	latency := time.Since(started).Seconds()
	// 声纹：GCP 在转写响应里顺带返回 speaker（零额外请求/出站流量）。
	var speaker, speakerScore string
	if sa, ok := engine.(asr.SpeakerAware); ok {
		speaker, speakerScore = sa.LastSpeaker()
	}
	if err != nil {
		s.mu.Lock()
		s.asrFailures++
		fails := s.asrFailures
		s.mu.Unlock()
		code, detail, hint := diag.DescribeException(err, 0)
		s.metrics.Record(false, latency, false)
		s.log("ERROR", "[ASR] req#%d ✗ %s after %.2fs audio=%.1fs/%dKB | %s | 建议: %s",
			reqID, code, latency, float64(len(pcm))/32000, len(pcm)/1024, detail, hint)
		if fails >= 3 {
			backoffSec := min(60, 5*(1<<min(fails-3, 4)))
			s.mu.Lock()
			s.asrBlockedUntil = time.Now().Add(time.Duration(backoffSec) * time.Second)
			s.mu.Unlock()
			s.log("WARN", "识别服务连续失败，熔断 %d 秒后探活", backoffSec)
			s.broadcast(map[string]any{"type": "asr_state", "blocked": true, "retry_in": backoffSec})
		}
		return stream.SegmentRetry
	}

	s.mu.Lock()
	if s.asrFailures > 0 {
		s.asrFailures = 0
		s.asrBlockedUntil = time.Time{}
		s.mu.Unlock()
		s.log("INFO", "识别服务已恢复")
		s.broadcast(map[string]any{"type": "asr_state", "blocked": false})
	} else {
		s.mu.Unlock()
	}

	slow := s.isSlow(latency, audioSec)
	if pred != nil {
		slow = latency > pred.SlowThreshold(audioSec)
		pred.Observe(latency, audioSec)
	}
	s.metrics.Record(true, latency, slow)
	if slow && pred != nil {
		s.log("WARN", "[ASR] req#%d 慢请求 %.2fs > 预测 %.1fs×%.1f (音频 %.1fs, 实时率 %.2f)：识别服务端处理过慢",
			reqID, latency, predicted, s.settings.ASRSlowMargin, audioSec, pred.LearnedRT())
	} else if slow {
		s.log("WARN", "[ASR] req#%d 慢请求 %.2fs（预测见诊断）", reqID, latency)
	}
	slowMark := "✓"
	if slow {
		slowMark = "⚠"
	}
	// 声纹识别结果：GCP 返回 unknown 或未启用时显示 -，便于排查「为什么一直没名字」。
	spkLabel := "-"
	if speaker != "" {
		spkLabel = speaker + "(" + speakerScore + ")"
	}
	s.log("INFO", "[ASR] req#%d ASR结果 %s %.2fs/预测%.1fs | 说话人=%s | %d字: %s",
		reqID, slowMark, latency, predicted, spkLabel, len([]rune(text)), truncate(text, 80))

	if text == "" {
		return stream.SegmentDone
	}
	if cfg.Bool("filter_noise_text") {
		if reason := filter.NoiseReason(text, cfg.Str("filter_ignore_words")); reason != "" {
			s.log("INFO", "丢弃噪音识别结果 (%s): %s", reason, text)
			s.dumpRejected(pcm, "text-"+reason)
			return stream.SegmentDone
		}
	}

	capturedAt := time.Now().UTC()
	if wallISO != "" {
		if t, err := time.Parse("2006-01-02T15:04:05", wallISO); err == nil {
			capturedAt = t
		}
	}
	// 段音频落盘：标注时要用它向 GCP 注册声纹；短段不存（样本太差）。
	audioPath := ""
	if cfg.Bool("speaker_enabled") && cfg.Bool("save_segment_audio") && durationSec >= 2 {
		audioPath = s.segments.Save(pcm)
	}
	rec, err := s.history.Save(text, durationSec, cfg.Str("asr_engine"), capturedAt, speaker, speakerScore, audioPath)
	if err != nil {
		// 入库失败不能算处理成功，否则队列会把这段音频删掉（与「完整优先」不符）
		s.log("ERROR", "保存数据库失败，本段稍后重试: %v", err)
		return stream.SegmentRetry
	}
	timestamp, id := rec.Timestamp, rec.ID
	_ = backlog
	s.broadcast(map[string]any{
		"type": "transcript", "text": text, "timestamp": timestamp,
		"duration_sec": durationSec, "id": id,
		"speaker": speaker, "speaker_score": speakerScore,
	})
	// 转发到 MQTT 聊天室（异步队列，不影响识别主链路；未开启时为空操作）。
	// 聊天室页面只渲染纯文本气泡，不支持结构化声纹字段，所以把说话人并入正文。
	if s.chatPush != nil {
		s.chatPush.Push(chatLine(speaker, speakerScore, text))
	}
	return stream.SegmentDone
}

// chatLine 把说话人标签并入聊天室正文，格式如【月月 66%：今天转过去的，你可以把。】。
// 未识别出说话人时原样返回文本。
func chatLine(speaker, score, text string) string {
	name := strings.TrimSpace(speaker)
	if name == "" {
		return text
	}
	if name == "__skip__" {
		name = "混说"
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(score), 64); err == nil && v > 0 {
		return fmt.Sprintf("【%s %d%%：%s】", name, int(math.Round(v*100)), text)
	}
	return fmt.Sprintf("【%s：%s】", name, text)
}

func (s *Server) isSlow(latency, audioSec float64) bool {
	if latency*1000 <= float64(s.settings.ASRSlowMS) {
		return false
	}
	s.mu.Lock()
	rt := s.lastSlowRT
	s.mu.Unlock()
	predicted := audioSec*rt + s.settings.ASRSlowOverheadSec
	return predicted > 0 && latency > predicted*s.settings.ASRSlowMargin
}

func truncate(s string, n int) string {
	r := []rune(strings.ReplaceAll(s, "\n", " "))
	if len(r) > n {
		return string(r[:n])
	}
	return string(r)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	assets, _ := fs.Sub(staticFS, "static")
	fileServer := http.FileServer(http.FS(assets))

	mux.HandleFunc("/api/login", s.handleLogin)
	mux.HandleFunc("/api/logout", s.handleLogout)
	mux.HandleFunc("/api/transcripts", s.handleTranscripts)
	mux.HandleFunc("/api/transcripts/", s.handleTranscriptSpeaker) // /api/transcripts/{id}/speaker
	mux.HandleFunc("/api/speakers", s.handleSpeakers)
	mux.HandleFunc("/api/settings", s.handleSettings)
	mux.HandleFunc("/api/rtsp-history", s.handleRTSPHistory)
	mux.HandleFunc("/api/logs", s.handleLogs)
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/ws", s.handleWS)
	mux.HandleFunc("/login", s.handleLoginPage)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			fileServer.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		b, _ := staticFS.ReadFile("static/index.html")
		_, _ = w.Write(b)
	})
	return s.authMiddleware(mux)
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		// 跨站请求防护：浏览器发起的写操作必须同源（Origin 为空表示非浏览器客户端，如 curl）
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !originAllowed(r) {
			writeJSON(w, 403, map[string]any{"detail": "cross-origin request blocked"})
			return
		}
		if !s.auth.Enabled() || path == "/login" || path == "/api/login" || path == "/api/logout" || path == "/api/health" || path == "/favicon.ico" {
			next.ServeHTTP(w, r)
			return
		}
		if s.auth.authorized(r) {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(path, "/api/") {
			writeJSON(w, 401, map[string]any{"detail": "unauthorized"})
			return
		}
		http.Redirect(w, r, "/login?next="+urlQueryEscape(path), http.StatusTemporaryRedirect)
	})
}

// originAllowed 校验浏览器发起的跨站请求：Origin 为空（非浏览器客户端）放行，
// 否则要求 Origin 的 host 与请求 Host 一致。防恶意网页借用户浏览器连 WS / 调写接口。
func originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

var upgrader = websocket.Upgrader{
	ReadBufferSize: 4096, WriteBufferSize: 4096,
	CheckOrigin: func(r *http.Request) bool { return originAllowed(r) },
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if !s.auth.WSAuthorized(r) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	client := NewWSClient(conn)
	s.mu.Lock()
	s.clients[client] = true
	count := len(s.clients)
	s.mu.Unlock()
	s.log("INFO", "WebSocket 客户端连接，当前 %d 个", count)
	if s.streamer != nil && s.streamer.Paused() {
		client.Offer(map[string]any{"type": "stream", "paused": true})
	}
	defer func() {
		s.mu.Lock()
		delete(s.clients, client)
		n := len(s.clients)
		s.mu.Unlock()
		client.Close()
		s.log("INFO", "WebSocket 客户端断开，剩余 %d 个", n)
	}()
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var msg struct {
			Type string `json:"type"`
			On   bool   `json:"on"`
		}
		if json.Unmarshal(data, &msg) == nil && msg.Type == "listen" {
			client.SetListening(msg.On)
		}
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]any{"detail": "method not allowed"})
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	ok, locked, retry := s.auth.CheckLogin(body.Password)
	if locked {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeJSON(w, 429, map[string]any{"detail": "尝试次数过多，请稍后再试"})
		return
	}
	if !ok {
		writeJSON(w, 401, map[string]any{"detail": "口令错误"})
		return
	}
	s.auth.setSessionCookie(w, r)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	b, _ := staticFS.ReadFile("static/login.html")
	_, _ = w.Write(b)
}

func (s *Server) handleTranscripts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodDelete:
		if err := s.history.Clear(); err != nil {
			writeJSON(w, 500, map[string]any{"detail": err.Error()})
			return
		}
		s.log("INFO", "已清空识别历史")
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	case http.MethodGet:
		// handled below
	default:
		writeJSON(w, 405, map[string]any{"detail": "method not allowed"})
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	items, total, err := s.history.List(limit, offset, q.Get("keyword"))
	if err != nil {
		writeJSON(w, 500, map[string]any{"detail": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "total": total})
}

// speakerEndpoint 返回声纹端点候选 URL 列表。
// GCP 部署的声纹路由带 /v1 前缀（/v1/speaker/enroll），而转写路由不带；
// base_url 的配置因部署而异，所以 404 时自动换前缀重试，并把命中的前缀缓存下来。
func (s *Server) speakerEndpoint(path string) []string {
	base := strings.TrimRight(s.cfg.Str("openai_base_url"), "/")
	if base == "" {
		return nil
	}
	if strings.HasSuffix(base, "/v1") {
		// base 已含 /v1，两种拼法等价，无需缓存
		return []string{base + path}
	}
	s.spkPrefixMu.Lock()
	pref := s.spkPrefix
	s.spkPrefixMu.Unlock()
	if pref == "/v1" {
		return []string{base + "/v1" + path, base + path}
	}
	return []string{base + path, base + "/v1" + path}
}

// rememberSpeakerPrefix 记录命中的声纹路由前缀（"" 或 "/v1"）。
func (s *Server) rememberSpeakerPrefix(prefix string) {
	s.spkPrefixMu.Lock()
	s.spkPrefix = prefix
	s.spkPrefixMu.Unlock()
}

// handleTranscriptSpeaker 给一条字幕标注说话人。
// POST /api/transcripts/{id}/speaker  body: {"name":"爸爸" | "__skip__" | ""}
// 注册成功/混说/清除后写回数据库并广播，前端实时栏同步。注册失败不影响识别流水线。
func (s *Server) handleTranscriptSpeaker(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]any{"detail": "method not allowed"})
		return
	}
	if !s.cfg.Bool("speaker_enabled") {
		writeJSON(w, 400, map[string]any{"detail": "声纹功能未启用"})
		return
	}
	// /api/transcripts/{id}/speaker
	rest := strings.TrimPrefix(r.URL.Path, "/api/transcripts/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[1] != "speaker" {
		writeJSON(w, 404, map[string]any{"detail": "not found"})
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		writeJSON(w, 400, map[string]any{"detail": "invalid id"})
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, 400, map[string]any{"detail": "invalid JSON"})
		return
	}
	name := strings.TrimSpace(body.Name)
	runes := []rune(name)
	if len(runes) > 64 {
		name = string(runes[:64])
	}
	rec, err := s.history.Get(id)
	if err != nil {
		writeJSON(w, 404, map[string]any{"detail": "记录不存在"})
		return
	}
	score := ""
	if name != "" && name != store.SpeakerSkip {
		path := s.segments.Path(rec.AudioPath)
		if path == "" {
			writeJSON(w, 410, map[string]any{"detail": "该记录没有可用音频，无法注册声纹"})
			return
		}
		if _, err := os.Stat(path); err != nil {
			writeJSON(w, 410, map[string]any{"detail": "该记录的音频已过期，无法注册声纹"})
			return
		}
		score, err = s.enrollSpeaker(name, path)
		if err != nil {
			s.log("ERROR", "声纹注册失败: %v", err)
			writeJSON(w, 502, map[string]any{"detail": "声纹服务不可用: " + err.Error()})
			return
		}
	}
	updated, err := s.history.SetSpeaker(id, name, score)
	if err != nil {
		writeJSON(w, 500, map[string]any{"detail": err.Error()})
		return
	}
	s.broadcast(map[string]any{
		"type": "speaker", "id": id,
		"speaker": updated.Speaker, "speaker_score": updated.SpeakerScore,
	})
	writeJSON(w, 200, map[string]any{"ok": true, "speaker": updated.Speaker, "speaker_score": updated.SpeakerScore})
}

// sharedHTTP 供声纹注册/名单等低频外呼复用连接，避免每次调用都新建 TLS 连接池。
var sharedHTTP = &http.Client{}

// enrollSpeaker 把本地段 WAV 发给 GCP /v1/speaker/enroll，带与转写相同的 Bearer key。
// 路由前缀不确定（/v1 或不带），404 时自动换一个候选并缓存命中项。
func (s *Server) enrollSpeaker(name, path string) (string, error) {
	candidates := s.speakerEndpoint("/speaker/enroll")
	if len(candidates) == 0 {
		return "", fmt.Errorf("未配置 ASR 服务地址，无法使用声纹标注")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	wav, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	var lastErr error
	for _, url := range candidates {
		// 跨境链路偶发抖动：响应截断/连接中断时 GCP 侧日志仍是 200，但客户端拿到半截 JSON。
		// 注册接口可重复调用（重复样本无害），同一端点最多重试 3 次。
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
			}
			var body bytes.Buffer
			mp := multipart.NewWriter(&body)
			_ = mp.WriteField("name", name)
			part, err := mp.CreateFormFile("file", "audio.wav")
			if err != nil {
				return "", err
			}
			if _, err := part.Write(wav); err != nil {
				return "", err
			}
			_ = mp.Close()
			req, err := http.NewRequest(http.MethodPost, url, &body)
			if err != nil {
				return "", err
			}
			req.Header.Set("Authorization", "Bearer "+s.cfg.Str("openai_api_key"))
			req.Header.Set("Content-Type", mp.FormDataContentType())
			ctx, cancel := context.WithTimeout(req.Context(), 25*time.Second)
			resp, err := sharedHTTP.Do(req.WithContext(ctx))
			if err != nil {
				cancel()
				lastErr = fmt.Errorf("请求失败(第%d次): %w", attempt+1, err)
				continue
			}
			// cancel 必须等响应体读完再调用：Do() 返回时 body 还在传输，
			// 提前取消会让读取报 context canceled，表现为响应被截断（bad_response）。
			data, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			cancel()
			if rerr != nil {
				lastErr = fmt.Errorf("响应传输中断(第%d次,已读%d字节): %w", attempt+1, len(data), rerr)
				continue
			}
			if resp.StatusCode == 404 {
				lastErr = fmt.Errorf("http_404: %s", string(data))
				break // 路由前缀不对，换下一个候选
			}
			if resp.StatusCode != 200 {
				if resp.StatusCode >= 500 {
					lastErr = fmt.Errorf("http_%d(第%d次): %s", resp.StatusCode, attempt+1, string(data))
					continue // GCP 重启/过载等临时故障，可重试
				}
				return "", fmt.Errorf("http_%d: %s", resp.StatusCode, string(data)) // 4xx 是确定性错误，不重试
			}
			var parsed struct {
				Score any `json:"score"`
			}
			if err := json.Unmarshal(data, &parsed); err != nil {
				lastErr = fmt.Errorf("响应不完整(第%d次,长度%d): %w", attempt+1, len(data), err)
				continue
			}
			if strings.HasSuffix(url, "/v1/speaker/enroll") {
				s.rememberSpeakerPrefix("/v1")
			}
			switch v := parsed.Score.(type) {
			case string:
				return strings.TrimSpace(v), nil
			case float64:
				return strconv.FormatFloat(v, 'f', -1, 64), nil
			}
			return "", nil
		}
	}
	return "", lastErr
}

// handleSpeakers GET /api/speakers —— 查询 GCP 声纹库名单；失败静默降级为空。
func (s *Server) handleSpeakers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]any{"detail": "method not allowed"})
		return
	}
	if !s.cfg.Bool("speaker_enabled") {
		writeJSON(w, 200, map[string]any{"names": []string{}})
		return
	}
	candidates := s.speakerEndpoint("/speaker/list")
	if len(candidates) == 0 {
		writeJSON(w, 200, map[string]any{"names": []string{}})
		return
	}
	var names []string
	ok := false
	for _, url := range candidates {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "Bearer "+s.cfg.Str("openai_api_key"))
		ctx, cancel := context.WithTimeout(req.Context(), 15*time.Second)
		resp, err := sharedHTTP.Do(req.WithContext(ctx))
		if err != nil {
			cancel()
			s.log("WARN", "读取声纹名单失败: %v", err)
			continue
		}
		var parsed struct {
			Names []string `json:"names"`
		}
		err = json.NewDecoder(resp.Body).Decode(&parsed)
		resp.Body.Close()
		cancel() // 读完响应体再取消，避免 body 被 context canceled 截断
		if resp.StatusCode == 404 {
			continue // 换下一个前缀候选
		}
		if resp.StatusCode == 200 && err == nil {
			names, ok = parsed.Names, true
			if strings.HasSuffix(url, "/v1/speaker/list") {
				s.rememberSpeakerPrefix("/v1")
			}
			break
		}
	}
	if !ok {
		writeJSON(w, 200, map[string]any{"names": []string{}})
		return
	}
	writeJSON(w, 200, map[string]any{"names": names})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{
			"values":           s.cfg.Snapshot(true),
			"engines":          config.Engines,
			"engine_ready":     s.cfg.EngineReady(),
			"asr_active":       s.cfg.ASRActive(),
			"access_token_set": s.cfg.Str("access_password") != "",
		})
	case http.MethodPost:
		var patch map[string]any
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		if err := dec.Decode(&patch); err != nil {
			writeJSON(w, 400, map[string]any{"detail": "invalid JSON"})
			return
		}
		// 防密钥外泄：改 openai_base_url 时必须同时重新填写 API Key，
		// 否则已保存的 Key 会在下一次转写请求里被发到新地址。
		if rawBase, ok := patch["openai_base_url"]; ok {
			newBase := strings.TrimSpace(fmt.Sprint(rawBase))
			if newBase != s.cfg.Str("openai_base_url") {
				newKey := ""
				if rawKey, has := patch["openai_api_key"]; has {
					newKey = strings.TrimSpace(fmt.Sprint(rawKey))
				}
				if newKey == "" || strings.Contains(newKey, "****") {
					writeJSON(w, 400, map[string]any{"detail": "修改接口地址需同时重新填写 API Key（防止已保存的 Key 被转发到新地址）"})
					return
				}
			}
		}
		changed, err := s.cfg.Update(patch)
		if err != nil {
			writeJSON(w, 400, map[string]any{"detail": err.Error()})
			return
		}
		for k := range patch {
			if k == "rtsp_url" {
				s.rtspHist.Add(s.cfg.Str("rtsp_url"))
			}
		}
		writeJSON(w, 200, map[string]any{
			"changed": changed, "values": s.cfg.Snapshot(true),
			"engine_ready": s.cfg.EngineReady(), "asr_active": s.cfg.ASRActive(),
		})
	default:
		writeJSON(w, 405, map[string]any{"detail": "method not allowed"})
	}
}

func (s *Server) handleRTSPHistory(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{"items": s.rtspHist.List()})
	case http.MethodDelete:
		writeJSON(w, 200, map[string]any{"items": s.rtspHist.Remove(r.URL.Query().Get("url"))})
	default:
		writeJSON(w, 405, map[string]any{"detail": "method not allowed"})
	}
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit < 1 || limit > 1000 {
			limit = 300
		}
		items, lastID := s.logs.Since(after, limit)
		writeJSON(w, 200, map[string]any{"items": items, "last_id": lastID})
	case http.MethodDelete:
		writeJSON(w, 200, map[string]any{"cleared": true, "last_id": s.logs.Clear()})
	default:
		writeJSON(w, 405, map[string]any{"detail": "method not allowed"})
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	backlog, backlogBytes, lag := 0, int64(0), 0.0
	var queueMode string
	var totals map[string]int
	var streamRunning, streamPaused bool
	if s.streamer != nil {
		backlog, backlogBytes, lag = s.streamer.Backlog(), s.streamer.BacklogBytes(), s.streamer.LagSec()
		queueMode, totals = s.streamer.Mode(), s.streamer.QueueTotals()
		streamRunning, streamPaused = s.streamer.Running(), s.streamer.Paused()
	}
	s.mu.RLock()
	blocked := time.Now().Before(s.asrBlockedUntil)
	s.mu.RUnlock()
	logFile := ""
	if s.settings.LogFileEnabled {
		logFile = s.settings.LogFilePath
	}
	pushLastError := ""
	if s.chatPush != nil {
		pushLastError = s.chatPush.LastError()
	}
	learnedRT, learnedOH := -1.0, -1.0
	s.engineMu.Lock()
	if sp, ok := s.engine.(asr.SlowPredictor); ok {
		learnedRT = sp.LearnedRT()
		learnedOH = sp.LearnedOverhead()
	}
	s.engineMu.Unlock()
	writeJSON(w, 200, map[string]any{
		"status": "ok", "rtsp_url": maskURLCredentials(s.cfg.Str("rtsp_url")), "asr_engine": s.cfg.Str("asr_engine"),
		"engine_ready": s.cfg.EngineReady(), "asr_enabled": s.cfg.Bool("asr_enabled"),
		"stream_enabled":       s.cfg.Bool("stream_enabled"),
		"asr_schedule_enabled": s.cfg.Bool("asr_schedule_enabled"),
		"asr_start_time":       s.cfg.Str("asr_start_time"), "asr_end_time": s.cfg.Str("asr_end_time"),
		"asr_active": s.cfg.ASRActive(), "asr_blocked": blocked,
		"stream_paused": streamPaused, "stream_running": streamRunning,
		"queue_mode": queueMode, "queue_backlog": backlog,
		"queue_backlog_bytes": backlogBytes, "queue_lag_sec": lag,
		"queue_totals": totals, "diagnostics": s.metrics.Snapshot(),
		"asr_timeout": s.settings.ASRTimeout, "asr_connect_timeout": s.settings.ASRConnectTimeout,
		"asr_learned_rt": learnedRT, "asr_learned_overhead": learnedOH,
		"asr_slow_ms": s.settings.ASRSlowMS, "log_file": logFile,
		"speaker_enabled":      s.cfg.Bool("speaker_enabled"),
		"push_chat_enabled":    s.cfg.Bool("push_chat_enabled"),
		"push_chat_connected":  s.chatPush != nil && s.chatPush.Connected(),
		"push_chat_room":       s.cfg.Str("push_chat_room"),
		"push_chat_last_error": pushLastError,
	})
}

// maskURLCredentials 隐藏 URL 里的账号密码：/api/health 无需登录即可访问，
// rtsp_url 若带 user:pass@ 会直接泄露摄像头凭据。
func maskURLCredentials(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	// 不能用 u.String()：它会把 *** 转义成 %2A%2A%2A，直接替换原始串里的 userinfo 段
	i := strings.Index(raw, "//")
	if i < 0 {
		return raw
	}
	rest := raw[i+2:]
	authority := rest
	if j := strings.IndexAny(rest, "/?#"); j >= 0 {
		authority = rest[:j]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return raw
	}
	return raw[:i+2] + "***@" + rest[at+1:]
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func urlQueryEscape(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "/", "%2F"), "?", "%3F")
}

var _ = os.Getenv

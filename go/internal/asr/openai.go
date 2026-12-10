package asr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// OpenAI implements /audio/transcriptions (Whisper-compatible).
type OpenAI struct {
	cfg      Config
	timeouts Timeouts
	client   *http.Client
	pred     *LatencyPredictor

	spkMu    sync.RWMutex
	spkName  string // 本段说话人；GCP sensevoice 顺带返回，unknown 归一化为空
	spkScore string
}

func NewOpenAI(cfg Config, t Timeouts) *OpenAI {
	return &OpenAI{
		cfg: cfg, timeouts: t,
		// 不用 client 级固定超时：读超时按预测值逐请求动态计算，防活锁
		client: &http.Client{},
		pred:   NewLatencyPredictor(cfg),
	}
}
func (o *OpenAI) Name() string { return "openai" }

// LastSpeaker 实现 asr.SpeakerAware，返回本段说话人（未识别/混说返回空）。
func (o *OpenAI) LastSpeaker() (string, string) {
	o.spkMu.RLock()
	defer o.spkMu.RUnlock()
	return o.spkName, o.spkScore
}

func (o *OpenAI) setSpeaker(name, score string) {
	o.spkMu.Lock()
	o.spkName, o.spkScore = name, score
	o.spkMu.Unlock()
}

func (o *OpenAI) Recognize(pcm []byte) (string, error) {
	o.setSpeaker("", "") // 每次识别前清空，避免失败段复用上一段的说话人
	baseURL := strings.TrimRight(o.cfg.Str("openai_base_url"), "/")
	apiKey := o.cfg.Str("openai_api_key")
	if baseURL == "" || apiKey == "" {
		return "", fmt.Errorf("未配置 OPENAI_BASE_URL / OPENAI_API_KEY")
	}
	model := o.cfg.Str("openai_model")
	if model == "" {
		model = "whisper-1"
	}
	lang := o.cfg.Str("asr_language")
	if lang == "auto" {
		lang = ""
	}

	var body bytes.Buffer
	mp := multipart.NewWriter(&body)
	_ = mp.WriteField("model", model)
	if lang != "" {
		_ = mp.WriteField("language", lang)
	}
	_ = mp.WriteField("response_format", "json")
	// 跨境链路上 GCP 出站流量(TCP ACK/重传)随入站字节线性增长：先把 16k PCM 压成
	// Opus(24k voip) 再上传，实测减量 ~90%；ffmpeg 失败自动回退 WAV 不影响可用性。
	audio := EncodeOpus16k(pcm)
	audioName := "audio.wav"
	if audio == nil {
		audio = PCMToWAV(pcm, 16000)
	} else {
		audioName = "audio.opus"
	}
	part, err := mp.CreateFormFile("file", audioName)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(audio); err != nil {
		return "", err
	}
	_ = mp.Close()

	req, err := http.NewRequest("POST", baseURL+"/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", mp.FormDataContentType())

	// 动态读超时 = max(配置读超时, 预测耗时×容差 + 10s 余量)；
	// 固定超时会误杀长合并块（超时→重试→服务端排队→更慢→活锁）
	readSec := o.pred.ReadTimeout(o.timeouts.ReadSec, float64(len(pcm))/32000)
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(o.timeouts.ConnectSec+readSec)*time.Second)
	defer cancel()
	req = req.WithContext(ctx)

	resp, err := o.client.Do(req)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "timeout") {
			return "", fmt.Errorf("read_timeout: %w", err)
		}
		return "", fmt.Errorf("connect_timeout: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("http_%d: %s", resp.StatusCode, string(data))
	}
	var parsed struct {
		Text         string `json:"text"`
		Speaker      any    `json:"speaker"`
		SpeakerScore any    `json:"speaker_score"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", fmt.Errorf("bad_response: %w", err)
	}
	// GCP sensevoice v3.3 顺带返回 speaker / speaker_score；unknown 或非字符串视为未标注。
	name := ""
	if s, ok := parsed.Speaker.(string); ok {
		s = strings.TrimSpace(s)
		if s != "" && s != "unknown" {
			name = s
		}
	}
	score := ""
	if parsed.SpeakerScore != nil {
		switch v := parsed.SpeakerScore.(type) {
		case string:
			score = strings.TrimSpace(v)
		case float64:
			score = strconv.FormatFloat(v, 'f', -1, 64)
		}
	}
	o.setSpeaker(name, score)
	return strings.TrimSpace(parsed.Text), nil
}

// SlowPredictor 接口实现：供 Server 记录预测日志与慢请求告警。
func (o *OpenAI) Predict(d float64) float64       { return o.pred.Predict(d) }
func (o *OpenAI) SlowThreshold(d float64) float64 { return o.pred.SlowThreshold(d) }
func (o *OpenAI) LearnedRT() float64              { return o.pred.LearnedRT() }
func (o *OpenAI) LearnedOverhead() float64        { return o.pred.LearnedOverhead() }
func (o *OpenAI) Observe(lat, d float64)          { o.pred.Observe(lat, d) }

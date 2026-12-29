// Package push forwards finalized speech-to-text results to external surfaces.
//
// Chat push targets the browser chat room shipped with the 111daohang nav site:
// the page talks MQTT over WebSocket to broker.emqx.io and listens on topic
// "trae-chat-v1/<room>", rendering any JSON message shaped like
// {"type":"chat","id":...,"nick":...,"text":...,"t":...}.
//
// Delivery is fire-and-forget QoS 0 with no retained message and no history on
// the broker: only visitors currently inside the room see a pushed line. That
// matches the intended "real-time notice board" behaviour, so a failed publish
// is logged and dropped rather than queued for later replay.
package push

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/pelico/stt-go/internal/config"
)

const (
	chatTopicPrefix = "trae-chat-v1/"
	maxSafeRoomLen  = 32
	chatQueueSize   = 64
)

// safeRoomRE mirrors the chat page sanitizer: anything outside [A-Za-z0-9_-]
// becomes '-'. Keep both sides in sync or pushed lines land on another topic.
var safeRoomRE = regexp.MustCompile(`[^a-zA-Z0-9_\-]`)

// ChatMessage is the wire format understood by yychat-chat/index.html.
type ChatMessage struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Nick string `json:"nick"`
	Text string `json:"text"`
	T    int64  `json:"t"`
}

// SafeRoom converts a display room name to the MQTT-safe topic segment.
func SafeRoom(room string) string {
	s := safeRoomRE.ReplaceAllString(room, "-")
	r := []rune(s)
	if len(r) > maxSafeRoomLen {
		r = r[:maxSafeRoomLen]
	}
	out := string(r)
	if out == "" {
		return "lobby"
	}
	return out
}

// ChatTopic returns the MQTT topic the chat page subscribes to for room.
func ChatTopic(room string) string {
	return chatTopicPrefix + SafeRoom(room)
}

// BuildChatMessage encodes one chat line.
func BuildChatMessage(id, nick, text string, t int64) []byte {
	b, _ := json.Marshal(ChatMessage{Type: "chat", ID: id, Nick: nick, Text: text, T: t})
	return b
}

type job struct {
	text string
	t    int64
}

// ChatPusher publishes recognized text to the chat room from a single worker
// goroutine so a slow or unreachable broker never blocks the ASR pipeline.
type ChatPusher struct {
	cfg *config.RuntimeConfig
	log func(level, format string, args ...any)

	mu      sync.Mutex
	client  mqtt.Client
	broker  string
	lastErr string

	queue   chan job
	stopCh  chan struct{}
	done    chan struct{}
	stop    sync.Once
	started atomic.Bool
	seq     atomic.Uint64
}

// NewChatPusher builds a pusher. Call Start before Push and Close on shutdown.
func NewChatPusher(cfg *config.RuntimeConfig, log func(level, format string, args ...any)) *ChatPusher {
	if log == nil {
		log = func(string, string, ...any) {}
	}
	return &ChatPusher{
		cfg:    cfg,
		log:    log,
		queue:  make(chan job, chatQueueSize),
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
}

// Start launches the background delivery goroutine.
func (p *ChatPusher) Start() {
	p.started.Store(true)
	go func() {
		defer close(p.done)
		for {
			select {
			case <-p.stopCh:
				return
			case j := <-p.queue:
				p.publish(j)
			}
		}
	}()
}

// Push enqueues one finalized transcript line. It never blocks: if the queue is
// full (broker stuck for a long time) the line is dropped with a warning.
func (p *ChatPusher) Push(text string) {
	text = strings.TrimSpace(text)
	if text == "" || p.cfg == nil || !p.cfg.Bool("push_chat_enabled") {
		return
	}
	select {
	case <-p.stopCh:
		return
	default:
	}
	j := job{text: text, t: time.Now().UnixMilli()}
	select {
	case p.queue <- j:
	case <-p.stopCh:
	default:
		p.log("WARN", "聊天室转发队列已满，丢弃一条识别结果")
	}
}

// Close stops the worker and disconnects from the broker.
func (p *ChatPusher) Close() {
	p.stop.Do(func() { close(p.stopCh) })
	if p.started.Load() {
		<-p.done
	}
	p.Reset()
}

// Reset drops the current connection; the next Push reconnects using the
// latest broker setting.
func (p *ChatPusher) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		p.client.Disconnect(100)
		p.client = nil
	}
	p.broker = ""
}

// Enabled reports the current toggle state.
func (p *ChatPusher) Enabled() bool {
	return p.cfg != nil && p.cfg.Bool("push_chat_enabled")
}

// Connected reports whether a live MQTT session currently exists.
func (p *ChatPusher) Connected() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.client != nil && p.client.IsConnectionOpen()
}

// LastError returns the most recent delivery error, if any.
func (p *ChatPusher) LastError() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastErr
}

func (p *ChatPusher) setErr(err error) {
	p.mu.Lock()
	if err != nil {
		p.lastErr = err.Error()
	} else {
		p.lastErr = ""
	}
	p.mu.Unlock()
}

func (p *ChatPusher) publish(j job) {
	if p.cfg == nil || !p.cfg.Bool("push_chat_enabled") {
		return
	}
	room := p.cfg.Str("push_chat_room")
	nick := p.cfg.Str("push_chat_nick")
	broker := p.cfg.Str("push_chat_broker")
	if room == "" || nick == "" || broker == "" {
		p.setErr(fmt.Errorf("聊天室转发配置不完整"))
		p.log("WARN", "聊天室转发配置不完整（房间/昵称/地址不能为空）")
		return
	}
	c, err := p.ensureClient(broker)
	if err != nil {
		p.setErr(err)
		p.log("WARN", "聊天室转发连接失败: %v", err)
		return
	}
	id := fmt.Sprintf("stt-%d-%d", j.t, p.seq.Add(1))
	topic := ChatTopic(room)
	tok := c.Publish(topic, 0, false, BuildChatMessage(id, nick, j.text, j.t))
	if !tok.WaitTimeout(4 * time.Second) {
		err = fmt.Errorf("发布超时")
	} else {
		err = tok.Error()
	}
	if err != nil {
		p.setErr(err)
		p.log("WARN", "聊天室转发失败 [%s]: %v", room, err)
		return
	}
	p.setErr(nil)
	p.log("INFO", "已转发到聊天室 [%s] %s: %s", room, nick, truncateRunes(j.text, 60))
}

func (p *ChatPusher) ensureClient(broker string) (mqtt.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil && p.broker == broker && p.client.IsConnectionOpen() {
		return p.client, nil
	}
	if p.client != nil {
		p.client.Disconnect(100)
		p.client = nil
		p.broker = ""
	}
	opts := mqtt.NewClientOptions().
		AddBroker(broker).
		SetClientID(fmt.Sprintf("stt-push-%d-%d", time.Now().UnixNano()%1_000_000_000, p.seq.Add(1))).
		SetAutoReconnect(true).
		SetConnectTimeout(5 * time.Second).
		SetKeepAlive(30 * time.Second).
		SetCleanSession(true).
		SetMaxReconnectInterval(30 * time.Second).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			p.log("WARN", "聊天室转发连接断开，将自动重连: %v", err)
		})
	c := mqtt.NewClient(opts)
	tok := c.Connect()
	if !tok.WaitTimeout(6 * time.Second) {
		return nil, fmt.Errorf("连接 %s 超时", broker)
	}
	if err := tok.Error(); err != nil {
		return nil, fmt.Errorf("连接 %s 失败: %w", broker, err)
	}
	p.client = c
	p.broker = broker
	p.log("INFO", "聊天室转发已连接: %s", broker)
	return c, nil
}

func truncateRunes(s string, n int) string {
	r := []rune(strings.ReplaceAll(s, "\n", " "))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}

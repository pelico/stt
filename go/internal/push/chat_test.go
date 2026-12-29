package push

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/pelico/stt-go/internal/config"
)

func testConfig(t *testing.T) *config.RuntimeConfig {
	t.Helper()
	s := config.LoadSettings()
	s.SettingsPath = filepath.Join(t.TempDir(), "settings.json")
	s.PushChatEnabled = false
	s.PushChatRoom = "悠悠的聊天室"
	s.PushChatNick = "摄像头"
	s.PushChatBroker = "wss://broker.emqx.io:8084/mqtt"
	return config.NewRuntimeConfig(s)
}

func TestSafeRoomMirrorsChatPage(t *testing.T) {
	cases := map[string]string{
		"悠悠的聊天室":    "------",
		"lobby":     "lobby",
		"abc-123_x": "abc-123_x",
		"房间 A/b":    "---A-b",
		"":          "lobby",
		"一二三四五六七八九十一二三四五六七八九十一二三四五六七八九十一二三四五": "--------------------------------", // 32 dashes
	}
	for room, want := range cases {
		if got := SafeRoom(room); got != want {
			t.Errorf("SafeRoom(%q) = %q, want %q", room, got, want)
		}
		if got := ChatTopic(room); got != "trae-chat-v1/"+want {
			t.Errorf("ChatTopic(%q) = %q, want %q", room, got, "trae-chat-v1/"+want)
		}
	}
}

func TestBuildChatMessage(t *testing.T) {
	raw := BuildChatMessage("stt-1-2", "摄像头", "有人来了", 1767000000000)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	want := map[string]any{
		"type": "chat", "id": "stt-1-2", "nick": "摄像头",
		"text": "有人来了", "t": float64(1767000000000),
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("field %s = %v, want %v", k, m[k], v)
		}
	}
	if len(m) != len(want) {
		t.Errorf("unexpected extra fields: %v", m)
	}
}

func TestPushRespectsEnabledAndQueue(t *testing.T) {
	cfg := testConfig(t)
	p := NewChatPusher(cfg, nil)

	// Disabled by default: nothing is queued.
	p.Push("hello")
	if len(p.queue) != 0 {
		t.Fatalf("disabled push queued %d items", len(p.queue))
	}

	if changed, err := cfg.Update(map[string]any{"push_chat_enabled": true}); err != nil || len(changed) != 1 {
		t.Fatalf("enable push: changed=%v err=%v", changed, err)
	}
	// Worker not started yet, so the queue keeps everything that was accepted.
	p.Push("   ")
	p.Push("hello")
	if len(p.queue) != 1 {
		t.Fatalf("enabled push queued %d items, want 1", len(p.queue))
	}

	// Close is idempotent; pushes afterwards are dropped instead of blocking.
	p.Close()
	p.Close()
	before := len(p.queue)
	p.Push("after close")
	if n := len(p.queue); n != before {
		t.Fatalf("push after close changed queue length %d -> %d", before, n)
	}
}

func TestPushConfigValidation(t *testing.T) {
	cfg := testConfig(t)
	if _, err := cfg.Update(map[string]any{"push_chat_room": "  "}); err == nil {
		t.Error("expected empty room to be rejected")
	}
	if _, err := cfg.Update(map[string]any{"push_chat_nick": ""}); err == nil {
		t.Error("expected empty nick to be rejected")
	}
	if _, err := cfg.Update(map[string]any{"push_chat_broker": "http://example.com"}); err == nil {
		t.Error("expected http broker scheme to be rejected")
	}
	if _, err := cfg.Update(map[string]any{"push_chat_broker": "wss://broker.emqx.io:8084/mqtt"}); err != nil {
		t.Errorf("valid broker rejected: %v", err)
	}
	if got := cfg.Str("push_chat_room"); got != "悠悠的聊天室" {
		t.Errorf("room default changed to %q", got)
	}
}

package config

import (
	"path/filepath"
	"testing"
)

// vad_rms_dbfs 是浮点字段，范围校验必须在 TypeFloat 分支里真正执行。
func TestValidateVADRMSRange(t *testing.T) {
	if _, err := validate("vad_rms_dbfs", -90.0); err == nil {
		t.Fatal("-90 应被拒绝（超出 -80~-10）")
	}
	if _, err := validate("vad_rms_dbfs", -5.0); err == nil {
		t.Fatal("-5 应被拒绝（超出 -80~-10）")
	}
	for _, v := range []any{-80.0, -27.0, "-27.5", -10.0} {
		if _, err := validate("vad_rms_dbfs", v); err != nil {
			t.Errorf("值 %v 应通过校验: %v", v, err)
		}
	}
}

func TestValidateQueueMode(t *testing.T) {
	for _, v := range []string{"durable", "realtime"} {
		if _, err := validate("queue_mode", v); err != nil {
			t.Errorf("%q 应通过: %v", v, err)
		}
	}
	for _, v := range []string{"", "fast", "REALTIME"} {
		if _, err := validate("queue_mode", v); err == nil {
			t.Errorf("%q 应被拒绝", v)
		}
	}
}

// ffmpeg_path 是任意程序执行入口，只允许通过环境变量设置。
func TestUpdateRejectsFFmpegPathChange(t *testing.T) {
	s := LoadSettings()
	s.SettingsPath = filepath.Join(t.TempDir(), "settings.json")
	c := NewRuntimeConfig(s)
	orig := c.Str("ffmpeg_path")

	if _, err := c.Update(map[string]any{"ffmpeg_path": "/bin/sh"}); err == nil {
		t.Fatal("运行时修改 ffmpeg_path 应被拒绝")
	}
	if c.Str("ffmpeg_path") != orig {
		t.Fatalf("ffmpeg_path 被改动: %q", c.Str("ffmpeg_path"))
	}
	// 提交相同值（页面整体保存设置时会原样带回）不应报错
	if _, err := c.Update(map[string]any{"ffmpeg_path": orig}); err != nil {
		t.Fatalf("相同值不应报错: %v", err)
	}
}

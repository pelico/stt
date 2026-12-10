package asr

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
)

// opusEncodeBroken 缓存"容器内 ffmpeg 缺 libopus"的探测结果，避免每段白跑一次子进程。
// 只有确定性失败（无 ffmpeg / 无 libopus 编码器）才置位；临时性失败仅本次回退 WAV。
var opusEncodeBroken atomic.Bool

// EncodeOpus16k 把 16k s16le PCM 压成 Ogg Opus(24k voip) 用于上传。
// 背景：跨境链路上 GCP 出站流量(TCP ACK/重传)随入站字节线性增长（实测出站≈入站的4%），
// 把音频压掉 ~90% 等于砍掉绝大部分 GCP 出站流量（月估算 460MB → 70MB 以内）。
// 确定性失败返回 nil，调用方回退上传 WAV，不影响可用性。
func EncodeOpus16k(pcm []byte) []byte {
	if len(pcm) < 32000 { // <2s 短段压缩收益低，直接走 WAV
		return nil
	}
	if opusEncodeBroken.Load() {
		return nil
	}
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "s16le", "-ar", "16000", "-ac", "1", "-i", "pipe:0",
		"-c:a", "libopus", "-b:a", "24k", "-application", "voip", "-f", "opus", "pipe:1")
	cmd.Stdin = bytes.NewReader(pcm)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		// 只有确定性失败才永久禁用：ffmpeg 不存在或没有 libopus 编码器
		if errors.Is(err, exec.ErrNotFound) || strings.Contains(stderr.String(), "Unknown encoder") {
			opusEncodeBroken.Store(true)
		}
		return nil
	}
	if out.Len() == 0 || out.Len() >= len(pcm) {
		return nil // 压不动就回退 WAV
	}
	return out.Bytes()
}

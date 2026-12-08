package filter

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// NoiseReason returns a reason if text should be dropped, else empty.
func NoiseReason(text, ignoreWords string) string {
	t := strings.ToLower(strings.TrimSpace(text))
	if t == "" {
		return "empty"
	}
	runes := []rune(t)
	if len(runes) <= 1 {
		return "single-char"
	}
	for _, w := range strings.Split(ignoreWords, ",") {
		w = strings.ToLower(strings.TrimSpace(w))
		if w != "" && t == w {
			return "blacklist"
		}
	}
	return ""
}

// AudioDump saves rejected audio as WAV for debugging.
type AudioDump struct {
	mu      sync.Mutex
	dir     string
	maxKeep int
	running int
}

func NewAudioDump(dir string, maxKeep int) *AudioDump {
	return &AudioDump{dir: dir, maxKeep: maxKeep}
}

func (d *AudioDump) Dump(pcm []byte, reason string) string {
	d.mu.Lock()
	if d.running >= 3 {
		d.mu.Unlock()
		return ""
	}
	d.running++
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.running--
		d.mu.Unlock()
	}()
	_ = os.MkdirAll(d.dir, 0o755)
	name := time.Now().Format("20060102-150405.000") + "-" + reason + ".wav"
	path := filepath.Join(d.dir, name)
	wav := pcmToWAV(pcm)
	if err := os.WriteFile(path, wav, 0o644); err != nil {
		return ""
	}
	d.prune()
	return name
}

// SegmentDump 保存识别成功的语音段，供声纹标注时回送 GCP 注册。
// 与 AudioDump 共用 WAV 编码与按数量清理逻辑；目录独立（audio/segments）。
type SegmentDump struct {
	mu      sync.Mutex
	dir     string
	maxKeep int
}

func NewSegmentDump(dir string, maxKeep int) *SegmentDump {
	return &SegmentDump{dir: dir, maxKeep: maxKeep}
}

// Save 写入一段 PCM，返回相对文件名；失败或不启用时返回空串（不影响识别主流程）。
func (d *SegmentDump) Save(pcm []byte) string {
	if len(pcm) == 0 {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_ = os.MkdirAll(d.dir, 0o755)
	name := time.Now().Format("20060102-150405.000") + ".wav"
	path := filepath.Join(d.dir, name)
	if err := os.WriteFile(path, pcmToWAV(pcm), 0o644); err != nil {
		return ""
	}
	pruneWAV(d.dir, d.maxKeep)
	return name
}

// Path 把相对文件名还原成绝对路径，拒绝含路径分隔符/上跳的名字，防目录穿越。
func (d *SegmentDump) Path(name string) string {
	if name == "" || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return ""
	}
	return filepath.Join(d.dir, filepath.Base(name))
}

func pruneWAV(dir string, maxKeep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	files := []os.FileInfo{}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !info.IsDir() && strings.HasSuffix(info.Name(), ".wav") {
			files = append(files, info)
		}
	}
	keep := maxKeep
	if keep < 1 {
		keep = 1
	}
	if len(files) <= keep {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ModTime().Before(files[j].ModTime()) })
	for i := 0; i < len(files)-keep; i++ {
		_ = os.Remove(filepath.Join(dir, files[i].Name()))
	}
}

func (d *AudioDump) prune() {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return
	}
	files := []os.FileInfo{}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !info.IsDir() && strings.HasSuffix(info.Name(), ".wav") {
			files = append(files, info)
		}
	}
	if len(files) <= d.maxKeep {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ModTime().Before(files[j].ModTime()) })
	for i := 0; i < len(files)-d.maxKeep; i++ {
		_ = os.Remove(filepath.Join(d.dir, files[i].Name()))
	}
}

func pcmToWAV(pcm []byte) []byte {
	buf := make([]byte, 0, 44+len(pcm))
	buf = append(buf, []byte("RIFF")...)
	buf = appendU32(buf, uint32(36+len(pcm)))
	buf = append(buf, []byte("WAVEfmt ")...)
	buf = appendU32(buf, 16)
	buf = appendU16(buf, 1)
	buf = appendU16(buf, 1)
	buf = appendU32(buf, 16000)
	buf = appendU32(buf, 32000)
	buf = appendU16(buf, 2)
	buf = appendU16(buf, 16)
	buf = append(buf, []byte("data")...)
	buf = appendU32(buf, uint32(len(pcm)))
	return append(buf, pcm...)
}

func appendU16(b []byte, v uint16) []byte {
	return append(b, byte(v), byte(v>>8))
}
func appendU32(b []byte, v uint32) []byte {
	return append(b, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
}

package diag

import "testing"

// Since 必须返回最后一条「实际返回」的 ID。返回 nextID 会让前端
// 把超出 limit、尚未展示的日志标记为已读，造成日志断档。
func TestLogBufferSincePaging(t *testing.T) {
	b := NewLogBuffer(100, "", 0, 0)
	for i := 0; i < 10; i++ {
		b.Add("INFO", "line %d", i)
	}

	items, last := b.Since(0, 3)
	if len(items) != 3 || items[0].ID != 1 || items[2].ID != 3 || last != 3 {
		t.Fatalf("第一页 = %v, last=%d; 期望 ID 1..3, last=3", items, last)
	}
	items, last = b.Since(last, 3)
	if len(items) != 3 || items[0].ID != 4 || items[2].ID != 6 || last != 6 {
		t.Fatalf("第二页 = %v, last=%d; 期望 ID 4..6, last=6", items, last)
	}
	items, last = b.Since(last, 100)
	if len(items) != 4 || items[0].ID != 7 || items[3].ID != 10 || last != 10 {
		t.Fatalf("最后一页 = %v, last=%d; 期望 ID 7..10, last=10", items, last)
	}
	items, last = b.Since(last, 100)
	if len(items) != 0 || last != 10 {
		t.Fatalf("无新日志时应为空且 last 不变, got %v, last=%d", items, last)
	}
}

// 环形缓冲溢出后保留最新的 capacity 条，顺序不变。
func TestLogBufferRingOrder(t *testing.T) {
	b := NewLogBuffer(5, "", 0, 0)
	for i := 0; i < 10; i++ {
		b.Add("INFO", "line %d", i)
	}
	items, last := b.Since(0, 100)
	if len(items) != 5 || last != 10 {
		t.Fatalf("溢出后条数=%d last=%d, 期望 5/10", len(items), last)
	}
	for i, e := range items {
		if e.ID != 6+i {
			t.Fatalf("第 %d 条 ID=%d, 期望 %d", i, e.ID, 6+i)
		}
	}
}

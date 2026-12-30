package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOriginAllowed(t *testing.T) {
	cases := []struct {
		name   string
		origin string
		host   string
		want   bool
	}{
		{"非浏览器请求", "", "example.com:8000", true},
		{"同源", "http://example.com:8000", "example.com:8000", true},
		{"大小写不敏感", "https://Example.COM", "example.com", true},
		{"跨站", "http://evil.example", "example.com", false},
		{"端口不同", "http://example.com:9000", "example.com:8000", false},
		{"Origin 非法", "null", "example.com", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "http://"+c.host+"/api/settings", nil)
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if got := originAllowed(r); got != c.want {
			t.Errorf("%s: originAllowed=%v, want %v", c.name, got, c.want)
		}
	}
}

func TestMaskURLCredentials(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"rtsp://admin:secret@192.168.1.10:554/stream", "rtsp://***@192.168.1.10:554/stream"},
		{"rtsp://admin@192.168.1.10/stream", "rtsp://***@192.168.1.10/stream"},
		{"rtsp://192.168.1.10:554/stream", "rtsp://192.168.1.10:554/stream"},
		{"not a url", "not a url"},
	}
	for _, c := range cases {
		if got := maskURLCredentials(c.in); got != c.want {
			t.Errorf("maskURLCredentials(%q)=%q, want %q", c.in, got, c.want)
		}
	}
}

// ?token= / X-Access-Token 与登录页共用锁定计数，猜错 8 次后连正确口令也拒绝。
func TestCheckTokenSharesLockout(t *testing.T) {
	a := NewAuthGuard("correct horse")
	for i := 0; i < 7; i++ {
		if a.CheckToken("wrong") {
			t.Fatalf("第 %d 次错误尝试不应通过", i+1)
		}
	}
	if !a.CheckToken("correct horse") {
		t.Fatal("第 8 次前正确口令应通过")
	}
	for i := 0; i < 8; i++ {
		a.CheckToken("wrong")
	}
	if a.CheckToken("correct horse") {
		t.Fatal("锁定期间正确 token 也应拒绝")
	}
	if ok, locked, _ := a.CheckLogin("correct horse"); ok || !locked {
		t.Fatalf("锁定期间登录也应拒绝: ok=%v locked=%v", ok, locked)
	}
	// 空口令服务直接放行
	if !NewAuthGuard("").CheckToken("") {
		t.Fatal("未启用口令时应放行")
	}
}

func TestChatLine(t *testing.T) {
	cases := []struct {
		speaker, score, text, want string
	}{
		{"月月", "0.66", "今天转过去的，你可以把。", "【月月 66%：今天转过去的，你可以把。】"},
		{"悠悠", "0.763", "你好", "【悠悠 76%：你好】"},
		{"月月", "", "你好", "【月月：你好】"},
		{"__skip__", "0.9", "多人说话", "【混说 90%：多人说话】"},
		{"", "0.5", "你好", "你好"},
	}
	for _, c := range cases {
		if got := chatLine(c.speaker, c.score, c.text); got != c.want {
			t.Errorf("chatLine(%q,%q,%q)=%q, want %q", c.speaker, c.score, c.text, got, c.want)
		}
	}
}

// 跨站写请求在鉴权之前就被拒绝；GET 与同源写请求正常放行。
func TestAuthMiddlewareBlocksCrossOriginWrites(t *testing.T) {
	s := &Server{auth: NewAuthGuard("")}
	called := false
	h := s.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	// 恶意网页发起跨站 POST（无口令场景下也必须拦截）
	r := httptest.NewRequest(http.MethodPost, "http://example.com/api/settings", nil)
	r.Header.Set("Origin", "http://evil.example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || called {
		t.Fatalf("跨站 POST 应 403 且不进入业务处理, code=%d called=%v", w.Code, called)
	}

	// 同源 POST 放行
	r = httptest.NewRequest(http.MethodPost, "http://example.com/api/settings", nil)
	r.Header.Set("Origin", "http://example.com")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !called {
		t.Fatalf("同源 POST 应放行, code=%d called=%v", w.Code, called)
	}

	// GET 不做来源限制
	called = false
	r = httptest.NewRequest(http.MethodGet, "http://example.com/api/health", nil)
	r.Header.Set("Origin", "http://evil.example")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !called {
		t.Fatalf("GET 应放行, code=%d called=%v", w.Code, called)
	}
}

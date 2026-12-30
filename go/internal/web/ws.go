package web

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// WSClient gives each WebSocket its own bounded send queue so a slow browser
// never blocks audio capture and VAD.
//
// 关闭安全：Close 只关闭 done 通道、不关闭 queue。广播协程与 sendLoop
// 都可能并发访问 queue，关闭 queue 会产生 send on closed channel 直接
// 崩掉整个进程（Go 无法 recover 其他 goroutine 的 panic）。
type WSClient struct {
	conn      *websocket.Conn
	queue     chan any
	done      chan struct{}
	listening bool
	mu        sync.RWMutex
	closeOnce sync.Once
}

func NewWSClient(conn *websocket.Conn) *WSClient {
	c := &WSClient{conn: conn, queue: make(chan any, 64), done: make(chan struct{})}
	go c.sendLoop()
	return c
}

func (c *WSClient) sendLoop() {
	for {
		select {
		case <-c.done:
			return
		case item := <-c.queue:
			var err error
			switch v := item.(type) {
			case []byte:
				c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				err = c.conn.WriteMessage(websocket.BinaryMessage, v)
			default:
				b, _ := json.Marshal(v)
				c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				err = c.conn.WriteMessage(websocket.TextMessage, b)
			}
			if err != nil {
				c.Close()
				return
			}
		}
	}
}

// Offer is non-blocking; drops oldest when full to keep latency low.
// 已关闭的客户端直接丢弃，不会再向关闭中的通道写入。
func (c *WSClient) Offer(item any) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	select {
	case c.queue <- item:
		return true
	default:
		select {
		case <-c.queue:
		default:
		}
		select {
		case c.queue <- item:
			return true
		case <-c.done:
			return false
		default:
			return false
		}
	}
}

func (c *WSClient) SetListening(on bool) {
	c.mu.Lock()
	c.listening = on
	c.mu.Unlock()
}
func (c *WSClient) IsListening() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.listening
}

func (c *WSClient) Close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

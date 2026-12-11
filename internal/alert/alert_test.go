package alert

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 未配置 webhook 时 New 必须返回 nil：调用方靠 nil 判断跳过，
// 若返回一个空壳对象，罚号路径每次都会多走一遍构造请求的代码。
func TestNewReturnsNilWithoutWebhook(t *testing.T) {
	if n := New(Config{}); n != nil {
		t.Fatalf("空 URL 应返回 nil，got %#v", n)
	}
	if n := New(Config{WebhookURL: "   "}); n != nil {
		t.Fatalf("纯空白 URL 应返回 nil，got %#v", n)
	}
}

// nil 接收者必须安全：pool 里回调是 nil 函数，但别处可能拿到 (*Notifier)(nil)。
func TestNilNotifierIsSafe(t *testing.T) {
	var n *Notifier
	n.AccountLocked("1", "x", "note") // 不应 panic
}

// 三种格式的请求体形状必须正确——格式错了接收端会静默丢弃，
// 表现为「配了告警但一条都没收到」，比不配更难查。
func TestPayloadShapes(t *testing.T) {
	cases := []struct {
		format string
		check  func(t *testing.T, body map[string]any)
	}{
		{FormatWeCom, func(t *testing.T, b map[string]any) {
			if b["msgtype"] != "text" {
				t.Fatalf("wecom msgtype = %v", b["msgtype"])
			}
			txt, ok := b["text"].(map[string]any)
			if !ok || txt["content"] == "" {
				t.Fatalf("wecom text.content 缺失: %v", b["text"])
			}
		}},
		{FormatFeishu, func(t *testing.T, b map[string]any) {
			if b["msg_type"] != "text" {
				t.Fatalf("feishu msg_type = %v", b["msg_type"])
			}
			c, ok := b["content"].(map[string]any)
			if !ok || c["text"] == "" {
				t.Fatalf("feishu content.text 缺失: %v", b["content"])
			}
		}},
		{FormatJSON, func(t *testing.T, b map[string]any) {
			if b["event"] != "account_locked" {
				t.Fatalf("json event = %v", b["event"])
			}
			if b["uid"] != "42" {
				t.Fatalf("json uid = %v", b["uid"])
			}
		}},
	}
	for _, c := range cases {
		n := &Notifier{cfg: Config{Format: c.format, Repeat: time.Minute}}
		raw, err := n.payload("42", "nick", "note", "text")
		if err != nil {
			t.Fatalf("%s payload: %v", c.format, err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("%s 不是合法 JSON: %v", c.format, err)
		}
		c.check(t, body)
	}
}

// 重复告警抑制：同一账号在窗口内只推一次。
//
// 一个被封的号每个冷却周期都会再撞一次 200109，不去重的话告警渠道
// 每几小时收一条同文消息，很快就没人看了。
func TestRepeatSuppression(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := New(Config{WebhookURL: srv.URL, Repeat: time.Hour})
	if n == nil {
		t.Fatal("New 返回 nil")
	}
	for i := 0; i < 5; i++ {
		n.AccountLocked("777", "nick", "note")
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("窗口内应只发 1 次，实际 %d 次", got)
	}

	// 不同账号不受影响：抑制是按 uid 的，不是全局开关。
	n.AccountLocked("888", "nick2", "note")
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Fatalf("换账号应再发一次，实际共 %d 次", got)
	}
}

// 窗口过期后应重新发。用极短窗口验证，不依赖真实时钟跳变。
func TestRepeatWindowExpires(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := New(Config{WebhookURL: srv.URL, Repeat: 30 * time.Millisecond})
	n.AccountLocked("777", "nick", "note")
	time.Sleep(60 * time.Millisecond)
	n.AccountLocked("777", "nick", "note")
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Fatalf("窗口过期后应重发，实际 %d 次", got)
	}
}

// 接收端报错不能让告警路径崩掉，也不能卡住调用方（有超时兜底）。
func TestDeliveryFailureIsSwallowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	n := New(Config{WebhookURL: srv.URL, Timeout: 2 * time.Second})
	n.AccountLocked("777", "nick", "note") // 不应 panic

	// 不可达地址同样只记日志。
	dead := New(Config{WebhookURL: "http://127.0.0.1:1/nope", Timeout: 500 * time.Millisecond})
	dead.AccountLocked("778", "nick", "note")
}

// 并发调用不应触发 data race（配合 -race 跑）。
func TestConcurrentCallsAreSerialized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := New(Config{WebhookURL: srv.URL, Repeat: time.Hour})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			n.AccountLocked("uid", "nick", "note")
		}(i)
	}
	wg.Wait()
}

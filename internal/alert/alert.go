// alert.go 账号级封禁告警。
//
// 为什么单独一个包：pool 的职责是选号与罚号，不该内嵌 HTTP 出站逻辑；
// 而告警本身有去重、超时、格式适配三件事，塞进 pool 会让罚号路径变复杂。
// pool 通过 OnAccountLocked 回调把事件抛出来，这里负责发出去。
//
// 设计取舍：告警失败**只记日志**，绝不回传错误。账号已经被封了，此时再让
// 告警失败影响请求路径，等于用次要问题盖掉主要问题。
package alert

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 支持的 webhook 格式。
const (
	// FormatWeCom 企业微信群机器人：{"msgtype":"text","text":{"content":"..."}}
	FormatWeCom = "wecom"
	// FormatFeishu 飞书自定义机器人：{"msg_type":"text","content":{"text":"..."}}
	FormatFeishu = "feishu"
	// FormatJSON 原样发我们自己的字段，由接收端自己解析。
	FormatJSON = "json"
)

// Config 是告警配置。
type Config struct {
	// WebhookURL 为空 = 不告警（默认）。
	WebhookURL string
	// Format 取 wecom / feishu / json，空按 wecom 处理。
	Format string
	// Timeout 单次投递上限，默认 10s。
	Timeout time.Duration
	// Repeat 同一账号重复告警的抑制窗口，默认 30 分钟。
	//
	// 为什么要抑制：一个被封的号在冷却到期后会再撞一次 200109，若不去重，
	// 每个封禁周期都会重复推同一条消息，告警渠道很快就没人看了。
	Repeat time.Duration
}

// Notifier 发送账号封禁告警。零值不可用，用 New 构造。
type Notifier struct {
	cfg    Config
	client *http.Client

	mu   sync.Mutex
	last map[string]time.Time // uid → 上次告警时刻
}

// New 构造告警器。WebhookURL 为空时返回 nil，调用方据此跳过。
func New(cfg Config) *Notifier {
	if strings.TrimSpace(cfg.WebhookURL) == "" {
		return nil
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.Repeat <= 0 {
		cfg.Repeat = 30 * time.Minute
	}
	switch cfg.Format {
	case FormatWeCom, FormatFeishu, FormatJSON:
	case "":
		cfg.Format = FormatWeCom
	default:
		log.Printf("WARN: [alert] 未知格式 %q，按 wecom 处理", cfg.Format)
		cfg.Format = FormatWeCom
	}
	return &Notifier{
		cfg:    cfg,
		client: &http.Client{Timeout: cfg.Timeout},
		last:   map[string]time.Time{},
	}
}

// AccountLocked 报告一个账号被上游风控封禁。异步调用，不阻塞请求路径。
func (n *Notifier) AccountLocked(uid, nickname, note string) {
	if n == nil {
		return
	}
	if !n.shouldSend(uid) {
		return
	}
	text := fmt.Sprintf("【xhx2api】账号被上游风控封禁\n账号：%s（%s）\n处置：%s\n时间：%s\n\n"+
		"该账号在冷却期内不再参与选号；若全池都被封，请求会返回 429。请补充新账号。",
		uid, firstNonEmpty(nickname, "-"), note, time.Now().Format("2006-01-02 15:04:05"))

	body, err := n.payload(uid, nickname, note, text)
	if err != nil {
		log.Printf("WARN: [alert] 构造告警体失败 uid=%s: %v", uid, err)
		return
	}
	req, err := http.NewRequest(http.MethodPost, n.cfg.WebhookURL, bytes.NewReader(body))
	if err != nil {
		log.Printf("WARN: [alert] 构造请求失败 uid=%s: %v", uid, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		log.Printf("WARN: [alert] 发送失败 uid=%s: %v", uid, err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 300 {
		log.Printf("WARN: [alert] 接收端返回 %d uid=%s", resp.StatusCode, uid)
		return
	}
	log.Printf("INFO: [alert] 已推送封号告警 uid=%s", uid)
}

// shouldSend 做同账号抑制：窗口内只发一次。
func (n *Notifier) shouldSend(uid string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	if at, ok := n.last[uid]; ok && now.Sub(at) < n.cfg.Repeat {
		return false
	}
	n.last[uid] = now
	// 顺手清掉过期条目，避免长期运行后 map 无限增长。
	for k, at := range n.last {
		if now.Sub(at) > n.cfg.Repeat {
			delete(n.last, k)
		}
	}
	return true
}

// payload 按格式组装请求体。
func (n *Notifier) payload(uid, nickname, note, text string) ([]byte, error) {
	switch n.cfg.Format {
	case FormatFeishu:
		return json.Marshal(map[string]any{
			"msg_type": "text",
			"content":  map[string]string{"text": text},
		})
	case FormatJSON:
		return json.Marshal(map[string]any{
			"event":    "account_locked",
			"uid":      uid,
			"nickname": nickname,
			"note":     note,
			"at":       time.Now().Format(time.RFC3339),
		})
	default:
		return json.Marshal(map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": text},
		})
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

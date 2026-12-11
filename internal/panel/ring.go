// ring.go 运行日志的环形缓冲。
//
// 面板要能看到「最近发生了什么」，但日志同时还要写 stderr（容器日志收集）。
// 所以这里实现 io.Writer，由 main 用 io.MultiWriter 把 log 包与业务日志镜像
// 进来：不改任何已有的 log.Printf 调用，也不引入日志框架。
package panel

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// LogLine 是一行日志。
type LogLine struct {
	Time string `json:"time"`
	Text string `json:"text"`
}

// Ring 是固定容量的环形缓冲。
type Ring struct {
	mu    sync.Mutex
	lines []LogLine
	next  int
	full  bool
	// partial 缓存没有以换行结尾的半行（一次 Write 可能只写半行）。
	partial string
	// sink 是可选的落盘目标（AttachFile 装上）。为 nil 时纯内存。
	sink *logSink
	// now 可注入：跨天轮转的测试没法等真实零点。
	now func() time.Time
}

// NewRing 建一个容量为 size 的缓冲。
func NewRing(size int) *Ring {
	if size <= 0 {
		size = 500
	}
	return &Ring{lines: make([]LogLine, size), now: time.Now}
}

// AttachFile 让日志同时落盘到 dir（app-YYYY-MM-DD.log，按天切分）。
//
// 返回错误只表示目录建不出来（权限/路径非法）；之后单次写失败静默，
// 见 logsink.go 的说明。重复调用会先停掉旧的 sink。
func (r *Ring) AttachFile(dir string, retentionDays, maxMB int) error {
	if r == nil {
		return nil
	}
	s, err := newLogSink(dir, retentionDays, maxMB)
	if err != nil {
		return err
	}
	r.mu.Lock()
	old := r.sink
	r.sink = s
	r.mu.Unlock()
	if old != nil {
		old.close()
	}
	return nil
}

// SetLogRetention 热更新落盘保留策略（面板保存配置后调用）。未落盘时是空操作。
func (r *Ring) SetLogRetention(retentionDays, maxMB int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	s := r.sink
	r.mu.Unlock()
	if s != nil {
		s.setRetention(retentionDays, maxMB)
	}
}

// ReadDay 读某一天的历史日志（面板「日志」页按日期回看）。
func (r *Ring) ReadDay(date string, limit int) ([]LogLine, error) {
	if r == nil {
		return nil, fmt.Errorf("日志缓冲未初始化")
	}
	r.mu.Lock()
	s := r.sink
	r.mu.Unlock()
	if s == nil {
		return nil, fmt.Errorf("运行日志未落盘")
	}
	return s.readDay(date, limit)
}

// Close 停掉落盘协程并冲刷队列。可重复调用；之后的写入只进内存。
//
// 不把 sink 置 nil：进程退出前用户可能还想在面板里翻历史文件，
// ReadDay 依赖这个指针。写盘协程退出后的 enqueue 只是往有界 channel
// 里填，满了丢弃，不会 panic（channel 从不 close）。
func (r *Ring) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	s := r.sink
	r.mu.Unlock()
	if s != nil {
		s.close()
	}
}

// Write 实现 io.Writer。
func (r *Ring) Write(p []byte) (int, error) {
	if r == nil {
		return len(p), nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	text := r.partial + string(p)
	for {
		idx := strings.IndexByte(text, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(text[:idx], "\r")
		text = text[idx+1:]
		if line != "" {
			r.pushLocked(line)
		}
	}
	// 半行留到下次；但不能无限增长（某些库会一次写很长的非换行内容）。
	if len(text) > 8192 {
		r.pushLocked(text[:8192] + " …")
		text = ""
	}
	r.partial = text
	return len(p), nil
}

func (r *Ring) pushLocked(line string) {
	at := r.now()
	r.lines[r.next] = LogLine{Time: at.Format("15:04:05"), Text: line}
	r.next = (r.next + 1) % len(r.lines)
	if r.next == 0 {
		r.full = true
	}
	if r.sink != nil {
		r.sink.enqueue(at, line)
	}
}

// Snapshot 返回最近 n 行（新的在前）。
func (r *Ring) Snapshot(n int) []LogLine {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	size := r.next
	if r.full {
		size = len(r.lines)
	}
	if n <= 0 || n > size {
		n = size
	}
	out := make([]LogLine, 0, n)
	for i := 0; i < n; i++ {
		idx := (r.next - 1 - i + len(r.lines)*2) % len(r.lines)
		if !r.full && idx >= size {
			break
		}
		line := r.lines[idx]
		if line.Text == "" {
			continue
		}
		out = append(out, line)
	}
	return out
}

// Add 供不经 io.Writer 的路径直接写一行（如业务事件）。
func (r *Ring) Add(text string) {
	if r == nil || text == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pushLocked(text)
}

package panel

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixedRing 建一个时钟被钉在 at 的 Ring，避免测试跨零点抖动。
func fixedRing(t *testing.T, at time.Time, size int) (*Ring, string) {
	t.Helper()
	dir := t.TempDir()
	r := NewRing(size)
	r.now = func() time.Time { return at }
	if err := r.AttachFile(dir, 7, 10); err != nil {
		t.Fatalf("AttachFile: %v", err)
	}
	t.Cleanup(r.Close)
	return r, dir
}

func TestRingFileSinkWritesLines(t *testing.T) {
	at := time.Date(2026, 12, 11, 10, 30, 0, 0, time.Local)
	r, dir := fixedRing(t, at, 10)
	r.Add("第一行")
	r.Add("第二行")
	r.Close()

	raw, err := os.ReadFile(filepath.Join(dir, "app-2026-12-11.log"))
	if err != nil {
		t.Fatalf("读日志文件: %v", err)
	}
	text := string(raw)
	want := []string{
		"2026-12-11 10:30:00 第一行\n",
		"2026-12-11 10:30:00 第二行\n",
	}
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Fatalf("文件内容缺 %q：\n%s", w, text)
		}
	}
	if strings.Index(text, "第一行") > strings.Index(text, "第二行") {
		t.Fatalf("顺序错了：\n%s", text)
	}
}

func TestRingFileSinkRotatesByDay(t *testing.T) {
	day1 := time.Date(2026, 12, 11, 23, 59, 0, 0, time.Local)
	cur := day1
	dir := t.TempDir()
	r := NewRing(10)
	r.now = func() time.Time { return cur }
	if err := r.AttachFile(dir, 7, 10); err != nil {
		t.Fatalf("AttachFile: %v", err)
	}
	defer r.Close()

	r.Add("今天")
	cur = day1.Add(2 * time.Minute) // 跨零点
	r.Add("明天")
	r.Close()

	for _, name := range []string{"app-2026-12-11.log", "app-2026-12-12.log"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("缺文件 %s: %v", name, err)
		}
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "app-2026-12-12.log"))
	if !strings.Contains(string(raw), "明天") || strings.Contains(string(raw), "今天") {
		t.Fatalf("跨天切分错了：%s", raw)
	}
}

func TestRingFileSinkPrunesExpired(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "app-2020-01-01.log")
	if err := os.WriteFile(old, []byte("远古日志\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}

	r := NewRing(10)
	if err := r.AttachFile(dir, 1, 10); err != nil { // 只留 1 天
		t.Fatalf("AttachFile: %v", err)
	}
	defer r.Close()
	r.Add("触发一次切文件 → prune")
	r.Close()

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("过期文件没被删（err=%v）", err)
	}
}

func TestReadDayReturnsTailAndStripsStamp(t *testing.T) {
	at := time.Date(2026, 12, 11, 9, 0, 0, 0, time.Local)
	r, _ := fixedRing(t, at, 10)
	for i := 0; i < 50; i++ {
		r.Add(fmt.Sprintf("line-%02d", i))
	}
	r.Close()

	lines, err := r.ReadDay("2026-12-11", 5)
	if err != nil {
		t.Fatalf("ReadDay: %v", err)
	}
	if len(lines) != 5 {
		t.Fatalf("行数=%d want 5", len(lines))
	}
	if lines[0].Text != "line-45" || lines[4].Text != "line-49" {
		t.Fatalf("尾部窗口错了：%q .. %q", lines[0].Text, lines[4].Text)
	}
	if lines[0].Time != "12-11 09:00:00" {
		t.Fatalf("时间戳没剥干净：%q", lines[0].Time)
	}
}

func TestReadDayRejectsPathTraversal(t *testing.T) {
	at := time.Date(2026, 12, 11, 9, 0, 0, 0, time.Local)
	r, _ := fixedRing(t, at, 10)
	for _, bad := range []string{"../config", "2026-1-1", "2026/12/11", "app-2026-12-11"} {
		if _, err := r.ReadDay(bad, 10); err == nil {
			t.Fatalf("date=%q 应该被拒", bad)
		}
	}
	if _, err := r.ReadDay("2026-12-10", 10); err == nil {
		t.Fatal("不存在的日期应该报错")
	}
}

// 队列满时 enqueue 必须立即返回并计数，绝不能阻塞 log.Printf 的调用方。
func TestLogSinkDropsInsteadOfBlocking(t *testing.T) {
	s := &logSink{
		dir:           t.TempDir(),
		retentionDays: 1,
		maxMB:         1,
		ch:            make(chan logRecord, 2),
		done:          make(chan struct{}),
	}
	start := time.Now()
	for i := 0; i < 100; i++ {
		s.enqueue(time.Now(), "line")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("enqueue 阻塞了 %s", elapsed)
	}
	if got := s.dropped.Load(); got != 98 {
		t.Fatalf("dropped=%d want 98", got)
	}
}

// 未落盘时 ReadDay 要说清原因，而不是返回空列表让用户以为「那天没日志」。
func TestReadDayWithoutSink(t *testing.T) {
	r := NewRing(10)
	if _, err := r.ReadDay("2026-12-11", 10); err == nil {
		t.Fatal("没有 sink 时应报错")
	}
}

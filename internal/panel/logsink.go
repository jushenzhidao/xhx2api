// logsink.go 运行日志落盘。
//
// 面板「日志」页此前只有内存环（500 行）：`docker compose up -d` 是**重建**
// 容器，旧进程的内存环和旧容器的 json.log 一起消失，事后排障只剩 nginx 访问
// 日志可看。这里在 Ring 的写入路径上挂一个按天切分的追加文件，保留策略与
// 请求归档同构（天数 + 总量）。
//
// 写盘走独立 goroutine + 有界 channel：Ring.Write 是 log.Printf 的同步路径，
// 磁盘抖动（fsync 慢、挂载点无响应）绝不能反过来拖住业务请求。队列满时直接
// 丢行——丢日志可接受，阻塞请求不可接受。
//
// 与 reqlog 的裁剪逻辑同构但独立实现：那边是带 schema 的 JSONL 事件流，这边
// 是纯文本行；共用一个包会把两者的保留策略与文件命名绑死，收益不抵耦合成本。
package panel

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	logQueueSize  = 4096
	logFilePrefix = "app-"
	logFileSuffix = ".log"
	// logStampLayout 是落盘行的前缀（比面板的 HH:MM:SS 多一个日期，
	// 文件按天切但可能被合并 grep，单行自解释更省事）。
	logStampLayout = "2006-01-02 15:04:05"
)

type logRecord struct {
	at   time.Time
	line string
}

type logSink struct {
	dir string
	// retentionDays / maxMB 用 atomic 存：面板保存配置后热更新，
	// 不必为改个保留天数重启进程。
	retentionDays int32
	maxMB         int32

	ch      chan logRecord
	done    chan struct{}
	wg      sync.WaitGroup
	once    sync.Once
	dropped atomic.Uint64

	// 以下字段只被写盘 goroutine 访问，无需加锁。
	day  string
	file *os.File
}

// newLogSink 建目录并启动写盘协程。
//
// 只在这里校验目录可建；之后单次写失败一律静默——盘满/只读挂载是运维问题，
// 让日志系统把自己的故障升级成业务故障才是真事故。**不能用 log.Printf 报错**：
// 那会绕回 Ring.Write，在 sink 自己坏掉时形成回环刷屏。
func newLogSink(dir string, retentionDays, maxMB int) (*logSink, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("日志目录为空")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if retentionDays <= 0 {
		retentionDays = 7
	}
	if maxMB <= 0 {
		maxMB = 50
	}
	s := &logSink{
		dir:           dir,
		retentionDays: int32(retentionDays),
		maxMB:         int32(maxMB),
		ch:            make(chan logRecord, logQueueSize),
		done:          make(chan struct{}),
	}
	s.wg.Add(1)
	go s.run()
	return s, nil
}

func (s *logSink) enqueue(at time.Time, line string) {
	select {
	case s.ch <- logRecord{at: at, line: line}:
	default:
		// 写盘跟不上：丢这一行并计数。宁可少一行日志，不可让 log.Printf 阻塞。
		s.dropped.Add(1)
	}
}

func (s *logSink) setRetention(days, maxMB int) {
	if days > 0 {
		atomic.StoreInt32(&s.retentionDays, int32(days))
	}
	if maxMB > 0 {
		atomic.StoreInt32(&s.maxMB, int32(maxMB))
	}
}

// close 通知写盘协程排空队列后退出。可重复调用。
func (s *logSink) close() {
	s.once.Do(func() { close(s.done) })
	s.wg.Wait()
}

func (s *logSink) run() {
	defer s.wg.Done()
	for {
		select {
		case rec := <-s.ch:
			s.write(rec)
		case <-s.done:
			// 排空后再退：Close 之前的日志不该丢。
			for {
				select {
				case rec := <-s.ch:
					s.write(rec)
				default:
					s.closeFile()
					return
				}
			}
		}
	}
}

func (s *logSink) write(rec logRecord) {
	day := rec.at.Format("2006-01-02")
	if day != s.day {
		s.closeFile()
		if err := os.MkdirAll(s.dir, 0o700); err != nil {
			return
		}
		f, err := os.OpenFile(filepath.Join(s.dir, logFilePrefix+day+logFileSuffix),
			os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		s.file, s.day = f, day
		s.prune()
	}
	if s.file == nil {
		return
	}
	_, _ = s.file.WriteString(rec.at.Format(logStampLayout) + " " + rec.line + "\n")
}

func (s *logSink) closeFile() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	s.day = ""
}

// prune 清理过期与超量文件（只由写盘协程调用，无需加锁）。
func (s *logSink) prune() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	type fileInfo struct {
		path string
		mod  time.Time
		size int64
	}
	files := make([]fileInfo, 0, len(entries))
	var total int64
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, logFilePrefix) || !strings.HasSuffix(name, logFileSuffix) {
			continue
		}
		info, ierr := entry.Info()
		if ierr != nil {
			continue
		}
		files = append(files, fileInfo{filepath.Join(s.dir, name), info.ModTime(), info.Size()})
		total += info.Size()
	}
	days := atomic.LoadInt32(&s.retentionDays)
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	for _, f := range files {
		if f.mod.Before(cutoff) {
			if err := os.Remove(f.path); err == nil {
				total -= f.size
			}
		}
	}
	maxBytes := int64(atomic.LoadInt32(&s.maxMB)) << 20
	if total <= maxBytes {
		return
	}
	// 超量：从最旧的开始删，但绝不删正在写的当天文件——删了只是丢掉目录项，
	// fd 仍指向孤儿 inode，之后的日志全部写进虚空（Linux 上不会报错，更难查）。
	cur := ""
	if s.day != "" {
		cur = filepath.Join(s.dir, logFilePrefix+s.day+logFileSuffix)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for _, f := range files {
		if total <= maxBytes {
			break
		}
		if f.path == cur {
			continue
		}
		if err := os.Remove(f.path); err == nil {
			total -= f.size
		}
	}
}

var dayPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// readDay 读某一天的历史日志，返回最后 limit 行。
//
// date 只接受 YYYY-MM-DD：拼路径前必须挡住 `../`，否则这就是一个任意文件
// 读取接口（面板接口带鉴权，但鉴权不该是路径穿越的唯一防线）。
func (s *logSink) readDay(date string, limit int) ([]LogLine, error) {
	if !dayPattern.MatchString(date) {
		return nil, fmt.Errorf("日期格式应为 YYYY-MM-DD")
	}
	f, err := os.Open(filepath.Join(s.dir, logFilePrefix+date+logFileSuffix))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%s 没有日志文件", date)
		}
		return nil, err
	}
	defer f.Close()
	if limit <= 0 {
		limit = 200
	}
	// 只保留尾部 limit 行：文件可能几 MB，没必要全进内存再截断。
	tail := make([]LogLine, 0, limit)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		raw := strings.TrimRight(sc.Text(), "\r")
		if raw == "" {
			continue
		}
		line := LogLine{Text: raw}
		// 落盘行是「2006-01-02 15:04:05 正文」；Time 只留「12-11 17:12:25」，
		// 跨天查看时比纯 HH:MM:SS 少一次心算。
		if len(raw) > len(logStampLayout)+1 && raw[4] == '-' && raw[7] == '-' && raw[10] == ' ' && raw[13] == ':' {
			line.Time = raw[5 : len(logStampLayout)]
			line.Text = raw[len(logStampLayout)+1:]
		}
		if len(tail) == cap(tail) {
			copy(tail, tail[1:])
			tail = tail[:len(tail)-1]
		}
		tail = append(tail, line)
	}
	return tail, sc.Err()
}

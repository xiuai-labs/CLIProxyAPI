package usage

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
)

// 存储的三个尺度。**内存窗口 < 文件保留期**是有意的：页面只查最近一周，
// 更早的留在文件里给人 grep —— 全塞进内存的话，一个月的量会顶到容器的 mem_limit。
const (
	memoryWindow   = 7 * 24 * time.Hour
	memoryCapRows  = 300_000 // 窗口内的硬上限，按每行 ~0.5KB 算约 150MB，在 GOMEMLIMIT 600MiB 以内
	fileRetention  = 30 * 24 * time.Hour
	writeQueueSize = 4096
	pageSizeLimit  = 200
	filePrefix     = "usage-"
	fileSuffix     = ".jsonl"
)

// Store 是内存里的最近窗口 + 按天一份的 JSONL 文件。
//
// 写入走一条异步通道：用量插件跑在请求的收尾路径上，这里慢一拍不该拖慢请求。
// 通道满了就丢并计数 —— 丢一行明细比让请求等磁盘划算，而丢了多少会打日志。
type Store struct {
	dir       string
	memoryCap int
	now       func() time.Time

	mu   sync.RWMutex
	rows []Row // 按 TS 升序

	writes  chan Row
	done    chan struct{}
	dropped atomic.Int64
}

func newStore(dir string) *Store {
	return &Store{dir: dir, memoryCap: memoryCapRows, now: time.Now}
}

// Filter 的每个字段为空 = 不筛。From 含、To 不含，毫秒。Failed 是 "" / "1" / "0"。
type Filter struct {
	From, To   int64
	Account    string
	Model      string // 同时匹配请求名与发给上游的名
	ModelCheck string
	Failed     string
	Endpoint   string
}

func (f Filter) match(r Row) bool {
	switch {
	case f.From > 0 && r.TS < f.From,
		f.To > 0 && r.TS >= f.To,
		f.Account != "" && r.Account != f.Account,
		f.Model != "" && r.Alias != f.Model && r.Model != f.Model,
		f.ModelCheck != "" && r.ModelCheck != f.ModelCheck,
		f.Failed == "1" && !r.Failed,
		f.Failed == "0" && r.Failed,
		f.Endpoint != "" && r.Endpoint != f.Endpoint:
		return false
	}
	return true
}

// Add 收一行：进内存，并交给写盘协程（未启动时只进内存，测试用）。
func (s *Store) Add(r Row) {
	s.mu.Lock()
	s.rows = append(s.rows, r)
	if over := len(s.rows) - s.memoryCap; over > 0 {
		s.rows = append([]Row(nil), s.rows[over:]...)
	}
	s.mu.Unlock()

	if s.writes == nil {
		return
	}
	select {
	case s.writes <- r:
	default:
		s.dropped.Add(1)
	}
}

// Query 返回最新在前的一页，以及筛选后的总数。
func (s *Store) Query(f Filter, page, pageSize int) ([]Row, int) {
	pageSize = min(max(pageSize, 1), pageSizeLimit)
	skip := (max(page, 1) - 1) * pageSize
	out := make([]Row, 0, pageSize)
	total := 0
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := len(s.rows) - 1; i >= 0; i-- {
		if !f.match(s.rows[i]) {
			continue
		}
		if total >= skip && len(out) < pageSize {
			out = append(out, s.rows[i])
		}
		total++
	}
	return out, total
}

// Stats 是页面顶部那几张汇总卡。
type Stats struct {
	Requests            int   `json:"requests"`
	Failed              int   `json:"failed"`
	Mismatch            int   `json:"mismatch"`
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	CacheReadTokens     int64 `json:"cache_read_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens"`
	TotalTokens         int64 `json:"total_tokens"`
	AvgLatencyMs        int64 `json:"avg_latency_ms"`
	AvgTTFTMs           int64 `json:"avg_ttft_ms"`
}

func (s *Store) Stats(f Filter) Stats {
	var st Stats
	var latency, ttft, ttftCount int64
	s.mu.RLock()
	for _, r := range s.rows {
		if !f.match(r) {
			continue
		}
		st.Requests++
		if r.Failed {
			st.Failed++
		}
		if r.ModelCheck == ModelMismatch {
			st.Mismatch++
		}
		st.InputTokens += r.InputTokens
		st.OutputTokens += r.OutputTokens
		st.CacheReadTokens += r.CacheReadTokens
		st.CacheCreationTokens += r.CacheCreationTokens
		st.TotalTokens += r.TotalTokens
		latency += r.LatencyMs
		// 非流式请求没有首字时刻（0），算进平均值会把它拉低成一个没有意义的数。
		if r.TTFTMs > 0 {
			ttft += r.TTFTMs
			ttftCount++
		}
	}
	s.mu.RUnlock()
	if st.Requests > 0 {
		st.AvgLatencyMs = latency / int64(st.Requests)
	}
	if ttftCount > 0 {
		st.AvgTTFTMs = ttft / ttftCount
	}
	return st
}

// Options 是筛选下拉的候选值：窗口内出现过的号、模型与端点。
type Options struct {
	Accounts  []string `json:"accounts"`
	Models    []string `json:"models"`
	Endpoints []string `json:"endpoints"`
}

func (s *Store) Options() Options {
	accounts, models, endpoints := map[string]bool{}, map[string]bool{}, map[string]bool{}
	s.mu.RLock()
	for _, r := range s.rows {
		accounts[r.Account] = true
		models[r.Alias] = true
		endpoints[r.Endpoint] = true
	}
	s.mu.RUnlock()
	return Options{Accounts: sortedKeys(accounts), Models: sortedKeys(models), Endpoints: sortedKeys(endpoints)}
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		if k != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// ---- 落盘 ----

func fileFor(dir string, ts int64) string {
	day := time.UnixMilli(ts).UTC().Format("2006-01-02")
	return filepath.Join(dir, filePrefix+day+fileSuffix)
}

// dayOf 从文件名取日期；认不出的文件返回 false，一律不碰（目录里别人的东西）。
func dayOf(name string) (time.Time, bool) {
	base := filepath.Base(name)
	if !strings.HasPrefix(base, filePrefix) || !strings.HasSuffix(base, fileSuffix) {
		return time.Time{}, false
	}
	day, err := time.Parse("2006-01-02", strings.TrimSuffix(strings.TrimPrefix(base, filePrefix), fileSuffix))
	return day, err == nil
}

// load 读回内存窗口里的文件。一行坏数据只跳过那一行 —— 进程在写到一半时被杀，
// 最后一行是半截是常态，不能因此把整天的数据丢掉。
func (s *Store) load() {
	files, _ := filepath.Glob(filepath.Join(s.dir, filePrefix+"*"+fileSuffix))
	cutoff := s.now().Add(-memoryWindow)
	var rows []Row
	bad := 0
	for _, name := range files {
		day, ok := dayOf(name)
		if !ok || day.Add(24*time.Hour).Before(cutoff) {
			continue
		}
		f, err := os.Open(name)
		if err != nil {
			log.WithError(err).WithField("file", name).Warn("xiu usage: 读不了明细文件")
			continue
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			var r Row
			if json.Unmarshal(scanner.Bytes(), &r) != nil || r.TS == 0 {
				bad++
				continue
			}
			if r.TS >= cutoff.UnixMilli() {
				rows = append(rows, r)
			}
		}
		_ = f.Close()
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].TS < rows[j].TS })
	if over := len(rows) - s.memoryCap; over > 0 {
		rows = rows[over:]
	}
	s.mu.Lock()
	s.rows = rows
	s.mu.Unlock()
	log.WithFields(log.Fields{"rows": len(rows), "skipped": bad, "dir": s.dir}).Info("xiu usage: 明细已载入")
}

// prune 收掉内存窗口外的行，删掉保留期外的文件。
func (s *Store) prune() {
	now := s.now()
	cutoff := now.Add(-memoryWindow).UnixMilli()
	s.mu.Lock()
	i := sort.Search(len(s.rows), func(i int) bool { return s.rows[i].TS >= cutoff })
	if i > 0 {
		s.rows = append([]Row(nil), s.rows[i:]...)
	}
	s.mu.Unlock()

	files, _ := filepath.Glob(filepath.Join(s.dir, filePrefix+"*"+fileSuffix))
	for _, name := range files {
		if day, ok := dayOf(name); ok && day.Add(24*time.Hour).Before(now.Add(-fileRetention)) {
			if err := os.Remove(name); err != nil {
				log.WithError(err).WithField("file", name).Warn("xiu usage: 删不掉过期明细")
			}
		}
	}
}

// start 起写盘协程。close 等它把通道里剩下的写完。
func (s *Store) start() {
	s.writes = make(chan Row, writeQueueSize)
	s.done = make(chan struct{})
	go s.writeLoop()
}

func (s *Store) close() {
	if s.writes == nil {
		return
	}
	close(s.writes)
	<-s.done
}

func (s *Store) writeLoop() {
	defer close(s.done)
	var (
		file    *os.File
		writer  *bufio.Writer
		current string
	)
	closeFile := func() {
		if file != nil {
			_ = writer.Flush()
			_ = file.Close()
			file, writer, current = nil, nil, ""
		}
	}
	defer closeFile()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		log.WithError(err).WithField("dir", s.dir).Error("xiu usage: 建不了明细目录，只记内存")
	}
	for r := range s.writes {
		name := fileFor(s.dir, r.TS)
		if name != current {
			closeFile()
			f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				log.WithError(err).WithField("file", name).Error("xiu usage: 打不开明细文件，这一行只记内存")
				continue
			}
			file, writer, current = f, bufio.NewWriter(f), name
		}
		line, _ := json.Marshal(r)
		_, _ = writer.Write(append(line, '\n'))
		// 通道里暂时没有了才刷盘：高峰时攒一批一起写，平时每行都及时落盘。
		if len(s.writes) == 0 {
			if err := writer.Flush(); err != nil {
				log.WithError(err).Error("xiu usage: 写明细失败")
			}
		}
	}
}

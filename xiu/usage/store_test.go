package usage

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

var base = time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)

func row(minutes int, account, model, served string, failed bool) Row {
	return Row{
		TS: base.Add(time.Duration(minutes) * time.Minute).UnixMilli(), Account: account,
		Alias: model, Model: model, ServedModel: served, ModelCheck: modelCheck(model, served),
		Endpoint: "/v1/responses", Failed: failed, InputTokens: 100, OutputTokens: 10,
		CacheReadTokens: 40, TotalTokens: 110, LatencyMs: 1000, TTFTMs: 200,
	}
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s := newStore(t.TempDir())
	s.now = func() time.Time { return base.Add(time.Hour) }
	return s
}

func seed(s *Store) {
	s.Add(row(0, "a", "gpt-6-astra", "gpt-6-astra", false))
	s.Add(row(1, "b", "gpt-6-astra", "gpt-5.6-luna", false))
	s.Add(row(2, "b", "gpt-5.5", "gpt-5.5", true))
}

func TestQueryNewestFirstAndPaged(t *testing.T) {
	s := newTestStore(t)
	seed(s)
	rows, total := s.Query(Filter{}, 1, 2)
	if total != 3 || len(rows) != 2 || rows[0].Alias != "gpt-5.5" || rows[1].Account != "b" {
		t.Fatalf("total=%d rows=%+v", total, rows)
	}
	rows, _ = s.Query(Filter{}, 2, 2)
	if len(rows) != 1 || rows[0].Account != "a" {
		t.Fatalf("page 2 = %+v", rows)
	}
}

func TestQueryFilters(t *testing.T) {
	s := newTestStore(t)
	seed(s)
	cases := []struct {
		name   string
		filter Filter
		want   int
	}{
		{"号", Filter{Account: "b"}, 2},
		{"模型", Filter{Model: "gpt-6-astra"}, 2},
		{"只看被换", Filter{ModelCheck: ModelMismatch}, 1},
		{"只看失败", Filter{Failed: "1"}, 1},
		{"只看成功", Filter{Failed: "0"}, 2},
		{"时间下界", Filter{From: base.Add(time.Minute).UnixMilli()}, 2},
		{"时间上界是开区间", Filter{To: base.Add(time.Minute).UnixMilli()}, 1},
		{"组合", Filter{Account: "b", Model: "gpt-6-astra"}, 1},
	}
	for _, c := range cases {
		if _, total := s.Query(c.filter, 1, 50); total != c.want {
			t.Errorf("%s: total=%d want %d", c.name, total, c.want)
		}
	}
}

func TestStats(t *testing.T) {
	s := newTestStore(t)
	seed(s)
	st := s.Stats(Filter{})
	if st.Requests != 3 || st.Failed != 1 || st.Mismatch != 1 || st.InputTokens != 300 ||
		st.CacheReadTokens != 120 || st.AvgLatencyMs != 1000 || st.AvgTTFTMs != 200 {
		t.Fatalf("stats = %+v", st)
	}
	if empty := s.Stats(Filter{Account: "nobody"}); empty.Requests != 0 || empty.AvgLatencyMs != 0 {
		t.Fatalf("empty stats = %+v", empty)
	}
}

func TestOptions(t *testing.T) {
	s := newTestStore(t)
	seed(s)
	o := s.Options()
	if len(o.Accounts) != 2 || o.Accounts[0] != "a" || len(o.Models) != 2 || o.Models[0] != "gpt-5.5" {
		t.Fatalf("options = %+v", o)
	}
}

// 落盘再读回来：重启之后页面上的数据还在，这是选 JSONL 而不是纯内存的全部理由。
func TestPersistAndLoad(t *testing.T) {
	dir := t.TempDir()
	s := newStore(dir)
	s.now = func() time.Time { return base.Add(time.Hour) }
	s.start()
	seed(s)
	s.close()

	files, _ := filepath.Glob(filepath.Join(dir, "usage-*.jsonl"))
	if len(files) != 1 || filepath.Base(files[0]) != "usage-2026-09-21.jsonl" {
		t.Fatalf("files = %v", files)
	}
	// 一行坏数据不能让整份文件读不回来。
	f, _ := os.OpenFile(files[0], os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString("{broken\n")
	_ = f.Close()

	again := newStore(dir)
	again.now = s.now
	again.load()
	if _, total := again.Query(Filter{}, 1, 50); total != 3 {
		t.Fatalf("reloaded total = %d", total)
	}
	if rows, _ := again.Query(Filter{}, 1, 1); rows[0].Alias != "gpt-5.5" {
		t.Fatalf("reload order = %+v", rows)
	}
}

func TestMemoryWindowAndCap(t *testing.T) {
	s := newTestStore(t)
	s.memoryCap = 2
	seed(s)
	if _, total := s.Query(Filter{}, 1, 50); total != 2 {
		t.Fatalf("cap: total = %d", total)
	}

	s = newTestStore(t)
	seed(s)
	s.now = func() time.Time { return base.Add(memoryWindow).Add(90 * time.Second) }
	s.prune()
	if _, total := s.Query(Filter{}, 1, 50); total != 1 {
		t.Fatalf("window: total = %d", total)
	}
}

// 文件按保留天数删，内存窗口之外、保留期之内的文件留着（给人 grep）。
func TestPruneFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"usage-2026-08-01.jsonl", "usage-2026-09-01.jsonl", "notes.txt"} {
		_ = os.WriteFile(filepath.Join(dir, name), []byte("\n"), 0o600)
	}
	s := newStore(dir)
	s.now = func() time.Time { return base }
	s.prune()
	left, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(left) != 2 {
		t.Fatalf("left = %v", left)
	}
}

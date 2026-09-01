package usage

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

const testSecret = "s3cret"

func newTestEngine(t *testing.T) (*gin.Engine, *handler) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	s := newTestStore(t)
	seed(s)
	h := newHandler(s, testSecret)
	h.now = func() time.Time { return base }
	engine := gin.New()
	engine.Use(h.middleware())
	engine.GET("/v1/models", func(c *gin.Context) { c.String(http.StatusOK, "upstream") })
	return engine, h
}

func do(engine *gin.Engine, path, key, ip string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = "127.0.0.1:5555"
	if ip != "" {
		req.Header.Set("X-Real-IP", ip)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	return w
}

// 中间件挂在全局：不属于它的请求必须原样放过去，一个字节都不能动。
func TestPassThrough(t *testing.T) {
	engine, _ := newTestEngine(t)
	if w := do(engine, "/v1/models", "", ""); w.Code != 200 || w.Body.String() != "upstream" {
		t.Fatalf("pass-through = %d %q", w.Code, w.Body.String())
	}
	// 前缀相同但不是这个路径的，也不归它。
	if w := do(engine, "/xiu/usagex", "", ""); w.Code != 404 {
		t.Fatalf("/xiu/usagex = %d", w.Code)
	}
}

func TestPageIsPublicAPIIsNot(t *testing.T) {
	engine, _ := newTestEngine(t)
	for _, path := range []string{"/xiu/usage", "/xiu/usage/"} {
		if w := do(engine, path, "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "<html") {
			t.Fatalf("%s = %d", path, w.Code)
		}
	}
	if w := do(engine, "/xiu/usage/api/records", "", ""); w.Code != 401 {
		t.Fatalf("no key = %d", w.Code)
	}
	if w := do(engine, "/xiu/usage/api/records", "wrong", ""); w.Code != 401 {
		t.Fatalf("wrong key = %d", w.Code)
	}
	if w := do(engine, "/xiu/usage/api/nope", testSecret, ""); w.Code != 404 {
		t.Fatalf("unknown api = %d", w.Code)
	}
}

func TestRecordsAPI(t *testing.T) {
	engine, _ := newTestEngine(t)
	w := do(engine, "/xiu/usage/api/records?account=b&page=1&page_size=10", testSecret, "")
	var body struct {
		Items []Row `json:"items"`
		Total int   `json:"total"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Total != 2 || len(body.Items) != 2 {
		t.Fatalf("records = %d %s", w.Code, w.Body.String())
	}
	w = do(engine, "/xiu/usage/api/records?model_check=mismatch", testSecret, "")
	if !strings.Contains(w.Body.String(), `"served_model":"gpt-5.6-luna"`) || !strings.Contains(w.Body.String(), `"total":1`) {
		t.Fatalf("mismatch filter = %s", w.Body.String())
	}
}

func TestStatsAndOptionsAPI(t *testing.T) {
	engine, _ := newTestEngine(t)
	if w := do(engine, "/xiu/usage/api/stats", testSecret, ""); !strings.Contains(w.Body.String(), `"requests":3`) {
		t.Fatalf("stats = %s", w.Body.String())
	}
	if w := do(engine, "/xiu/usage/api/options", testSecret, ""); !strings.Contains(w.Body.String(), `"accounts":["a","b"]`) {
		t.Fatalf("options = %s", w.Body.String())
	}
}

// 防爆破：同一个真实 IP 连错 5 次就锁 30 分钟，锁着的时候对的密钥也不认；
// 别的 IP 不受牵连（经过 nginx 时认 X-Real-IP，否则全世界共用一个 127.0.0.1）。
func TestBruteForceLockout(t *testing.T) {
	engine, h := newTestEngine(t)
	for i := 0; i < maxFailures; i++ {
		if w := do(engine, "/xiu/usage/api/stats", "wrong", "1.2.3.4"); w.Code != 401 {
			t.Fatalf("attempt %d = %d", i, w.Code)
		}
	}
	if w := do(engine, "/xiu/usage/api/stats", testSecret, "1.2.3.4"); w.Code != 429 {
		t.Fatalf("locked = %d", w.Code)
	}
	if w := do(engine, "/xiu/usage/api/stats", testSecret, "5.6.7.8"); w.Code != 200 {
		t.Fatalf("other ip = %d", w.Code)
	}
	h.now = func() time.Time { return base.Add(lockout + time.Second) }
	if w := do(engine, "/xiu/usage/api/stats", testSecret, "1.2.3.4"); w.Code != 200 {
		t.Fatalf("after lockout = %d", w.Code)
	}
}

// 不经过 nginx 的请求（连接地址不是回环）不认 X-Real-IP：否则换个头就绕过了锁。
func TestClientIPTrustsHeaderOnlyFromLoopback(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.9:1234"
	req.Header.Set("X-Real-IP", "1.2.3.4")
	if got := clientIP(req); got != "10.0.0.9" {
		t.Fatalf("clientIP = %q", got)
	}
	req.RemoteAddr = "127.0.0.1:1234"
	if got := clientIP(req); got != "1.2.3.4" {
		t.Fatalf("clientIP via nginx = %q", got)
	}
}

func TestParseFilter(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/?from=10&to=abc&account=a&model_check=mismatch&failed=1", nil)
	f := parseFilter(req.URL.Query())
	if f.From != 10 || f.To != 0 || f.Account != "a" || f.ModelCheck != "mismatch" || f.Failed != "1" {
		t.Fatalf("filter = %+v", f)
	}
}

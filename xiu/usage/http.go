package usage

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/api"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

// 公网上唯一的入口是 cliproxy.xiu.ai 的这个前缀（xiu-router 的 nginx 白名单放行它）。
const prefix = "/xiu/usage"

// 防爆破，口径抄 CPA 管理面板：同一个 IP 连错 5 次封 30 分钟。
// 这个页面用的是同一把管理密钥，它不该成为那把密钥的一个不设防的试错口。
const (
	maxFailures = 5
	lockout     = 30 * time.Minute
)

//go:embed page.html
var page []byte

type attempt struct {
	failures    int
	lockedUntil time.Time
}

type handler struct {
	store  *Store
	secret string
	now    func() time.Time

	mu       sync.Mutex
	attempts map[string]*attempt
}

func newHandler(store *Store, secret string) *handler {
	return &handler{store: store, secret: secret, now: time.Now, attempts: map[string]*attempt{}}
}

// clientIP 只在连接来自本机回环时才信 X-Real-IP：那说明请求经过了同机的 nginx，
// 头是 nginx 写的（它已按 CF 的段还原过真实 IP）。直连时信它，换个头就绕过了锁。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" {
			return real
		}
	}
	return host
}

// authorize 返回 0 表示放行，否则是该回的状态码。
func (h *handler) authorize(r *http.Request) int {
	ip := clientIP(r)
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.attempts[ip]
	if a != nil && now.Before(a.lockedUntil) {
		return http.StatusTooManyRequests
	}
	key := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if key != "" && subtle.ConstantTimeCompare([]byte(key), []byte(h.secret)) == 1 {
		delete(h.attempts, ip)
		return 0
	}
	if a == nil || now.After(a.lockedUntil) && a.failures >= maxFailures {
		a = &attempt{}
		h.attempts[ip] = a
	}
	a.failures++
	if a.failures >= maxFailures {
		a.lockedUntil = now.Add(lockout)
		log.WithField("ip", ip).Warn("xiu usage: 管理密钥连错多次，锁定该 IP")
	}
	return http.StatusUnauthorized
}

func parseFilter(q url.Values) Filter {
	number := func(key string) int64 {
		n, _ := strconv.ParseInt(q.Get(key), 10, 64)
		return n
	}
	return Filter{
		From: number("from"), To: number("to"),
		Account: q.Get("account"), Model: q.Get("model"), ModelCheck: q.Get("model_check"),
		Failed: q.Get("failed"), Endpoint: q.Get("endpoint"),
	}
}

// middleware 只认 prefix 下的请求，其余原样放行。
// 用中间件而不是路由配置器：上游的 WithRouterConfigurator 是覆盖式的（只存一个），
// 哪天上游自己也用它，两边会静默顶掉一个；中间件是追加式的，能与任何人共存。
func (h *handler) middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		if path != prefix && !strings.HasPrefix(path, prefix+"/") {
			c.Next()
			return
		}
		defer c.Abort()
		if c.Request.Method != http.MethodGet {
			c.Status(http.StatusMethodNotAllowed)
			return
		}
		rest := strings.TrimPrefix(path, prefix)
		if rest == "" || rest == "/" {
			c.Header("Cache-Control", "no-store")
			c.Data(http.StatusOK, "text/html; charset=utf-8", page)
			return
		}
		if code := h.authorize(c.Request); code != 0 {
			c.JSON(code, gin.H{"error": http.StatusText(code)})
			return
		}
		q := c.Request.URL.Query()
		switch rest {
		case "/api/records":
			pageNumber, _ := strconv.Atoi(q.Get("page"))
			pageSize, _ := strconv.Atoi(q.Get("page_size"))
			items, total := h.store.Query(parseFilter(q), pageNumber, pageSize)
			c.JSON(http.StatusOK, gin.H{"items": items, "total": total})
		case "/api/stats":
			c.JSON(http.StatusOK, h.store.Stats(parseFilter(q)))
		case "/api/options":
			c.JSON(http.StatusOK, h.store.Options())
		default:
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		}
	}
}

type plugin struct{ store *Store }

func (p plugin) HandleUsage(ctx context.Context, record coreusage.Record) {
	p.store.Add(rowFromRecord(ctx, record))
}

// ServerOption 启动明细采集并交出挂载页面的中间件。由 internal/cmd/xiu_usage.go 调用。
//
// **管理密钥只认环境变量 MANAGEMENT_PASSWORD**（xiu-router 就是这么配的）：
// config.yaml 里那份是 bcrypt 过的，拿不到明文比对。没配就整个不开 ——
// 不记也不挂页面，并在日志里说清楚，而不是挂一个谁都进不去的页面。
func ServerOption() []api.ServerOption {
	secret := strings.TrimSpace(os.Getenv("MANAGEMENT_PASSWORD"))
	if secret == "" {
		log.Info("xiu usage: 未设 MANAGEMENT_PASSWORD，请求明细页不启用")
		return nil
	}
	dir := strings.TrimSpace(os.Getenv("XIU_USAGE_DIR"))
	if dir == "" {
		dir = "logs/xiu-usage" // 相对工作目录 /CLIProxyAPI，落在 compose 挂出来的 logs 下
	}
	store := newStore(dir)
	store.load()
	store.start()
	coreusage.RegisterPlugin(plugin{store: store})
	go func() {
		for range time.Tick(time.Hour) {
			store.prune()
			if n := store.dropped.Swap(0); n > 0 {
				log.WithField("dropped", n).Warn("xiu usage: 写盘队列满，丢了一些明细（内存里仍有）")
			}
		}
	}()
	log.WithField("dir", dir).Info("xiu usage: 请求明细页已启用 " + prefix)
	return []api.ServerOption{api.WithMiddleware(newHandler(store, secret).middleware())}
}

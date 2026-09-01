// Package usage 是 xiu 的请求明细页：每个请求一行，重点标出「上游换了模型」。
//
// 为什么在 fork 里：上游面板没有逐请求视图，而上游给外部的出口（/usage-queue）是个
// 取走即删的单消费者队列。在进程里注册一个用量插件，拿到的是同一份 Record，
// 且不和任何人抢那个队列。
//
// 挂载只有一处：internal/cmd/xiu_usage.go 交出一个 WithMiddleware 选项（追加式，
// 与上游或别人的中间件共存），由 internal/cmd/run.go 的一行接上。其余都在这个目录。
package usage

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

// 模型一致性的三种结论。
const (
	ModelSame     = ""
	ModelVariant  = "variant"  // 只差日期快照后缀之类，上游自己也不算换模型
	ModelMismatch = "mismatch" // 上游换了模型
)

const failBodyLimit = 500

// Row 是一条请求明细。JSON 形状同时是 JSONL 文件的行格式与接口的出参 ——
// 两处用同一个结构体，改字段不会只改到一边。
//
// **不含下游 api_key 与上游响应头**：前者是 new-api 调 CPA 的那把 key，后者可能带
// 对端的会话标识。明细文件落在日志目录、不受任何访问控制，多存一份就是多一个失窃面。
type Row struct {
	TS                  int64  `json:"ts"` // 毫秒，UTC
	RequestID           string `json:"request_id"`
	Provider            string `json:"provider"`
	AuthIndex           string `json:"auth_index"`
	Account             string `json:"account"` // 入库那一刻的号名快照：号删了之后序号就对不上名字了
	Alias               string `json:"alias"`   // 客户端请求的模型名
	Model               string `json:"model"`   // 发给上游的模型名（别名映射之后）
	ServedModel         string `json:"served_model"`
	ModelCheck          string `json:"model_check"`
	Endpoint            string `json:"endpoint"`
	Stream              bool   `json:"stream"`
	Failed              bool   `json:"failed"`
	StatusCode          int    `json:"status_code"`
	FailBody            string `json:"fail_body,omitempty"`
	InputTokens         int64  `json:"input_tokens"`
	OutputTokens        int64  `json:"output_tokens"`
	ReasoningTokens     int64  `json:"reasoning_tokens"`
	CacheReadTokens     int64  `json:"cache_read_tokens"`
	CacheCreationTokens int64  `json:"cache_creation_tokens"`
	TotalTokens         int64  `json:"total_tokens"`
	LatencyMs           int64  `json:"latency_ms"`
	TTFTMs              int64  `json:"ttft_ms"`
	ReasoningEffort     string `json:"reasoning_effort,omitempty"`
	ServiceTier         string `json:"service_tier,omitempty"`
	ClientIP            string `json:"client_ip,omitempty"`
	UserAgent           string `json:"user_agent,omitempty"`
}

// modelCheck 判「上游有没有换模型」。**判据用上游自己那一份**（helps.IsModelSubstituted，
// 它打 warn 日志用的也是它），不另写一套：两套判据迟早对不上，页面与日志会各说各话。
// 这里只多分出一档「变体」：名字不同但上游不认为是换了（日期快照名之类）。
func modelCheck(requested, served string) string {
	want := strings.ToLower(strings.TrimSpace(requested))
	got := strings.ToLower(strings.TrimSpace(served))
	if got == "" || want == "" || want == got {
		return ModelSame
	}
	if helps.IsModelSubstituted(want, got) {
		return ModelMismatch
	}
	return ModelVariant
}

// rowFromRecord 把一条用量记录折成一行。失败判定与状态码兜底与上游队列插件
// （internal/redisqueue/plugin.go 的 resolveSuccess / resolveFail）同一口径：
// 同一个请求在两边报出不同的成败，比哪一边错了都难查。
func rowFromRecord(ctx context.Context, record coreusage.Record) Row {
	at := record.RequestedAt
	if at.IsZero() {
		at = time.Now()
	}
	model := strings.TrimSpace(record.Model)
	alias := strings.TrimSpace(record.Alias)
	if alias == "" {
		alias = model
	}
	served := strings.TrimSpace(record.ResponseModel)
	detail := coreusage.EnsureTokenBreakdownForProvider(record.Detail, record.Provider, record.ExecutorType)
	meta := internallogging.GetClientRequestMetadata(ctx)

	status := internallogging.GetResponseStatus(ctx)
	failed := record.Failed || status >= 400
	code := 200
	body := ""
	if failed {
		code = record.Fail.StatusCode
		if code <= 0 {
			code = status
		}
		if code <= 0 {
			code = 500
		}
		body = strings.TrimSpace(record.Fail.Body)
		if len(body) > failBodyLimit {
			body = body[:failBodyLimit]
		}
	}

	account := strings.TrimSpace(record.AuthID)
	if account != "" {
		account = filepath.Base(account)
	}
	userAgent := meta.UserAgent
	if len(userAgent) > 300 {
		userAgent = userAgent[:300]
	}

	return Row{
		TS:                  at.UnixMilli(),
		RequestID:           internallogging.GetRequestID(ctx),
		Provider:            strings.TrimSpace(record.Provider),
		AuthIndex:           strings.TrimSpace(record.AuthIndex),
		Account:             account,
		Alias:               alias,
		Model:               model,
		ServedModel:         served,
		ModelCheck:          modelCheck(model, served),
		Endpoint:            strings.TrimSpace(internallogging.GetEndpoint(ctx)),
		Stream:              record.Stream || coreusage.StreamFromContext(ctx),
		Failed:              failed,
		StatusCode:          code,
		FailBody:            body,
		InputTokens:         detail.InputTokens,
		OutputTokens:        detail.OutputTokens,
		ReasoningTokens:     detail.ReasoningTokens,
		CacheReadTokens:     detail.CacheReadTokens,
		CacheCreationTokens: detail.CacheCreationTokens,
		TotalTokens:         detail.TotalTokens,
		LatencyMs:           record.Latency.Milliseconds(),
		TTFTMs:              record.TTFT.Milliseconds(),
		ReasoningEffort:     strings.TrimSpace(record.ReasoningEffort),
		ServiceTier:         strings.TrimSpace(record.ServiceTier),
		ClientIP:            meta.ClientIP,
		UserAgent:           userAgent,
	}
}

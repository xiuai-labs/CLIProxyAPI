package usage

import (
	"context"
	"strings"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

func TestModelCheck(t *testing.T) {
	cases := []struct {
		requested, served, want string
	}{
		{"gpt-5.5", "gpt-5.5", ModelSame},
		{"gpt-5.5", "", ModelSame}, // 上游没报 = 没有证据，不报警
		{"gpt-6-astra", "gpt-5.6-luna", ModelMismatch},
		{"gpt-5.4", "gpt-5.4-2026-03-05", ModelVariant},
		{"gpt-5.4", "gpt-5.4-mini", ModelMismatch}, // 前缀相同的另一个模型不能被放过
		{"GPT-5.5", "gpt-5.5", ModelSame},
	}
	for _, c := range cases {
		if got := modelCheck(c.requested, c.served); got != c.want {
			t.Errorf("modelCheck(%q, %q) = %q, want %q", c.requested, c.served, got, c.want)
		}
	}
}

func TestRowFromRecord(t *testing.T) {
	ctx := internallogging.WithEndpoint(context.Background(), "/v1/responses")
	at := time.Date(2026, 9, 21, 6, 8, 50, 0, time.UTC)
	row := rowFromRecord(ctx, coreusage.Record{
		Provider:      "codex",
		Model:         "gpt-6-astra",
		AuthID:        "codex-a@x.com-pro.json",
		AuthIndex:     "3",
		APIKey:        "sk-secret",
		ResponseModel: "gpt-5.6-luna",
		Stream:        true,
		RequestedAt:   at,
		Latency:       6784 * time.Millisecond,
		TTFT:          1200 * time.Millisecond,
		Detail:        coreusage.Detail{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 40, TotalTokens: 120},
	})
	if row.TS != at.UnixMilli() {
		t.Errorf("TS = %d", row.TS)
	}
	if row.Account != "codex-a@x.com-pro.json" || row.Alias != "gpt-6-astra" || row.Endpoint != "/v1/responses" {
		t.Errorf("account/alias/endpoint = %q %q %q", row.Account, row.Alias, row.Endpoint)
	}
	if row.ServedModel != "gpt-5.6-luna" || row.ModelCheck != ModelMismatch {
		t.Errorf("served/check = %q %q", row.ServedModel, row.ModelCheck)
	}
	if row.InputTokens != 100 || row.CacheReadTokens != 40 || row.LatencyMs != 6784 || row.TTFTMs != 1200 {
		t.Errorf("numbers = %+v", row)
	}
	if row.Failed || row.StatusCode != 200 {
		t.Errorf("failed/status = %v %d", row.Failed, row.StatusCode)
	}
}

func TestRowFromRecordFailure(t *testing.T) {
	row := rowFromRecord(context.Background(), coreusage.Record{
		Model:  "gpt-5.5",
		Failed: true,
		Fail:   coreusage.Failure{StatusCode: 429, Body: strings.Repeat("x", 5000)},
	})
	if !row.Failed || row.StatusCode != 429 || len(row.FailBody) != failBodyLimit {
		t.Errorf("failed=%v status=%d body=%d", row.Failed, row.StatusCode, len(row.FailBody))
	}
	if row.TS == 0 {
		t.Error("没有 RequestedAt 时要落在现在，而不是 1970")
	}
	if row.Account != "" {
		t.Errorf("account = %q", row.Account)
	}
}

// 失败但上游没给状态码：同上游队列插件的口径，兜成 500，而不是 0。
func TestRowFromRecordFailureWithoutStatus(t *testing.T) {
	row := rowFromRecord(context.Background(), coreusage.Record{Model: "m", Failed: true})
	if row.StatusCode != 500 {
		t.Errorf("status = %d", row.StatusCode)
	}
}

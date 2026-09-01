package cmd

import (
	"github.com/router-for-me/CLIProxyAPI/v7/internal/api"
	xiuusage "github.com/router-for-me/CLIProxyAPI/v7/xiu/usage"
)

// xiuServerOptions 是本 fork 往服务上挂东西的唯一入口，run.go 里只接这一行。
// 挂什么、为什么在 fork 里，见 xiu/usage 的包注释与 PATCHES.md。
func xiuServerOptions() []api.ServerOption {
	return xiuusage.ServerOption()
}

package main

import (
	"os"
	"strconv"
	"strings"

	"github.com/zhangjingwei/kuake_cli/sdk"
)

// resolveDownloadParallelForProcess 返回应写入 KUAKE_DOWNLOAD_PARALLEL 的十进制字符串，
// 或 "" 表示不设置（沿用环境里已有的值，或由 SDK 使用默认并发数）。
// 优先级：命令行 --parts > 环境变量 KUAKE_DOWNLOAD_PARALLEL（1–sdk.DownloadParallelEnvMax）；
// 非法的环境变量值视为未设置，与 upload 侧的处理保持一致。
func resolveDownloadParallelForProcess(flagValue string) string {
	if trimmed := strings.TrimSpace(flagValue); trimmed != "" {
		return trimmed
	}
	s := strings.TrimSpace(os.Getenv("KUAKE_DOWNLOAD_PARALLEL"))
	if s == "" {
		return ""
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > sdk.DownloadParallelEnvMax {
		return ""
	}
	return strconv.Itoa(n)
}
